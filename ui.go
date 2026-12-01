package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"
	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	reset       = "\x1b[0m"
	blue        = "\x1b[94m"
	cyan        = "\x1b[96m"
	gray        = "\x1b[37m"
	green       = "\x1b[92m"
	red         = "\x1b[91m"
	yellow      = "\x1b[93m"
	clearScreen = "\x1b[2J\x1b[H"
)

type ui struct {
	db       *sql.DB
	config   config
	reader   *bufio.Reader
	status   string
	upToDate bool
}

func runUI(c config) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("请在交互终端运行 hy2；SSH 远程执行时分配 TTY")
	}
	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	fmt.Println("正在检查 Hysteria 2 更新……")
	status, ok := runUpdate(c)
	m := ui{db: db, config: c, reader: bufio.NewReader(os.Stdin), status: status, upToDate: ok}
	for {
		choice, err := m.home()
		if err != nil {
			return err
		}
		switch choice {
		case "0":
			return nil
		case "1":
			err = m.users()
		case "2":
			err = m.subscriptions()
		case "3":
			err = m.traffic()
		case "4":
			err = m.services()
		case "5":
			err = m.connections()
		}
		if err != nil {
			if errors.Is(err, os.ErrClosed) {
				return nil
			}
			m.notice(err.Error(), red)
		}
	}
}

type overviewData struct {
	users []account
	view  overview
	err   error
}

func (m *ui) overview() overviewData {
	return m.overviewWithKey(m.config.StatsKey)
}

func (m *ui) overviewWithKey(statsKey string) overviewData {
	var d overviewData
	d.users, d.err = listUsers(m.db)
	if d.err != nil {
		return d
	}
	requestJSON(context.Background(), "http://"+authAddr+"/overview", statsKey, &d.view)
	if time.Since(d.view.At) > 4*time.Second {
		d.view.OnlineOK = false
		d.view.TrafficOK = false
	}
	return d
}

func amount(bytes float64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	unit := 0
	for bytes >= 1000 && unit < len(units)-1 {
		bytes /= 1000
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%.0f %s", bytes, units[unit])
	}
	return fmt.Sprintf("%.2f %s", bytes, units[unit])
}

func rate(value float64, available bool) string {
	if !available {
		return "—"
	}
	return amount(value) + "/s"
}

type cell struct {
	row, col, width int
	text, color     string
	right           bool
}

func fit(value string, width int, right bool) string {
	if width < 1 {
		return ""
	}
	value = runewidth.Truncate(value, width, "…")
	spaces := strings.Repeat(" ", max(0, width-runewidth.StringWidth(value)))
	if right {
		return spaces + value
	}
	return value + spaces
}

func writeCell(screen *strings.Builder, c cell) {
	fmt.Fprintf(screen, "\x1b[%d;%dH%s%s%s", c.row, c.col, c.color, fit(c.text, c.width, c.right), reset)
}

func dims() (int, int) {
	width, height, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 80, 24
	}
	return width, height
}

func (d overviewData) totals() (int, int, float64, float64, float64) {
	online, connections := 0, 0
	up, down, total := 0.0, 0.0, 0.0
	for _, user := range d.users {
		v := d.view.Users[user.ID]
		if v.Connections > 0 {
			online++
		}
		connections += v.Connections
		up += v.Up
		down += v.Down
		total += float64(user.Up) + float64(user.Down)
	}
	return online, connections, up, down, total
}

func (m *ui) home() (string, error) {
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer term.Restore(fd, state)
	defer fmt.Print(reset + "\r\n")
	data := m.overview()
	results := make(chan overviewData, 1)
	next := time.Now().Add(time.Second)
	pending := false
	width, height := dims()
	page := 0
	prompt, input := 0, ""
	var previous []cell
	var shownIDs []int64
	draw := func(force bool) {
		var out strings.Builder
		compact := width < 66
		room := max(1, height-12)
		page = min(page, max(0, (len(data.users)-1)/room))
		start := page * room
		end := min(start+room, len(data.users))
		shown := data.users[start:end]
		key := make([]int64, len(shown))
		for i, u := range shown {
			key[i] = u.ID
		}
		force = force || !slices.Equal(key, shownIDs)
		shownIDs = key
		prompt = min(height, max(2, 12+len(shown)))
		if force {
			out.WriteString(clearScreen)
			writeCell(&out, cell{row: 1, col: 1, width: width, text: "Hysteria 2 管理", color: blue})
			color := yellow
			if m.upToDate {
				color = green
			}
			writeCell(&out, cell{row: 2, col: 1, width: width, text: m.status, color: color})
		}
		var now []cell
		online, _, up, down, total := data.totals()
		onlineText := "在线状态未知"
		if data.view.OnlineOK {
			onlineText = fmt.Sprintf("在线 %d / %d", online, len(data.users))
		}
		now = append(now, cell{row: 3, col: 1, width: width, text: onlineText})
		if data.err != nil {
			now = append(now, cell{row: 4, col: 1, width: width, text: "读取用户失败", color: red})
		}
		if len(data.users) == 0 && data.err == nil {
			now = append(now, cell{row: 5, col: 1, width: width, text: "暂无用户", color: gray})
		}
		if len(shown) > 0 && height >= 14 && width >= 35 {
			labels := []string{"名称", "状态", "连接", "上传", "下载", "累计"}
			widths := []int{max(8, width-52), 6, 5, 12, 12, 11}
			if compact {
				widths = []int{max(6, width-39), 5, 4, 9, 9, 8}
			}
			pos := 1
			for i, label := range labels {
				if force {
					writeCell(&out, cell{4, pos, widths[i], label, gray, i > 0})
				}
				for line, u := range shown {
					v := data.view.Users[u.ID]
					status, color, n := "未知", gray, "—"
					if data.view.OnlineOK {
						status, color, n = "离线", red, strconv.Itoa(v.Connections)
						if v.Connections > 0 {
							status, color = "在线", green
						}
					}
					values := []string{u.Name, status, n, rate(v.Up, data.view.TrafficOK), rate(v.Down, data.view.TrafficOK), amount(float64(u.Up) + float64(u.Down))}
					paint := ""
					if i == 0 {
						paint = color
					}
					now = append(now, cell{5 + line, pos, widths[i], values[i], paint, i > 0})
				}
				pos += widths[i]
			}
		}
		footer := max(6, 6+len(shown))
		now = append(now, cell{footer, 1, width, fmt.Sprintf("总上传 %s  总下载 %s  累计 %s", rate(up, data.view.TrafficOK), rate(down, data.view.TrafficOK), amount(total)), gray, false})
		if len(data.users) > room {
			now = append(now, cell{footer + 1, 1, width, fmt.Sprintf("第 %d / %d 页   P 上一页 · N 下一页", page+1, (len(data.users)+room-1)/room), cyan, false})
		}
		if force && height >= 12 {
			writeCell(&out, cell{prompt - 4, 1, width, strings.Repeat("─", width), gray, false})
			writeCell(&out, cell{prompt - 3, 1, width, "1 用户管理    2 节点与订阅    3 流量详情", cyan, false})
			writeCell(&out, cell{prompt - 2, 1, width, "4 服务管理    5 用户连接日志  0 退出", cyan, false})
		}
		if force {
			previous = nil
		}
		type position struct{ row, col int }
		oldCells := make(map[position]cell, len(previous))
		for _, c := range previous {
			oldCells[position{c.row, c.col}] = c
		}
		var changes strings.Builder
		for _, c := range now {
			pos := position{c.row, c.col}
			if c.row <= height && c != oldCells[pos] {
				writeCell(&changes, c)
			}
			delete(oldCells, pos)
		}
		for _, c := range oldCells {
			if c.row <= height {
				c.text = ""
				writeCell(&changes, c)
			}
		}
		if changes.Len() > 0 {
			if !force {
				out.WriteString("\x1b7")
			}
			out.WriteString(changes.String())
			if !force {
				out.WriteString("\x1b8")
			}
		}
		previous = now
		if force {
			prefix := "请选择 [0–5] > "
			fmt.Fprintf(&out, "\x1b[%d;1H%s\x1b[K", prompt, prefix+input)
		}
		if out.Len() != 0 {
			fmt.Print(out.String())
		}
	}
	draw(true)
	for {
		select {
		case data = <-results:
			pending = false
			draw(false)
		default:
		}
		if !pending && time.Now().After(next) {
			pending = true
			next = time.Now().Add(time.Second)
			statsKey := m.config.StatsKey
			go func() { results <- m.overviewWithKey(statsKey) }()
		}
		w, h := dims()
		if w != width || h != height {
			width, height = w, h
			draw(true)
		}
		key, err := terminalKey(fd, 90)
		if err != nil {
			return "", err
		}
		switch {
		case key == 3 || key == 4:
			return "0", nil
		case key == 'n' || key == 'N':
			page++
			draw(true)
		case key == 'p' || key == 'P':
			page = max(0, page-1)
			draw(true)
		case key >= '0' && key <= '5':
			input = string(key)
			fmt.Printf("\x1b[%d;1H请选择 [0–5] > %s\x1b[K", prompt, input)
		case key == 127 || key == 8:
			input = ""
			fmt.Printf("\x1b[%d;1H请选择 [0–5] > \x1b[K", prompt)
		case (key == '\r' || key == '\n') && input != "":
			return input, nil
		}
	}
}

func terminalKey(fd int, timeout int) (byte, error) {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(poll, timeout)
	if errors.Is(err, unix.EINTR) || n == 0 {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if poll[0].Revents&unix.POLLIN == 0 {
		return 0, os.ErrClosed
	}
	var buffer [1]byte
	read, err := unix.Read(fd, buffer[:])
	if errors.Is(err, unix.EINTR) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if read == 0 {
		return 0, os.ErrClosed
	}
	return buffer[0], nil
}

func (m *ui) input(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := m.reader.ReadString('\n')
	if err != nil {
		return "", os.ErrClosed
	}
	return strings.TrimSpace(line), nil
}

func title(name string) { fmt.Print(clearScreen, blue, name, reset, "\n\n") }
func (m *ui) notice(text, color string) {
	fmt.Println(color + text + reset)
	m.input("按回车返回 > ")
}

func (m *ui) choose(name string) (account, bool, error) {
	users, err := listUsers(m.db)
	if err != nil {
		return account{}, false, err
	}
	for {
		title(name)
		if len(users) == 0 {
			fmt.Println("暂无用户")
		}
		for i, u := range users {
			fmt.Printf("%s%d%s  %s\n", cyan, i+1, reset, u.Name)
		}
		fmt.Println(cyan + "0" + reset + "  返回")
		value, err := m.input("\n请选择用户 > ")
		if err != nil || value == "0" {
			return account{}, false, err
		}
		i, err := strconv.Atoi(value)
		if err == nil && i >= 1 && i <= len(users) {
			return users[i-1], true, nil
		}
	}
}

func (m *ui) users() error {
	for {
		title("用户管理")
		data := m.overview()
		if data.err != nil {
			return data.err
		}
		for _, u := range data.users {
			color := gray
			if data.view.OnlineOK {
				color = red
				if data.view.Users[u.ID].Connections > 0 {
					color = green
				}
			}
			fmt.Println(color + u.Name + reset)
		}
		if len(data.users) == 0 {
			fmt.Println("暂无用户")
		}
		fmt.Println("\n" + cyan + "1" + reset + " 新建用户    " + cyan + "2" + reset + " 管理已有用户    " + cyan + "0" + reset + " 返回")
		key, err := m.input("> ")
		if err != nil {
			return err
		}
		switch key {
		case "0":
			return nil
		case "1":
			name, err := m.input("自定义名称 > ")
			if err != nil {
				return err
			}
			if err = validateName(name); err != nil {
				m.notice(err.Error(), red)
				continue
			}
			fmt.Printf("名称：%s（创建后固定）\n连接密码和订阅码将自动生成。\n", name)
			ok, err := m.input("确认创建？ [y/N] > ")
			if err != nil {
				return err
			}
			if strings.EqualFold(ok, "y") {
				err = createUser(m.db, name, m.config.Obfs)
				if err != nil {
					m.notice(err.Error(), red)
				} else {
					m.notice("已创建 · 可在「节点与订阅」查看链接", green)
				}
			}
		case "2":
			u, ok, err := m.choose("管理已有用户")
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			fmt.Printf("\n%s\n1 重置连接密码   2 重置订阅码   3 删除用户   0 返回\n", u.Name)
			choice, err := m.input("> ")
			if err != nil {
				return err
			}
			ops := map[string]string{"1": "password", "2": "token", "3": "delete"}
			op := ops[choice]
			if op == "" {
				continue
			}
			confirm, err := m.input("确认执行？ [y/N] > ")
			if err != nil {
				return err
			}
			if !strings.EqualFold(confirm, "y") {
				continue
			}
			err = changeUser(m.db, u.ID, op, m.config.Obfs)
			if err != nil {
				m.notice(err.Error(), red)
				continue
			}
			if op != "token" {
				if err = kick(m.config, u.ID); err != nil {
					m.notice("操作成功，旧凭据已失效；断开现有连接失败："+err.Error(), yellow)
					continue
				}
			}
			m.notice("操作成功", green)
		}
	}
}

func (m *ui) subscriptions() error {
	u, ok, err := m.choose("节点与订阅")
	if err != nil || !ok {
		return err
	}
	title("节点与订阅 · " + u.Name)
	url := subURL(m.config, u)
	fmt.Printf("Clash HTTPS 订阅：\n%s\n\nHysteria 2 节点：\n%s\n\n", url, nodeURL(m.config, u))
	qr, err := qrcode.New(url, qrcode.Medium)
	if err != nil {
		return err
	}
	renderQR(qr.Bitmap())
	_, err = m.input("\n0 返回 > ")
	return err
}

func renderQR(pixels [][]bool) {
	width, _ := dims()
	if len(pixels) > width-2 {
		fmt.Println("终端太窄，请复制 Clash HTTPS 链接。")
		return
	}
	var out strings.Builder
	const black = "0"
	const white = "15"
	for y := 0; y < len(pixels); y += 2 {
		for x := range pixels[y] {
			top, bottom := white, white
			if pixels[y][x] {
				top = black
			}
			if y+1 < len(pixels) && pixels[y+1][x] {
				bottom = black
			}
			fmt.Fprintf(&out, "\x1b[38;5;%s;48;5;%sm▀", top, bottom)
		}
		out.WriteString(reset + "\n")
	}
	fmt.Print(out.String())
}

func (m *ui) traffic() error {
	u, ok, err := m.choose("流量详情")
	if err != nil || !ok {
		return err
	}
	title("流量详情 · " + u.Name)
	fmt.Println("实时上传：\n实时下载：\n累计上传：\n累计下载：\n累计流量：")
	records, err := history(m.db, u.ID)
	if err != nil {
		return err
	}
	_, h := dims()
	fmt.Println("\n最近有用量的日期（北京时间）")
	for _, line := range records[:min(len(records), max(0, h-12))] {
		fmt.Println(line)
	}
	if len(records) == 0 {
		fmt.Println("暂无历史用量")
	}
	fmt.Print("\n0 返回 > ")
	var old [5]string
	return animated(func() {
		data := m.overview()
		up, down := "—", "—"
		if value := data.view.Users[u.ID]; data.view.TrafficOK {
			up, down = rate(value.Up, true), rate(value.Down, true)
		}
		m.db.QueryRow(`SELECT uploaded,downloaded FROM users WHERE id=?`, u.ID).Scan(&u.Up, &u.Down)
		next := []string{up, down, amount(float64(u.Up)), amount(float64(u.Down)), amount(float64(u.Up) + float64(u.Down))}
		var out strings.Builder
		for i, value := range next {
			if old[i] != value {
				fmt.Fprintf(&out, "\x1b[%d;13H%s\x1b[K", 3+i, value)
				old[i] = value
			}
		}
		if out.Len() > 0 {
			fmt.Printf("\x1b7%s\x1b8", out.String())
		}
	})
}

func animated(update func()) error {
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, state)
	defer fmt.Print(reset + "\r\n")
	last := time.Time{}
	for {
		if time.Since(last) >= time.Second {
			update()
			last = time.Now()
		}
		key, err := terminalKey(fd, 100)
		if err != nil {
			return err
		}
		if key == '0' || key == 3 || key == 4 {
			return nil
		}
	}
}

func formatTime(micros int64) string {
	return time.UnixMicro(micros).In(beijing).Format("2006-01-02 15:04:05")
}

func (m *ui) connections() error {
	u, ok, err := m.choose("用户连接日志")
	if err != nil || !ok {
		return err
	}
	for page := 0; ; {
		title("用户连接日志 · " + u.Name)
		records, more, err := readSessions(m.db, u.ID, page)
		if err != nil {
			return err
		}
		fmt.Printf("北京时间 · 第 %d 页\n\n", page+1)
		if len(records) == 0 {
			fmt.Println("暂无连接记录")
		}
		fmt.Println("接入时间               断开时间               连接时长")
		for _, s := range records {
			fmt.Println(sessionLine(s))
		}
		fmt.Print("\n1 上一页    2 下一页    0 返回\n> ")
		key, err := m.logKey(u.ID, page, records)
		if err != nil {
			return err
		}
		switch key {
		case "0":
			return nil
		case "1":
			page = max(0, page-1)
		case "2":
			if more {
				page++
			}
		}
	}
}

func sessionLine(s session) string {
	end, color, elapsed := "仍在线", green, time.Since(time.UnixMicro(s.Start))
	if s.End != 0 {
		end, color, elapsed = formatTime(s.End), red, time.Duration(s.End-s.Start)*time.Microsecond
	}
	duration := max(0, elapsed.Truncate(time.Second)).String()
	if s.Unknown != 0 {
		end, color, duration = "断开时间未知", yellow, "—"
	}
	return fmt.Sprintf("%s%s%s    %s%s%s    %s", green, formatTime(s.Start), reset, color, fit(end, 19, false), reset, duration)
}

func (m *ui) logKey(id int64, page int, records []session) (string, error) {
	width, height := dims()
	// Wrapping would make absolute output positions inaccurate on a narrow terminal.
	if width < 61 || height < 10 {
		return m.input("")
	}
	scroll := max(0, len(records)+8-height)
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer term.Restore(fd, state)
	defer fmt.Print(reset + "\r\n")
	value, last := "", time.Now()
	previous := make([]string, len(records))
	for i, s := range records {
		previous[i] = sessionLine(s)
	}
	for {
		if time.Since(last) >= time.Second {
			var out strings.Builder
			fresh, _, err := readSessions(m.db, id, page)
			if err == nil {
				for i := range records {
					line := ""
					if i < len(fresh) {
						line = sessionLine(fresh[i])
					}
					if row := 6 + i - scroll; row > 0 && line != previous[i] {
						fmt.Fprintf(&out, "\x1b[%d;1H%s\x1b[K", row, line)
						previous[i] = line
					}
				}
			}
			if out.Len() > 0 {
				fmt.Printf("\x1b7%s\x1b8", out.String())
			}
			last = time.Now()
		}
		key, err := terminalKey(fd, 100)
		if err != nil {
			return "", err
		}
		switch {
		case key == 3 || key == 4:
			return "0", nil
		case key >= '0' && key <= '2':
			if value != "" {
				fmt.Print("\b")
			}
			value = string(key)
			fmt.Print(value)
		case key == 127 || key == 8:
			if value != "" {
				fmt.Print("\b \b")
				value = ""
			}
		case (key == '\r' || key == '\n') && value != "":
			return value, nil
		}
	}
}

func (m *ui) services() error {
	for {
		title("服务管理")
		fmt.Printf("节点域名：%s\n节点端口：%d/UDP\n", m.config.Domain, m.config.Port)
		for _, entry := range [][2]string{{"Hysteria 2", service}, {"管理后台", managerService}, {"订阅 HTTPS", "caddy.service"}} {
			state, _ := command(time.Second, "systemctl", "is-active", entry[1])
			color := red
			if strings.TrimSpace(state) == "active" {
				state, color = "运行中", green
			}
			fmt.Printf("%s：%s%s%s\n", entry[0], color, strings.TrimSpace(state), reset)
		}
		fmt.Println("\n1 设置 UDP 端口    2 证书详情    3 服务日志\n4 重启 Hysteria 2  5 检查更新    0 返回")
		key, err := m.input("> ")
		if err != nil {
			return err
		}
		switch key {
		case "0":
			return nil
		case "1":
			value, err := m.input("新 UDP 端口 > ")
			if err != nil {
				return err
			}
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || port > 65535 {
				m.notice("无效端口", red)
				continue
			}
			fmt.Printf("请在云安全组放行 %d/UDP。变更后客户端需要刷新订阅。\n", port)
			ok, err := m.input("确认换端口？ [y/N] > ")
			if err != nil {
				return err
			}
			if strings.EqualFold(ok, "y") {
				c, err := changePort(m.config, port)
				m.config = c
				if err != nil {
					m.notice(err.Error(), red)
				} else {
					m.notice("端口已应用", green)
				}
			}
		case "2":
			m.certDetails()
		case "3":
			title("服务日志")
			out, err := command(4*time.Second, "journalctl", "--no-pager", "-u", service, "-u", managerService, "-n", "25")
			if err != nil {
				m.notice("无法读取服务日志", red)
			} else {
				m.notice(out, gray)
			}
		case "4":
			lock, err := adminLock()
			if err == nil {
				err = action("systemctl", "restart", service)
				if err == nil {
					err = coreHealthy(m.config.Port)
				}
				lock.Close()
			}
			if err != nil {
				m.notice(err.Error(), red)
			} else {
				m.notice("服务已重启", green)
			}
		case "5":
			m.status, m.upToDate = runUpdate(m.config)
			color := yellow
			if m.upToDate {
				color = green
			}
			m.notice(m.status, color)
		}
	}
}

func (m *ui) certDetails() {
	title("证书详情")
	cert, err := readCertificate(certRoot + "/current/fullchain.pem")
	if err != nil {
		m.notice("无法读取证书："+err.Error(), red)
		return
	}
	now := time.Now()
	fmt.Printf("绑定域名：%s\n证书覆盖：%s\n签发机构：%s\n生效时间：%s\n到期时间：%s（北京时间）\n剩余：%d 天\n", m.config.Domain, strings.Join(cert.DNSNames, ", "), cert.Issuer.String(), formatTime(cert.NotBefore.UnixMicro()), formatTime(cert.NotAfter.UnixMicro()), max(0, int((time.Until(cert.NotAfter)+24*time.Hour-1)/(24*time.Hour))))
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		fmt.Println(red + "状态：证书当前无效" + reset)
	} else {
		fmt.Println(green + "状态：证书有效" + reset)
	}
	timer, _ := command(2*time.Second, "systemctl", "is-active", "certbot.timer")
	if strings.TrimSpace(timer) == "active" {
		fmt.Println("自动续期：已启用")
	} else {
		fmt.Println(yellow + "自动续期：定时器未运行" + reset)
	}
	if data, err := os.ReadFile(certRoot + "/deployed"); err == nil {
		if stamp, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data))); err == nil {
			fmt.Println("最近部署：" + formatTime(stamp.UnixMicro()) + "（北京时间）")
		}
	}
	if result, _ := command(2*time.Second, "systemctl", "show", "-p", "Result", "--value", "certbot.service"); result != "" {
		fmt.Println("最近一次续期任务状态：" + strings.TrimSpace(result))
	}
	m.input("\n0 返回 > ")
}
