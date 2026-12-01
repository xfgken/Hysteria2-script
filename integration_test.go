package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type logBuffer struct {
	sync.Mutex
	data bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) { b.Lock(); defer b.Unlock(); return b.data.Write(p) }
func (b *logBuffer) String() string              { b.Lock(); defer b.Unlock(); return b.data.String() }

func startProcess(t *testing.T, program string, args ...string) *logBuffer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, program, args...)
	output := &logBuffer{}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		cmd.Wait()
		if t.Failed() {
			t.Log(output.String())
		}
	})
	return output
}

func availablePort(t *testing.T, udp bool) int {
	t.Helper()
	if udp {
		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return conn.LocalAddr().(*net.UDPAddr).Port
	}
	conn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.Addr().(*net.TCPAddr).Port
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("service readiness timeout")
}

func TestOfficialStack(t *testing.T) {
	core, caddy, mihomo := os.Getenv("HY2_TEST_HYSTERIA"), os.Getenv("HY2_TEST_CADDY"), os.Getenv("HY2_TEST_MIHOMO")
	if core == "" || caddy == "" || mihomo == "" {
		t.Skip("provide the three official binaries to exercise a real local stack")
	}
	dir := t.TempDir()
	store := testDB(t)
	u := sampleUser(t, store)
	c := sampleConfig()
	c.Port = availablePort(t, true)
	b := &backend{db: store, config: c}
	backendServer := httptest.NewServer(b.handler())
	defer backendServer.Close()
	stats, socks, https := availablePort(t, false), availablePort(t, false), availablePort(t, false)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{c.Domain}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	certDER, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	certPath := write("cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}))
	keyPath := write("key.pem", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	serverConfig := write("server.yaml", fmt.Appendf(nil, `listen: "127.0.0.1:%d"
tls:
  cert: %s
  key: %s
  sniGuard: strict
obfs:
  type: salamander
  salamander:
    password: "%s"
auth:
  type: http
  http:
    url: "%s/auth/%s"
trafficStats:
  listen: "127.0.0.1:%d"
  secret: "%s"
`, c.Port, certPath, keyPath, c.Obfs, backendServer.URL, c.AuthKey, stats, c.StatsKey))
	coreLogs := startProcess(t, core, "server", "--config", serverConfig, "--log-format", "json")
	statsURL := fmt.Sprintf("http://127.0.0.1:%d", stats)
	var online map[string]int
	eventually(t, func() bool { return requestJSON(context.Background(), statsURL+"/online", c.StatsKey, &online) == nil })
	clientConfig := write("client.yaml", fmt.Appendf(nil, `server: "127.0.0.1:%d"
auth: "%s"
lazy: false
tls:
  sni: %s
  ca: %s
obfs:
  type: salamander
  salamander:
    password: "%s"
socks5:
  listen: "127.0.0.1:%d"
`, c.Port, u.Password, c.Domain, certPath, c.Obfs, socks))
	startProcess(t, core, "client", "--config", clientConfig)
	id := credentialID(c, u.ID, u.Password)
	eventually(t, func() bool {
		return requestJSON(context.Background(), statsURL+"/online", c.StatsKey, &online) == nil && online[id] == 1
	})

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, strings.Repeat("ok", 2048)) }))
	defer origin.Close()
	curl := exec.Command("curl", "-fsS", "--max-time", "8", "--noproxy", "", "--socks5-hostname", fmt.Sprintf("127.0.0.1:%d", socks), origin.URL)
	if response, err := curl.CombinedOutput(); err != nil || len(response) != 4096 {
		t.Fatalf("proxy bytes=%d: %v %s", len(response), err, response)
	}
	var used map[string]counters
	eventually(t, func() bool {
		return requestJSON(context.Background(), statsURL+"/traffic", c.StatsKey, &used) == nil && used[id].Tx > 0 && used[id].Rx > 4000
	})
	t.Logf("core traffic: %#v", used)
	if _, err := saveTraffic(store, "actual-core", used, time.Now()); err != nil {
		t.Fatal(err)
	}
	users, err := listUsers(store)
	if err != nil || users[0].Down < 4096 || users[0].Up == 0 {
		t.Fatal("bad persisted transfer", err)
	}
	found := false
	for _, line := range strings.Split(coreLogs.String(), "\n") {
		if !strings.Contains(line, `"msg":"client connected"`) {
			continue
		}
		input, _ := json.Marshal(journalEntry{Cursor: "integration", Message: line, Generation: "actual-core", Time: strconv.FormatInt(time.Now().UnixMicro(), 10)})
		if err := storeJournalEntry(store, input); err != nil {
			t.Fatal(err)
		}
		found = true
	}
	if !found {
		t.Fatal("official core did not emit expected connection event")
	}
	sessions, _, err := readSessions(store, u.ID, 0)
	if err != nil || len(sessions) != 1 {
		t.Fatal("could not read core session event", err)
	}

	caddyConfig := write("Caddyfile", fmt.Appendf(nil, `{
  admin off
  auto_https disable_redirects
  servers {
    protocols h1 h2
  }
}
https://%s:%d {
  tls %s %s
  handle /sub/* {
    reverse_proxy %s
  }
  handle {
    respond 404
  }
}
`, c.Domain, https, certPath, keyPath, strings.TrimPrefix(backendServer.URL, "http://")))
	startProcess(t, caddy, "run", "--config", caddyConfig)
	subAddress := fmt.Sprintf("https://%s:%d/sub/%s", c.Domain, https, u.Token)
	var body []byte
	eventually(t, func() bool {
		probe := exec.Command("curl", "-fsS", "--max-time", "2", "--noproxy", "*", "--cacert", certPath, "--resolve", fmt.Sprintf("%s:%d:127.0.0.1", c.Domain, https), subAddress)
		var e error
		body, e = probe.Output()
		return e == nil
	})
	if string(body) != clashYAML(c, u) {
		t.Fatal("incorrect subscription bytes")
	}
	if os.Getenv("HY2_TEST_MMDB") != "" {
		f, err := os.Open(os.Getenv("HY2_TEST_MMDB"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		mmdb, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}
		write("country.mmdb", mmdb)
	}
	clash := write("subscription.yaml", body)
	verify := exec.Command(mihomo, "-d", dir, "-f", clash, "-t")
	if out, err := verify.CombinedOutput(); err != nil {
		t.Fatalf("Mihomo rejected the subscription: %v\n%s", err, out)
	}
	if err := changeUser(store, u.ID, "token", c.Obfs); err != nil {
		t.Fatal(err)
	}
	checkURL := func(address string) string {
		t.Helper()
		cmd := exec.Command("curl", "-sS", "--max-time", "3", "--noproxy", "*", "--cacert", certPath, "--resolve", fmt.Sprintf("%s:%d:127.0.0.1", c.Domain, https), "-o", "/dev/null", "-w", "%{http_code}", address)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return string(out)
	}
	if code := checkURL(subAddress); code != "404" {
		t.Fatalf("retired subscription HTTP %s", code)
	}
	changed, err := listUsers(store)
	if err != nil || len(changed) != 1 {
		t.Fatal("load rotation", err)
	}
	newer := fmt.Sprintf("https://%s:%d/sub/%s", c.Domain, https, changed[0].Token)
	if code := checkURL(newer); code != "200" {
		t.Fatalf("new subscription HTTP %s", code)
	}
	if _, body, _ := request(t, b.handler(), "POST", "/auth/"+c.AuthKey, fmt.Sprintf(`{"auth":%q}`, u.Password)); !strings.Contains(body, `"ok":false`) {
		t.Fatal("cached node can still authenticate")
	}
	payload := fmt.Sprintf("[%q]", id)
	req, err := http.NewRequest(http.MethodPost, statsURL+"/kick", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", c.StatsKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := localClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("kick status %d", res.StatusCode)
	}
	// The official API schedules a disconnect on subsequent client traffic.
	exec.Command("curl", "-fsS", "--max-time", "3", "--noproxy", "", "--socks5-hostname", fmt.Sprintf("127.0.0.1:%d", socks), origin.URL).Run()
	eventually(t, func() bool { return strings.Contains(coreLogs.String(), `"msg":"client disconnected"`) })
	for _, line := range strings.Split(coreLogs.String(), "\n") {
		if !strings.Contains(line, `"msg":"client disconnected"`) {
			continue
		}
		input, _ := json.Marshal(journalEntry{Cursor: "integration-end", Message: line, Generation: "actual-core", Time: strconv.FormatInt(time.Now().UnixMicro(), 10)})
		if err = storeJournalEntry(store, input); err != nil {
			t.Fatal(err)
		}
		break
	}
	sessions, _, err = readSessions(store, u.ID, 0)
	if err != nil || len(sessions) != 1 || sessions[0].End < sessions[0].Start {
		t.Fatal("could not record actual disconnection", err)
	}
}
