package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	original := dbPath
	dbPath = filepath.Join(t.TempDir(), "data.sqlite")
	t.Cleanup(func() { dbPath = original })
	db, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func sampleConfig() config {
	return config{Domain: "v.example.com", Port: 443, Obfs: "aQ7m2Zp4", AuthKey: strings.Repeat("A", 40), StatsKey: strings.Repeat("B", 40)}
}

func sampleUser(t *testing.T, db *sql.DB) account {
	t.Helper()
	if err := createUser(db, `手机: "测试"`, sampleConfig().Obfs); err != nil {
		t.Fatal(err)
	}
	users, err := listUsers(db)
	if err != nil || len(users) != 1 {
		t.Fatalf("users=%v, %v", len(users), err)
	}
	return users[0]
}

func request(t *testing.T, handler http.Handler, method, path, body string) (int, string, http.Header) {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w.Code, w.Body.String(), w.Header()
}

func TestAccountLifecycleAndSubscription(t *testing.T) {
	db := testDB(t)
	c := sampleConfig()
	u := sampleUser(t, db)
	if len(u.Password) != 8 || len(u.Token) != 6 || !subCode.MatchString(u.Token) || u.Password == c.Obfs {
		t.Fatal("bad generated credentials")
	}
	if _, err := db.Exec("UPDATE users SET name=? WHERE id=?", "new", u.ID); err == nil {
		t.Fatal("renamed immutable name")
	}
	b := &backend{db: db, config: c}
	handler := b.handler()
	auth := "/auth/" + c.AuthKey
	body := fmt.Sprintf(`{"auth":%q}`, u.Password)
	if code, got, _ := request(t, handler, "POST", auth, body); code != 200 || !strings.Contains(got, `"ok":true`) {
		t.Fatalf("auth=%d %s", code, got)
	}
	if code, _, _ := request(t, handler, "POST", "/auth/wrong", body); code != 404 {
		t.Fatal(code)
	}
	path := "/sub/" + u.Token
	code, got, headers := request(t, handler, "GET", path, "")
	if code != 200 || !strings.Contains(headers.Get("Cache-Control"), "no-store") {
		t.Fatalf("sub=%d %v", code, headers)
	}
	for _, s := range []string{c.Domain, u.Password, c.Obfs, `手机: \"测试\"`, "GEOIP,CN,DIRECT", `MATCH,hysteria2-手机: \"测试\"`} {
		if !strings.Contains(got, s) {
			t.Fatalf("missing %q", s)
		}
	}
	if !strings.Contains(got, `name: "hysteria2-手机: \"测试\""`) ||
		strings.Contains(got, "-节点") || strings.Contains(got, "proxy-groups:") {
		t.Fatalf("unexpected exported node name or proxy group")
	}
	if err := changeUser(db, u.ID, "token", c.Obfs); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := request(t, handler, "GET", path, ""); code != 404 {
		t.Fatal(code)
	}
	if _, got, _ := request(t, handler, "POST", auth, body); !strings.Contains(got, `"ok":false`) {
		t.Fatal(got)
	}
	updated, err := listUsers(db)
	if err != nil || len(updated) != 1 || updated[0].Password == u.Password || updated[0].Token == u.Token {
		t.Fatal("rotation did not replace both credentials", err)
	}
	if code, _, _ := request(t, handler, "GET", "/sub/"+updated[0].Token, ""); code != 200 {
		t.Fatal(code)
	}
	newBody := fmt.Sprintf(`{"auth":%q}`, updated[0].Password)
	if _, got, _ := request(t, handler, "POST", auth, newBody); !strings.Contains(got, credentialID(c, u.ID, updated[0].Password)) {
		t.Fatal(got)
	}
	if err := changeUser(db, u.ID, "password", c.Obfs); err != nil {
		t.Fatal(err)
	}
	if err := changeUser(db, u.ID, "delete", c.Obfs); err != nil {
		t.Fatal(err)
	}
	users, err := listUsers(db)
	if err != nil || len(users) != 0 {
		t.Fatal("delete failed", err)
	}
	var retired int
	if err = db.QueryRow("SELECT count(*) FROM retired_credentials").Scan(&retired); err != nil || retired != 3 {
		t.Fatal(retired, err)
	}
}

func TestTrafficAfterRestart(t *testing.T) {
	db := testDB(t)
	u := sampleUser(t, db)
	id := strconv.FormatInt(u.ID, 10)
	now := time.Now()
	for _, step := range []struct {
		gen     string
		rx, tx  int64
		compare bool
	}{
		{"first", 100, 400, false}, {"first", 120, 450, true}, {"first", 120, 450, true}, {"second", 9, 65, false}, {"second", 19, 75, true},
	} {
		d, err := saveTraffic(db, step.gen, map[string]counters{id: {Tx: step.rx, Rx: step.tx}}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := d[u.ID]; ok != step.compare {
			t.Fatal("invalid rate baseline")
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	users, err := listUsers(reopened)
	if err != nil || len(users) != 1 || users[0].Up != 139 || users[0].Down != 525 {
		t.Fatalf("unexpected cumulative result %#v %v", users, err)
	}
	rows, err := history(reopened, u.ID)
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0], "139 B") {
		t.Fatal(rows, err)
	}
}

func addEvent(t *testing.T, db *sql.DB, id, gen, addr, label string, stamp int64) {
	t.Helper()
	msg, _ := json.Marshal(map[string]string{"msg": label, "addr": addr, "id": id})
	data, _ := json.Marshal(journalEntry{Cursor: strconv.FormatInt(stamp, 10), Message: string(msg), Generation: gen, Time: strconv.FormatInt(stamp, 10)})
	if err := storeJournalEntry(db, data); err != nil {
		t.Fatal(err)
	}
}

func TestJournalConcurrentConnectionsAndPage(t *testing.T) {
	db := testDB(t)
	u := sampleUser(t, db)
	id := strconv.FormatInt(u.ID, 10)
	for i := int64(1); i <= 21; i++ {
		addEvent(t, db, id, "old", "ip:1", "client connected", i*2)
		addEvent(t, db, id, "old", "ip:1", "client disconnected", i*2+1)
	}
	addEvent(t, db, id, "new", "ip:2", "client connected", 100)
	addEvent(t, db, id, "new", "ip:3", "client connected", 200)
	addEvent(t, db, id, "new", "ip:2", "client disconnected", 300)
	rows, more, err := readSessions(db, u.ID, 0)
	if err != nil || len(rows) != 20 || !more || rows[0].Start != 200 || rows[0].End != 0 || rows[1].End != 300 {
		t.Fatalf("page: %#v %t %v", rows, more, err)
	}
	rows, more, err = readSessions(db, u.ID, 1)
	if err != nil || len(rows) != 3 || more {
		t.Fatalf("page: %d %t %v", len(rows), more, err)
	}
	if got := formatTime(0); got != "1970-01-01 08:00:00" {
		t.Fatal(got)
	}
}

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpdateVerificationAndRollback(t *testing.T) {
	dir := t.TempDir()
	origPath, origLock, origClient, origURL := corePath, lockPath, publicClient, releaseURL
	t.Cleanup(func() { corePath, lockPath, publicClient, releaseURL = origPath, origLock, origClient, origURL })
	corePath, lockPath = filepath.Join(dir, "hysteria"), filepath.Join(dir, "lock")
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write("hysteria", "#!/bin/sh\necho 'Version: v2.13.0'\n")
	write("systemctl", `#!/bin/sh
case "$1" in
 restart) "$HY2_TEST_CORE" version | grep -q 'v2.13.0' ;;
 show) echo 123 ;;
 is-active) echo active ;;
esac
`)
	write("ss", "#!/bin/sh\necho 'users:((hysteria,pid=123,fd=4))'\n")
	t.Setenv("HY2_TEST_CORE", corePath)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	payload := []byte("#!/bin/sh\necho 'Version: v2.14.0'\n")
	url := "https://github.com/HyNetworks/hysteria/releases/download/app/v2.14.0/hysteria-linux-" + runtime.GOARCH
	releaseURL = "https://example.test/release"
	metadata := func(digest string) []byte {
		data, _ := json.Marshal(release{Tag: "app/v2.14.0", Assets: []asset{{Name: "hysteria-linux-" + runtime.GOARCH, URL: url, Size: int64(len(payload)), Digest: digest}}})
		return data
	}
	sum := sha256.Sum256(payload)
	digest := fmt.Sprintf("sha256:%x", sum)
	publicClient = &http.Client{Transport: fakeTransport(func(req *http.Request) (*http.Response, error) {
		data := payload
		if req.URL.String() == releaseURL {
			data = metadata(digest)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
	if got, ok := runUpdate(sampleConfig()); ok || !strings.Contains(got, "已恢复") {
		t.Fatalf("failed rollback: %s", got)
	}
	if v, err := installedVersion(corePath); err != nil || v.String() != "v2.13.0" {
		t.Fatal(v, err)
	}
	digest = "sha256:" + strings.Repeat("a", 64)
	if got, ok := runUpdate(sampleConfig()); ok || !strings.Contains(got, "校验失败") {
		t.Fatalf("unsafe digest accepted: %s", got)
	}
	write("systemctl", "#!/bin/sh\ncase \"$1\" in show) echo 123;;is-active) echo active;;esac\n")
	digest = fmt.Sprintf("sha256:%x", sum)
	if got, ok := runUpdate(sampleConfig()); !ok || !strings.Contains(got, "更新成功") {
		t.Fatal(got)
	}
	if got, ok := runUpdate(sampleConfig()); !ok || !strings.Contains(got, "已是最新版") {
		t.Fatal(got)
	}
}

func TestRateLimit(t *testing.T) {
	lim := &throttle{}
	now := time.Now()
	for range 24 {
		if !lim.allowed("ip", now) {
			t.Fatal("limit too early")
		}
	}
	if lim.allowed("ip", now) || !lim.allowed("ip", now.Add(time.Minute)) {
		t.Fatal("bad rate window")
	}
}

func TestLocalOverviewAuthorization(t *testing.T) {
	db := testDB(t)
	b := &backend{db: db, config: sampleConfig()}
	s := httptest.NewServer(b.handler())
	defer s.Close()
	var v overview
	if err := requestJSON(context.Background(), s.URL+"/overview", "bad", &v); err == nil {
		t.Fatal("accepted wrong key")
	}
	if err := requestJSON(context.Background(), s.URL+"/overview", b.config.StatsKey, &v); err != nil {
		t.Fatal(err)
	}
}

func TestTrafficPersistsAcrossCredentialRotation(t *testing.T) {
	db := testDB(t)
	c := sampleConfig()
	u := sampleUser(t, db)
	legacy := strconv.FormatInt(u.ID, 10)
	old := credentialID(c, u.ID, u.Password)
	if _, err := saveTraffic(db, "same-core", map[string]counters{legacy: {Tx: 3, Rx: 7}, old: {Tx: 10, Rx: 20}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := changeUser(db, u.ID, "token", c.Obfs); err != nil {
		t.Fatal(err)
	}
	users, err := listUsers(db)
	if err != nil {
		t.Fatal(err)
	}
	newID := credentialID(c, u.ID, users[0].Password)
	d, err := saveTraffic(db, "same-core", map[string]counters{legacy: {Tx: 3, Rx: 7}, old: {Tx: 13, Rx: 29}, newID: {Tx: 4, Rx: 18}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if d[u.ID] != (counters{Tx: 3, Rx: 9}) {
		t.Fatal(d)
	}
	users, err = listUsers(db)
	if err != nil || users[0].Up != 20 || users[0].Down != 54 {
		t.Fatal(users, err)
	}
	if displayName("Hysteria2-手机") != "hysteria2-手机" {
		t.Fatal("duplicated name prefix")
	}
}
