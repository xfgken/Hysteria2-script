package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const managerService = "hy2-manager.service"

var coreConfig = "/etc/hy2/server.yaml"
var lockPath = "/run/lock/hy2-admin.lock"

func initConfig(domain, portText string) error {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	p, err := strconv.Atoi(portText)
	if err != nil || p < 1 || p > 65535 || !validDomain(domain) {
		return errors.New("域名或 UDP 端口无效")
	}
	if _, err = os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		return errors.New("配置已存在或无法读取")
	}
	c := config{Domain: domain, Port: p}
	if c.Obfs, err = generatedCredential(false); err != nil {
		return err
	}
	if c.AuthKey, err = randomString(40, mixed); err != nil {
		return err
	}
	if c.StatsKey, err = randomString(40, mixed); err != nil {
		return err
	}
	return saveConfig(c)
}

func inheritWrite(path string, data []byte, mode os.FileMode) error {
	// Both configuration directories use setgid so atomic replacements inherit the service group.
	return writeAtomic(path, data, mode)
}

func saveConfig(c config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err = inheritWrite(coreConfig, []byte(fmt.Sprintf(`listen: ":%d"
tls:
  cert: %s/current/fullchain.pem
  key: %s/current/privkey.pem
  sniGuard: strict
obfs:
  type: salamander
  salamander:
    password: "%s"
auth:
  type: http
  http:
    url: "http://%s/auth/%s"
trafficStats:
  listen: "%s"
  secret: "%s"
`, c.Port, certRoot, certRoot, c.Obfs, authAddr, c.AuthKey, statsAddr, c.StatsKey)), 0640); err != nil {
		return err
	}
	return inheritWrite(configPath, append(data, '\n'), 0640)
}

func command(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(out), fmt.Errorf("%s 操作超时", name)
	}
	return string(out), err
}

func action(name string, args ...string) error {
	out, err := command(45*time.Second, name, args...)
	if err != nil {
		return fmt.Errorf("%s：%w：%s", name, err, strings.TrimSpace(out))
	}
	return nil
}

func adminLock() (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("另一项服务维护正在执行")
	}
	return f, nil
}

func readCertificate(path string) (*x509.Certificate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return readLeaf(raw)
}

func readLeaf(raw []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("证书格式无效")
	}
	return x509.ParseCertificate(block.Bytes)
}

func deployCertificate(certFile, keyFile string) error {
	c, err := loadConfig()
	if err != nil {
		return err
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return err
	}
	leaf := pair.Leaf
	if err = leaf.VerifyHostname(c.Domain); err != nil {
		return err
	}
	if time.Now().Before(leaf.NotBefore) || time.Now().After(leaf.NotAfter) {
		return errors.New("证书不在有效期内")
	}
	oldLink, _ := os.Readlink(filepath.Join(certRoot, "current"))
	// Use an unpredictable directory so repeated deploys for the same cert remain transactional.
	stage, err := os.MkdirTemp(certRoot, "bundle-")
	if err != nil {
		return err
	}
	deployed := false
	defer func() {
		if !deployed {
			os.RemoveAll(stage)
		}
	}()
	if err = os.Chmod(stage, os.ModeSetgid|0750); err != nil {
		return err
	}
	for _, item := range [][2]string{{certFile, "fullchain.pem"}, {keyFile, "privkey.pem"}} {
		content, readErr := os.ReadFile(item[0])
		if readErr != nil {
			return readErr
		}
		if err = writeAtomic(filepath.Join(stage, item[1]), content, 0640); err != nil {
			return err
		}
	}
	point := func(target string) error {
		tmp := filepath.Join(certRoot, ".swap-"+filepath.Base(stage))
		os.Remove(tmp)
		defer os.Remove(tmp)
		if err := os.Symlink(target, tmp); err != nil {
			return err
		}
		return os.Rename(tmp, filepath.Join(certRoot, "current"))
	}
	// A separate lock avoids collisions with renewal while an administrator changes services.
	lock, err := os.OpenFile(filepath.Join(certRoot, ".deploy.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	oldLink, _ = os.Readlink(filepath.Join(certRoot, "current"))
	if err = point(filepath.Base(stage)); err != nil {
		return err
	}
	if active, _ := command(2*time.Second, "systemctl", "is-active", "caddy.service"); strings.TrimSpace(active) == "active" && oldLink != "" {
		if err = action("caddy", "reload", "--config", "/etc/caddy/Caddyfile", "--force"); err != nil {
			rollbackErr := point(oldLink)
			if rollbackErr != nil {
				deployed = true
			}
			return errors.Join(err, rollbackErr)
		}
	}
	deployed = true
	if strings.HasPrefix(oldLink, "bundle-") && filepath.Base(oldLink) == oldLink {
		os.RemoveAll(filepath.Join(certRoot, oldLink))
	}
	return writeAtomic(filepath.Join(certRoot, "deployed"), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0640)
}

type release struct {
	Tag        string  `json:"tag_name"`
	Prerelease bool    `json:"prerelease"`
	Draft      bool    `json:"draft"`
	Assets     []asset `json:"assets"`
}

type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type semver [3]int

var versionPattern = regexp.MustCompile(`\bv?(2)\.(\d+)\.(\d+)\b`)

func parseVersion(value string) (semver, error) {
	match := versionPattern.FindStringSubmatch(value)
	if match == nil {
		return semver{}, errors.New("无法识别 Hysteria 2 版本")
	}
	var v semver
	for i := range v {
		var err error
		v[i], err = strconv.Atoi(match[i+1])
		if err != nil {
			return v, err
		}
	}
	return v, nil
}

func (v semver) String() string { return fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2]) }
func (v semver) newerThan(old semver) bool {
	for i := range v {
		if v[i] != old[i] {
			return v[i] > old[i]
		}
	}
	return false
}

func installedVersion(path string) (semver, error) {
	output, err := command(4*time.Second, path, "version")
	if err != nil {
		return semver{}, err
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Version:") {
			return parseVersion(line)
		}
	}
	return parseVersion(output)
}

func latestRelease() (semver, asset, error) {
	var rel release
	res, err := publicClient.Get(releaseURL)
	if err != nil {
		return semver{}, asset{}, errors.New("无法连接 GitHub 发布接口")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return semver{}, asset{}, fmt.Errorf("GitHub 发布接口 HTTP %d", res.StatusCode)
	}
	raw, err := readLimited(res.Body, 1<<20)
	if err != nil {
		return semver{}, asset{}, err
	}
	if err = json.Unmarshal(raw, &rel); err != nil {
		return semver{}, asset{}, err
	}
	v, err := parseVersion(rel.Tag)
	if err != nil || rel.Draft || rel.Prerelease || rel.Tag != "app/"+v.String() {
		return semver{}, asset{}, errors.New("没有可识别的官方稳定版")
	}
	want := "hysteria-linux-" + runtime.GOARCH
	for _, a := range rel.Assets {
		if a.Name == want {
			expected := "https://github.com/HyNetworks/hysteria/releases/download/" + rel.Tag + "/" + want
			if !strings.EqualFold(a.URL, expected) {
				return v, asset{}, errors.New("下载地址不符合官方发布路径")
			}
			return v, a, nil
		}
	}
	return v, asset{}, errors.New("发布中没有本机架构的核心")
}

func downloadCore(a asset, v semver) (string, error) {
	digest, err := hex.DecodeString(strings.TrimPrefix(a.Digest, "sha256:"))
	if !strings.HasPrefix(a.Digest, "sha256:") || err != nil || len(digest) != sha256.Size || a.Size <= 0 || a.Size > 100<<20 {
		return "", errors.New("官方发布缺少有效的 SHA-256 或文件大小")
	}
	f, err := os.CreateTemp(filepath.Dir(corePath), ".hysteria-new-")
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		f.Close()
		if !keep {
			os.Remove(f.Name())
		}
	}()
	client := &http.Client{Timeout: 90 * time.Second, Transport: publicClient.Transport}
	res, err := client.Get(a.URL)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("核心下载 HTTP %d", res.StatusCode)
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(res.Body, a.Size+1))
	if err != nil {
		return "", err
	}
	if size != a.Size || !equal(string(digest), string(hash.Sum(nil))) {
		return "", errors.New("核心文件校验失败")
	}
	if err = f.Chmod(0755); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	if actual, err := installedVersion(f.Name()); err != nil || actual != v {
		return "", errors.New("核心程序版本与发布不一致")
	}
	keep = true
	return f.Name(), nil
}

func installInitialCore() error {
	v, a, err := latestRelease()
	if err != nil {
		return err
	}
	path, err := downloadCore(a, v)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	return os.Rename(path, corePath)
}

func coreHealthy(port int) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		pid, _ := command(time.Second, "systemctl", "show", "-p", "MainPID", "--value", service)
		pid = strings.TrimSpace(pid)
		active, _ := command(time.Second, "systemctl", "is-active", service)
		if process, err := strconv.Atoi(pid); err == nil && process > 0 && strings.TrimSpace(active) == "active" {
			socket, _ := command(time.Second, "ss", "-H", "-lunp", "sport", "=", ":"+strconv.Itoa(port))
			if strings.Contains(socket, "pid="+pid+",") {
				return nil
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("Hysteria 2 未通过 UDP %d 监听检查", port)
}

func runUpdate(c config) (string, bool) {
	old, err := installedVersion(corePath)
	if err != nil {
		return "无法读取当前核心版本", false
	}
	latest, a, err := latestRelease()
	if err != nil {
		return fmt.Sprintf("%s · 暂无法检查更新：%v", old, err), false
	}
	if !latest.newerThan(old) {
		return fmt.Sprintf("Hysteria 2 %s · 已是最新版", old), true
	}
	lock, err := adminLock()
	if err != nil {
		return err.Error(), false
	}
	defer lock.Close()
	old, err = installedVersion(corePath)
	if err != nil {
		return "无法读取当前核心版本", false
	}
	if !latest.newerThan(old) {
		return fmt.Sprintf("Hysteria 2 %s · 已是最新版", old), true
	}
	fmt.Printf("发现 Hysteria 2 %s → %s，正在下载并校验……\n", old, latest)
	path, err := downloadCore(a, latest)
	if err != nil {
		return fmt.Sprintf("更新失败 · 保留 %s：%v", old, err), false
	}
	defer os.Remove(path)
	backup := corePath + ".previous"
	os.Remove(backup)
	if err = os.Link(corePath, backup); err != nil {
		return fmt.Sprintf("无法保留旧核心：%v", err), false
	}
	if err = os.Rename(path, corePath); err != nil {
		os.Remove(backup)
		return fmt.Sprintf("无法替换核心：%v", err), false
	}
	if err = action("systemctl", "restart", service); err == nil {
		err = coreHealthy(c.Port)
	}
	if err == nil {
		os.Remove(backup)
		return fmt.Sprintf("更新成功 · %s → %s", old, latest), true
	}
	if restoreErr := os.Rename(backup, corePath); restoreErr != nil {
		return fmt.Sprintf("更新失败，恢复核心失败：%v", restoreErr), false
	}
	if restoreErr := action("systemctl", "restart", service); restoreErr != nil {
		return fmt.Sprintf("更新失败，旧核心重启失败：%v", restoreErr), false
	}
	if restoreErr := coreHealthy(c.Port); restoreErr != nil {
		return fmt.Sprintf("更新失败，旧核心监听异常：%v", restoreErr), false
	}
	return fmt.Sprintf("更新失败 · 已恢复 %s", old), false
}

func ufwActive() (bool, error) {
	if _, err := exec.LookPath("ufw"); errors.Is(err, exec.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	out, err := command(3*time.Second, "ufw", "status")
	if err != nil {
		return false, fmt.Errorf("无法读取 UFW 状态：%w", err)
	}
	return strings.HasPrefix(out, "Status: active"), nil
}

func addFirewall(port int, protocol string) (bool, error) {
	active, err := ufwActive()
	if err != nil || !active {
		return false, err
	}
	number := strconv.Itoa(port)
	out, err := command(4*time.Second, "ufw", "show", "added")
	if err != nil {
		return false, err
	}
	rule := regexp.MustCompile(`(?m)^ufw allow (in )?` + number + `/` + protocol + `( |$)`)
	if rule.MatchString(out) {
		return false, nil
	}
	tag := "hy2-managed-" + number + "-" + protocol
	err = action("ufw", "allow", number+"/"+protocol, "comment", tag)
	return err == nil, err
}

func removeFirewall(port int, protocol string) error {
	active, err := ufwActive()
	if err != nil || !active {
		return err
	}
	tag := "hy2-managed-" + strconv.Itoa(port) + "-" + protocol
	pattern := regexp.MustCompile(`^\[\s*(\d+)\].*#\s*` + tag + `\s*$`)
	for range 4 {
		out, err := command(4*time.Second, "ufw", "status", "numbered")
		if err != nil {
			return err
		}
		id := ""
		for _, line := range strings.Split(out, "\n") {
			match := pattern.FindStringSubmatch(strings.TrimSpace(line))
			if len(match) > 0 {
				id = match[1]
				break
			}
		}
		if id == "" {
			return nil
		}
		if err = action("ufw", "--force", "delete", id); err != nil {
			return err
		}
	}
	return errors.New("未清理完脚本创建的防火墙规则")
}

func changePort(c config, newPort int) (config, error) {
	if newPort == c.Port {
		return c, nil
	}
	lock, err := adminLock()
	if err != nil {
		return c, err
	}
	defer lock.Close()
	current, err := loadConfig()
	if err != nil {
		return c, err
	}
	if current != c {
		return current, errors.New("配置已变更，请重试")
	}
	out, err := command(3*time.Second, "ss", "-H", "-lun", "sport", "=", ":"+strconv.Itoa(newPort))
	if err != nil {
		return c, err
	}
	if strings.TrimSpace(out) != "" {
		return c, errors.New("新 UDP 端口已占用")
	}
	added, err := addFirewall(newPort, "udp")
	if err != nil {
		return c, err
	}
	next := c
	next.Port = newPort
	apply := func(conf config) error {
		if err := saveConfig(conf); err != nil {
			return err
		}
		if err := action("systemctl", "restart", managerService, service); err != nil {
			return err
		}
		return coreHealthy(conf.Port)
	}
	if err = apply(next); err != nil {
		rollbackErr := apply(c)
		if added {
			rollbackErr = errors.Join(rollbackErr, removeFirewall(newPort, "udp"))
		}
		return c, errors.Join(err, rollbackErr)
	}
	return next, removeFirewall(c.Port, "udp")
}

func kick(c config, id int64) error {
	return kickAccounts(c, []int64{id})
}

func kickAccounts(c config, ids []int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = strconv.FormatInt(id, 10)
	}
	body, err := json.Marshal(names)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+statsAddr+"/kick", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.StatsKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := localClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("断开会话 HTTP %d", resp.StatusCode)
	}
	return nil
}

func firewallCLI(args []string) error {
	port, err := strconv.Atoi(args[1])
	if err != nil || port < 1 || port > 65535 || (args[2] != "tcp" && args[2] != "udp") {
		return errors.New("无效端口或传输协议")
	}
	if args[0] == "remove-firewall" {
		return removeFirewall(port, args[2])
	}
	added, err := addFirewall(port, args[2])
	if added {
		fmt.Println("added")
	}
	return err
}
