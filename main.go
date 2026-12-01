package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
)

const service = "hy2-core.service"

var version = "dev"
var configPath = "/etc/hy2/manager.json"
var dbPath = "/var/lib/hy2-manager/data.sqlite"
var releaseURL = "https://api.github.com/repos/HyNetworks/hysteria/releases/latest"
var corePath = "/usr/local/libexec/hy2/hysteria"
var certRoot = "/etc/hy2/tls"
var publicClient = &http.Client{Timeout: 5 * time.Second}
var beijing, _ = time.LoadLocation("Asia/Shanghai")

type config struct {
	Domain   string `json:"domain"`
	Port     int    `json:"port"`
	Obfs     string `json:"obfs"`
	AuthKey  string `json:"auth_key"`
	StatsKey string `json:"stats_key"`
}

func loadConfig() (config, error) {
	var c config
	data, err := os.ReadFile(configPath)
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(data, &c)
	if err == nil && (!validDomain(c.Domain) || c.Port < 1 || c.Port > 65535 ||
		!regexp.MustCompile(`^[A-Za-z0-9]{8}$`).MatchString(c.Obfs) ||
		!regexp.MustCompile(`^[A-Za-z0-9]{40}$`).MatchString(c.AuthKey) ||
		!regexp.MustCompile(`^[A-Za-z0-9]{40}$`).MatchString(c.StatsKey)) {
		err = errors.New("管理配置有无效字段")
	}
	return c, err
}

var domainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validDomain(domain string) bool {
	labels := strings.Split(domain, ".")
	if len(labels) < 2 || len(domain) > 253 {
		return false
	}
	for _, label := range labels {
		if !domainLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func randomString(length int, alphabet string) (string, error) {
	out := make([]byte, length)
	buffer := make([]byte, 32)
	limit := 256 - 256%len(alphabet)
	for index := 0; index < length; {
		if _, err := rand.Read(buffer); err != nil {
			return "", err
		}
		for _, n := range buffer {
			if int(n) >= limit {
				continue
			}
			out[index] = alphabet[int(n)%len(alphabet)]
			index++
			if index == length {
				break
			}
		}
	}
	return string(out), nil
}

const mixed = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
const tokenAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func generatedCredential(token bool) (string, error) {
	length, alphabet := 8, mixed
	if token {
		length, alphabet = 6, tokenAlphabet
	}
	for {
		s, err := randomString(length, alphabet)
		if err != nil {
			return "", err
		}
		if strings.ContainsAny(s, mixed[26:52]) && strings.ContainsAny(s, mixed[52:]) &&
			(token || strings.ContainsAny(s, mixed[:26])) {
			return s, nil
		}
	}
}

func main() {
	args := os.Args[1:]
	if filepath.Base(os.Args[0]) == "hy2-cert-deploy" {
		args = []string{"renew-hook"}
	}
	if err := run(args); err != nil {
		fmt.Fprintln(os.Stderr, "hy2:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 {
		switch args[0] {
		case "--version":
			fmt.Println(version)
			return nil
		case "--help", "-h":
			fmt.Println("hy2 — Hysteria 2 多用户终端管理\n用法：sudo hy2")
			return nil
		}
	}
	if len(args) == 1 && args[0] == "daemon" {
		c, err := loadConfig()
		if err != nil {
			return err
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return runDaemon(ctx, c)
	}
	if os.Geteuid() != 0 {
		return errors.New("请使用 root 或 sudo hy2")
	}
	switch {
	case len(args) == 0:
		c, err := loadConfig()
		if err != nil {
			return err
		}
		uiErr := runUI(c)
		if errors.Is(uiErr, uninstallRequested) {
			cmd := exec.Command("/bin/bash", "/usr/local/libexec/hy2/maintenance.sh", "--uninstall-confirmed")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			return cmd.Run()
		}
		return uiErr
	case len(args) == 3 && args[0] == "configure":
		return initConfig(args[1], args[2])
	case len(args) == 3 && args[0] == "deploy-cert":
		return deployCertificate(args[1], args[2])
	case len(args) == 1 && args[0] == "renew-hook":
		lineage := os.Getenv("RENEWED_LINEAGE")
		if lineage == "" {
			return errors.New("Certbot 未提供 RENEWED_LINEAGE")
		}
		c, err := loadConfig()
		if err != nil {
			return err
		}
		if lineage != "/etc/letsencrypt/live/hy2-"+c.Domain {
			return nil
		}
		return deployCertificate(lineage+"/fullchain.pem", lineage+"/privkey.pem")
	case len(args) == 3 && (args[0] == "allow-firewall" || args[0] == "remove-firewall"):
		return firewallCLI(args)
	case len(args) == 1 && args[0] == "install-core":
		return installInitialCore()
	default:
		return errors.New("未知参数，请运行 hy2 --help")
	}
}

func equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, errors.New("响应超出大小限制")
	}
	return b, err
}
