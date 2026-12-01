package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
)

type account struct {
	ID                    int64
	Name, Password, Token string
	Up, Down              int64
}

type session struct {
	Start, End, Unknown int64
}

// Hysteria /traffic reports Tx as upload and Rx as download for the client ID.
type counters struct {
	Tx int64 `json:"tx"`
	Rx int64 `json:"rx"`
}

type liveUser struct {
	Connections int
	Up, Down    float64
}

type overview struct {
	At                  time.Time
	OnlineOK, TrafficOK bool
	Users               map[int64]liveUser
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 name TEXT NOT NULL, password TEXT UNIQUE, token TEXT UNIQUE,
 deleted INTEGER NOT NULL DEFAULT 0,
 uploaded INTEGER NOT NULL DEFAULT 0, downloaded INTEGER NOT NULL DEFAULT 0,
 last_upload INTEGER NOT NULL DEFAULT 0, last_download INTEGER NOT NULL DEFAULT 0,
 generation TEXT NOT NULL DEFAULT ''
);
CREATE TRIGGER IF NOT EXISTS preserve_name BEFORE UPDATE OF name ON users
WHEN OLD.name != NEW.name BEGIN SELECT RAISE(ABORT, 'user name is immutable'); END;
CREATE TABLE IF NOT EXISTS daily (
 user_id INTEGER NOT NULL REFERENCES users(id), day TEXT NOT NULL, up INTEGER NOT NULL, down INTEGER NOT NULL,
 PRIMARY KEY (user_id, day)
);
CREATE TABLE IF NOT EXISTS sessions (
 id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id),
 generation TEXT NOT NULL, addr TEXT NOT NULL, started INTEGER NOT NULL,
 ended INTEGER NOT NULL DEFAULT 0, unknown INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id, started DESC, id DESC);
CREATE INDEX IF NOT EXISTS sessions_active ON sessions(generation, user_id, addr) WHERE ended=0 AND unknown=0;
CREATE TABLE IF NOT EXISTS journal_state (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS traffic_baselines (auth_id TEXT PRIMARY KEY, generation TEXT NOT NULL, tx INTEGER NOT NULL, rx INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS retired_credentials (kind TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(kind,value));
`

func openDB() (*sql.DB, error) {
	uri := (&url.URL{Scheme: "file", Path: dbPath, RawQuery: "_journal_mode=WAL&_busy_timeout=4000&_foreign_keys=on&_txlock=immediate"}).String()
	db, err := sql.Open("sqlite3", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func listUsers(db *sql.DB) ([]account, error) {
	rows, err := db.Query(`SELECT id,name,password,token,uploaded,downloaded FROM users WHERE deleted=0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []account
	for rows.Next() {
		var u account
		if err := rows.Scan(&u.ID, &u.Name, &u.Password, &u.Token, &u.Up, &u.Down); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

const namePrefix = "hysteria2-"

func displayName(name string) string {
	if strings.HasPrefix(strings.ToLower(name), namePrefix) {
		return namePrefix + name[len(namePrefix):]
	}
	return namePrefix + name
}

func validateName(name string) error {
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 32 {
		return errors.New("名称长度须为 1–32 个字符")
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("名称不能包含控制字符或换行")
		}
	}
	return nil
}

func createUser(db *sql.DB, name, obfs string) error {
	name = strings.TrimSpace(displayName(strings.TrimSpace(name))[len(namePrefix):])
	if err := validateName(name); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE deleted=0 AND (name=? OR (lower(substr(name,1,10))=? AND substr(name,11)=?)))`, name, namePrefix, name).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return errors.New("该名称已经存在")
	}
	pass, err := uniqueCredential(tx, false, obfs)
	if err != nil {
		return err
	}
	token, err := uniqueCredential(tx, true, "")
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO users(name,password,token) VALUES(?,?,?)`, name, pass, token); err != nil {
		return err
	}
	return tx.Commit()
}

func uniqueCredential(tx *sql.Tx, token bool, excluded string) (string, error) {
	query := `SELECT EXISTS(SELECT 1 FROM users WHERE password=?1 UNION ALL SELECT 1 FROM retired_credentials WHERE kind='password' AND value=?1)`
	if token {
		query = `SELECT EXISTS(SELECT 1 FROM users WHERE token=?1 UNION ALL SELECT 1 FROM retired_credentials WHERE kind='token' AND value=?1)`
	}
	for range 100 {
		value, err := generatedCredential(token)
		if err != nil {
			return "", err
		}
		if value == excluded {
			continue
		}
		var exists int
		if err = tx.QueryRow(query, value).Scan(&exists); err != nil {
			return "", err
		}
		if exists == 0 {
			return value, nil
		}
	}
	return "", errors.New("无法生成唯一凭据")
}

func changeUser(db *sql.DB, id int64, action, obfs string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var result sql.Result
	switch action {
	case "delete":
		// Keep historical data and retire the credentials so they cannot be assigned again.
		result, err = tx.Exec(`UPDATE users SET deleted=1 WHERE id=? AND deleted=0`, id)
	case "password", "token":
		if action == "token" {
			token, err := uniqueCredential(tx, true, "")
			if err != nil {
				return err
			}
			if _, err = tx.Exec(`INSERT INTO retired_credentials SELECT 'token',token FROM users WHERE id=? AND deleted=0`, id); err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE users SET token=? WHERE id=? AND deleted=0`, token, id); err != nil {
				return err
			}
		}
		value, genErr := uniqueCredential(tx, false, obfs)
		if genErr != nil {
			return genErr
		}
		if _, err = tx.Exec(`INSERT INTO retired_credentials SELECT 'password',password FROM users WHERE id=? AND deleted=0`, id); err != nil {
			return err
		}
		result, err = tx.Exec(`UPDATE users SET password=? WHERE id=? AND deleted=0`, value, id)
	default:
		return errors.New("未知账号操作")
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("用户不存在")
	}
	return tx.Commit()
}

func userID(id string) (int64, bool) {
	id, _, _ = strings.Cut(id, ".")
	value, err := strconv.ParseInt(id, 10, 64)
	return value, err == nil && value > 0 && strconv.FormatInt(value, 10) == id
}

func saveTraffic(db *sql.DB, generation string, samples map[string]counters, at time.Time) (map[int64]counters, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	deltas := make(map[int64]counters)
	day := at.In(beijing).Format("2006-01-02")
	for key, sample := range samples {
		id, ok := userID(key)
		if !ok || sample.Rx < 0 || sample.Tx < 0 {
			continue
		}
		var up, down int64
		var previous string
		err = tx.QueryRow(`SELECT last_upload,last_download,generation FROM users WHERE id=?`, id).Scan(&up, &down, &previous)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if strings.Contains(key, ".") {
			previous = ""
			err = tx.QueryRow(`SELECT generation,tx,rx FROM traffic_baselines WHERE auth_id=?`, key).Scan(&previous, &up, &down)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if _, err = tx.Exec(`INSERT INTO traffic_baselines VALUES(?,?,?,?) ON CONFLICT(auth_id) DO UPDATE SET generation=excluded.generation,tx=excluded.tx,rx=excluded.rx`, key, generation, sample.Tx, sample.Rx); err != nil {
				return nil, err
			}
		}
		delta := sample
		if generation == previous {
			if sample.Tx >= up {
				delta.Tx -= up
			}
			if sample.Rx >= down {
				delta.Rx -= down
			}
			total := deltas[id]
			deltas[id] = counters{Tx: total.Tx + delta.Tx, Rx: total.Rx + delta.Rx}
		}
		if strings.Contains(key, ".") {
			_, err = tx.Exec(`UPDATE users SET uploaded=uploaded+?,downloaded=downloaded+? WHERE id=?`, delta.Tx, delta.Rx, id)
		} else {
			_, err = tx.Exec(`UPDATE users SET uploaded=uploaded+?,downloaded=downloaded+?,last_upload=?,last_download=?,generation=? WHERE id=?`, delta.Tx, delta.Rx, sample.Tx, sample.Rx, generation, id)
		}
		if err != nil {
			return nil, err
		}
		if delta.Rx != 0 || delta.Tx != 0 {
			_, err = tx.Exec(`INSERT INTO daily VALUES(?,?,?,?) ON CONFLICT(user_id,day) DO UPDATE SET up=up+excluded.up,down=down+excluded.down`, id, day, delta.Tx, delta.Rx)
			if err != nil {
				return nil, err
			}
		}
	}
	return deltas, tx.Commit()
}

func nodeURL(c config, u account) string {
	params := url.Values{"sni": {c.Domain}, "obfs": {"salamander"}, "obfs-password": {c.Obfs}}
	return (&url.URL{Scheme: "hysteria2", User: url.User(u.Password), Host: net.JoinHostPort(c.Domain, strconv.Itoa(c.Port)), Path: "/", RawQuery: params.Encode(), Fragment: displayName(u.Name)}).String()
}

func subURL(c config, u account) string {
	return "https://" + c.Domain + "/sub/" + u.Token
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".hy2-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err = file.Chmod(mode); err != nil {
		return err
	}
	if _, err = file.Write(data); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func readSessions(db *sql.DB, id int64, page int) ([]session, bool, error) {
	return readSessionPage(db, id, page, 20)
}

func readSessionPage(db *sql.DB, id int64, page, size int) ([]session, bool, error) {
	rows, err := db.Query(`SELECT started,ended,unknown FROM sessions WHERE user_id=?
ORDER BY (ended=0 AND unknown=0) DESC, started DESC, id DESC LIMIT ? OFFSET ?`, id, size+1, page*size)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var result []session
	for rows.Next() {
		var s session
		if err = rows.Scan(&s.Start, &s.End, &s.Unknown); err != nil {
			return nil, false, err
		}
		result = append(result, s)
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	if len(result) > size {
		return result[:size], true, nil
	}
	return result, false, nil
}

func history(db *sql.DB, id int64) ([]string, error) {
	rows, err := db.Query(`SELECT day,up,down FROM daily WHERE user_id=? ORDER BY day DESC LIMIT 30`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var day string
		var up, down int64
		if err = rows.Scan(&day, &up, &down); err != nil {
			return nil, err
		}
		result = append(result, fmt.Sprintf("%s   上传 %s   下载 %s", day, amount(float64(up)), amount(float64(down))))
	}
	return result, rows.Err()
}
