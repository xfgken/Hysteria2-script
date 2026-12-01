package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const authAddr = "127.0.0.1:28127"
const statsAddr = "127.0.0.1:28128"

var localClient = &http.Client{Timeout: 800 * time.Millisecond}
var subCode = regexp.MustCompile(`^[a-z0-9]{6}$`)

type backend struct {
	db      *sql.DB
	config  config
	mutex   sync.RWMutex
	current overview
	limits  throttle
}

type rateWindow struct {
	start time.Time
	count int
}

type throttle struct {
	sync.Mutex
	ips    map[string]rateWindow
	global rateWindow
}

func (s *throttle) allowed(ip string, now time.Time) bool {
	s.Lock()
	defer s.Unlock()
	if s.global.start.IsZero() || now.Sub(s.global.start) >= time.Minute {
		s.global = rateWindow{start: now}
		s.ips = make(map[string]rateWindow)
	}
	window := s.ips[ip]
	if window.count >= 24 || s.global.count >= 600 {
		return false
	}
	window.count++
	s.ips[ip] = window
	s.global.count++
	return true
}

func (b *backend) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/{key}", b.auth)
	mux.HandleFunc("GET /sub/{token}", b.subscribe)
	mux.HandleFunc("GET /overview", func(w http.ResponseWriter, r *http.Request) {
		if !equal(r.Header.Get("Authorization"), b.config.StatsKey) {
			http.NotFound(w, r)
			return
		}
		b.mutex.RLock()
		defer b.mutex.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(b.current)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return mux
}

func mustJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}

func (b *backend) auth(w http.ResponseWriter, r *http.Request) {
	if !equal(r.PathValue("key"), b.config.AuthKey) {
		http.NotFound(w, r)
		return
	}
	var payload struct {
		Auth string `json:"auth"`
	}
	data, err := readLimited(r.Body, 4096)
	if err != nil || json.Unmarshal(data, &payload) != nil || len(payload.Auth) != 8 {
		mustJSON(w, map[string]bool{"ok": false})
		return
	}
	var id int64
	err = b.db.QueryRowContext(r.Context(), `SELECT id FROM users WHERE password=? AND deleted=0`, payload.Auth).Scan(&id)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Print("认证数据库：", err)
		}
		mustJSON(w, map[string]bool{"ok": false})
		return
	}
	mustJSON(w, map[string]any{"ok": true, "id": credentialID(b.config, id, payload.Auth)})
}

func credentialID(c config, id int64, password string) string {
	accountID := strconv.FormatInt(id, 10)
	h := hmac.New(sha256.New, []byte(c.StatsKey))
	h.Write([]byte(accountID + ":" + password))
	return accountID + "." + hex.EncodeToString(h.Sum(nil)[:12])
}

const refreshInterval = 500 * time.Millisecond

func (b *backend) subscribe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store, max-age=0, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if forwarded := r.Header.Get("X-Forwarded-For"); net.ParseIP(ip).IsLoopback() && forwarded != "" {
		last := strings.TrimSpace(forwarded[strings.LastIndex(forwarded, ",")+1:])
		if net.ParseIP(last) != nil {
			ip = last
		}
	}
	if r.URL.RawQuery != "" || !subCode.MatchString(r.PathValue("token")) {
		http.NotFound(w, r)
		return
	}
	if !b.limits.allowed(ip, time.Now()) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	var u account
	u.Token = r.PathValue("token")
	err := b.db.QueryRowContext(r.Context(), `SELECT id,name,password FROM users WHERE token=? AND deleted=0`, u.Token).Scan(&u.ID, &u.Name, &u.Password)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Print("订阅读取数据库：", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	fmt.Fprint(w, clashYAML(b.config, u))
}

func quoteYAML(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}

func clashYAML(c config, u account) string {
	policy := strings.ReplaceAll(displayName(u.Name), ",", "，")
	name := quoteYAML(policy + "-节点")
	return fmt.Sprintf(`mixed-port: 7890
allow-lan: false
mode: rule
log-level: info

proxies:
  - name: %s
    type: hysteria2
    server: %s
    port: %d
    password: %s
    sni: %s
    skip-cert-verify: false
    obfs: salamander
    obfs-password: %s

proxy-groups:
  - name: %s
    type: select
    proxies:
      - %s

rules:
  - IP-CIDR,127.0.0.0/8,DIRECT,no-resolve
  - IP-CIDR,10.0.0.0/8,DIRECT,no-resolve
  - IP-CIDR,172.16.0.0/12,DIRECT,no-resolve
  - IP-CIDR,192.168.0.0/16,DIRECT,no-resolve
  - IP-CIDR6,::1/128,DIRECT,no-resolve
  - IP-CIDR6,fc00::/7,DIRECT,no-resolve
  - IP-CIDR6,fe80::/10,DIRECT,no-resolve
  - GEOIP,CN,DIRECT
  - %s
`, name, c.Domain, c.Port, quoteYAML(u.Password), c.Domain, quoteYAML(c.Obfs), quoteYAML(policy), name, quoteYAML("MATCH,"+policy))
}

func runDaemon(ctx context.Context, c config) error {
	ctx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()
	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	b := &backend{db: db, config: c}
	listener, err := net.Listen("tcp", authAddr)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: b.handler(), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second, WriteTimeout: 6 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8192}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	var workers sync.WaitGroup
	for _, work := range []func(context.Context){b.poll, b.journal} {
		workers.Add(1)
		go func(work func(context.Context)) { defer workers.Done(); work(ctx) }(work)
	}
	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		err = server.Shutdown(shutdown)
	case err = <-served:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	cancelWorkers()
	workers.Wait()
	return err
}

func requestJSON(ctx context.Context, address, key string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", key)
	resp, err := localClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("本地 API HTTP %d", resp.StatusCode)
	}
	data, err := readLimited(resp.Body, 4<<20)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, out); err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) == "null" {
		return errors.New("本地 API 返回空值")
	}
	return nil
}

func invocation(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 450*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=InvocationID", "--value", service).Output()
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(out))
	if id == strings.Repeat("0", 32) {
		return ""
	}
	return id
}

func (b *backend) poll(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	var previousTime time.Time
	var previousGeneration string
	for {
		at := time.Now()
		result := overview{At: at, Users: make(map[int64]liveUser)}
		gen := invocation(ctx)
		if gen != "" {
			var online map[string]int
			var samples map[string]counters
			var onlineErr, statsErr error
			var wait sync.WaitGroup
			wait.Add(2)
			go func() {
				defer wait.Done()
				onlineErr = requestJSON(ctx, "http://"+statsAddr+"/online", b.config.StatsKey, &online)
			}()
			go func() {
				defer wait.Done()
				statsErr = requestJSON(ctx, "http://"+statsAddr+"/traffic", b.config.StatsKey, &samples)
			}()
			wait.Wait()
			if gen == invocation(ctx) {
				result.OnlineOK = onlineErr == nil
				var retired []string
				for key, count := range online {
					if id, ok := userID(key); ok && count > 0 {
						var password string
						err := b.db.QueryRow(`SELECT password FROM users WHERE id=? AND deleted=0`, id).Scan(&password)
						if errors.Is(err, sql.ErrNoRows) || (err == nil && key != credentialID(b.config, id, password)) {
							retired = append(retired, key)
							continue
						}
						if err == nil {
							result.Users[id] = liveUser{Connections: count}
						}
					}
				}
				if len(retired) > 0 {
					// The upstream kick is consumed by one connection on its next transfer.
					if err := kickCredentials(b.config, retired); err != nil && ctx.Err() == nil {
						log.Print("断开已删除账号：", err)
					}
				}
				if statsErr == nil {
					deltas, err := saveTraffic(b.db, gen, samples, at)
					if err != nil {
						log.Print("保存流量：", err)
					} else {
						interval := at.Sub(previousTime).Seconds()
						result.TrafficOK = gen == previousGeneration && interval > 0 && interval <= 4
						if result.TrafficOK {
							for id, d := range deltas {
								u := result.Users[id]
								u.Up = float64(d.Tx) / interval
								u.Down = float64(d.Rx) / interval
								result.Users[id] = u
							}
						}
						previousTime, previousGeneration = at, gen
					}
				}
			}
			if _, err := b.db.Exec(`UPDATE sessions SET unknown=1 WHERE ended=0 AND unknown=0 AND generation<>?`, gen); err != nil {
				log.Print("标记历史连接：", err)
			}
		} else if active, err := exec.CommandContext(ctx, "systemctl", "is-active", service).Output(); err != nil &&
			(strings.TrimSpace(string(active)) == "inactive" || strings.TrimSpace(string(active)) == "failed") {
			if _, dbErr := b.db.Exec(`UPDATE sessions SET unknown=1 WHERE ended=0 AND unknown=0`); dbErr != nil {
				log.Print("标记停止后的连接：", dbErr)
			}
		}
		b.mutex.Lock()
		b.current = result
		b.mutex.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type journalEntry struct {
	Message    string `json:"MESSAGE"`
	Cursor     string `json:"__CURSOR"`
	Time       string `json:"__REALTIME_TIMESTAMP"`
	Generation string `json:"_SYSTEMD_INVOCATION_ID"`
}

func storeJournalEntry(db *sql.DB, line []byte) error {
	var e journalEntry
	if json.Unmarshal(line, &e) != nil || e.Cursor == "" || e.Generation == "" {
		return nil
	}
	var msg struct {
		Msg  string `json:"msg"`
		ID   string `json:"id"`
		Addr string `json:"addr"`
	}
	if json.Unmarshal([]byte(e.Message), &msg) != nil || (msg.Msg != "client connected" && msg.Msg != "client disconnected") {
		return nil
	}
	id, ok := userID(msg.ID)
	start, err := strconv.ParseInt(e.Time, 10, 64)
	if err != nil || !ok || msg.Addr == "" {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE id=?)`, id).Scan(&exists); err != nil {
		return err
	}
	if exists == 1 {
		if msg.Msg == "client connected" {
			_, err = tx.Exec(`INSERT INTO sessions(user_id,generation,addr,started) VALUES(?,?,?,?)`, id, e.Generation, msg.Addr, start)
		} else {
			_, err = tx.Exec(`UPDATE sessions SET ended=?,unknown=0 WHERE id=(
 SELECT id FROM sessions WHERE user_id=? AND generation=? AND addr=? AND ended=0 AND started<=?
 ORDER BY started,id LIMIT 1)`, start, id, e.Generation, msg.Addr, start)
		}
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO journal_state VALUES('cursor',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, e.Cursor); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *backend) journal(ctx context.Context) {
	for ctx.Err() == nil {
		if err := b.followJournal(ctx); err != nil && ctx.Err() == nil {
			log.Print("连接日志采集：", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (b *backend) followJournal(ctx context.Context) error {
	args := []string{"--no-pager", "--no-tail", "-f", "-u", service, "-o", "json"}
	var cursor string
	err := b.db.QueryRow(`SELECT value FROM journal_state WHERE key='cursor'`).Scan(&cursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if cursor != "" {
		args = append(args, "--after-cursor", cursor)
	}
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 8192), 1<<20)
	for scanner.Scan() {
		if err = storeJournalEntry(b.db, scanner.Bytes()); err != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return err
		}
	}
	waitErr := cmd.Wait()
	if err = scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return waitErr
}
