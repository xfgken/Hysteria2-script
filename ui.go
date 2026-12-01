package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-runewidth"
	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	reset       = "\x1b[0m"
	blue        = "\x1b[94m"
	gray        = "\x1b[37m"
	green       = "\x1b[92m"
	red         = "\x1b[91m"
	yellow      = "\x1b[93m"
	clearScreen = "\x1b[2J\x1b[H"
	appTitle    = "Hysteria 2 管理"
	headingRows = 4
	enterScreen = "\x1b[?1049h\x1b[?1007l"
	leaveScreen = reset + "\x1b[?1007h\x1b[?1049l"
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
	initial, err := term.GetState(int(os.Stdin.Fd()))
	if err != nil {
		return err
	}
	fmt.Print(enterScreen)
	defer fmt.Print(leaveScreen)
	signals := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(signals, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	defer signal.Stop(signals)
	defer close(done)
	go func() {
		select {
		case <-done:
		case <-signals:
			term.Restore(int(os.Stdin.Fd()), initial)
			fmt.Print(leaveScreen)
			os.Exit(130)
		}
	}()
	title("正在检查 Hysteria 2 更新")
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
		case "6":
			var removed bool
			removed, err = m.uninstall()
			if removed {
				return err
			}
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
	defer fmt.Print(reset)
	data := m.overview()
	results := make(chan overviewData, 1)
	next := time.Now().Add(refreshInterval)
	pending := false
	width, height := dims()
	page := 0
	prompt, input := 0, ""
	var previous []cell
	var shownIDs []int64
	draw := func(force bool) {
		var out strings.Builder
		compact := width < 66
		room := max(1, height-15)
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
		prompt = min(height, max(2, 15+len(shown)))
		if force {
			out.WriteString(clearScreen)
			writeHeading(&out, width)
			color := yellow
			if m.upToDate {
				color = green
			}
			writeCell(&out, cell{row: 3, col: 1, width: width, text: m.status, color: color})
		}
		var now []cell
		online, _, up, down, total := data.totals()
		onlineText := "在线状态未知"
		if data.view.OnlineOK {
			onlineText = fmt.Sprintf("在线 %d / %d", online, len(data.users))
		}
		now = append(now, cell{row: 4, col: 1, width: width, text: onlineText})
		if data.err != nil {
			now = append(now, cell{row: 5, col: 1, width: width, text: "读取用户失败", color: red})
		}
		if len(data.users) == 0 && data.err == nil {
			now = append(now, cell{row: 6, col: 1, width: width, text: "暂无用户", color: gray})
		}
		if len(shown) > 0 && height >= 16 && width >= 42 {
			labels := []string{"名称", "状态", "连接", "上传", "下载", "累计"}
			widths := []int{width - 53, 5, 4, 11, 11, 15}
			if compact {
				widths = []int{width - 34, 4, 4, 7, 7, 5}
			}
			if force {
				writeCell(&out, cell{5, 1, width, tableRule(widths, "┌", "┬", "┐"), gray, false})
				writeCell(&out, cell{7, 1, width, tableRule(widths, "├", "┼", "┤"), gray, false})
				writeCell(&out, cell{8 + len(shown), 1, width, tableRule(widths, "└", "┴", "┘"), gray, false})
				for row := 6; row <= 7+len(shown); row++ {
					if row == 7 {
						continue
					}
					col := 1
					for _, n := range widths {
						writeCell(&out, cell{row, col, 1, "│", gray, false})
						col += n + 1
					}
					writeCell(&out, cell{row, col, 1, "│", gray, false})
				}
			}
			pos := 2
			for i, label := range labels {
				if force {
					writeCell(&out, cell{6, pos, widths[i], label, gray, i > 0})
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
					values := []string{displayName(u.Name), status, n, rate(v.Up, data.view.TrafficOK), rate(v.Down, data.view.TrafficOK), amount(float64(u.Up) + float64(u.Down))}
					paint := ""
					if i == 0 {
						paint = color
					}
					now = append(now, cell{8 + line, pos, widths[i], values[i], paint, i > 0})
				}
				pos += widths[i] + 1
			}
		} else if len(shown) > 0 {
			now = append(now, cell{5, 1, width, "请扩大终端以查看用户表。", gray, false})
		}
		footer := 9 + len(shown)
		now = append(now, cell{footer, 1, width, fmt.Sprintf("总上传 %s  总下载 %s  累计 %s", rate(up, data.view.TrafficOK), rate(down, data.view.TrafficOK), amount(total)), gray, false})
		if len(data.users) > room {
			now = append(now, cell{footer + 1, 1, width, fmt.Sprintf("第 %d / %d 页   P 上一页 · N 下一页", page+1, (len(data.users)+room-1)/room), "", false})
		}
		if force && height >= 12 {
			writeCell(&out, cell{prompt - 4, 1, width, strings.Repeat("─", width), gray, false})
			writeCell(&out, cell{prompt - 3, 1, width, "1 用户管理    2 节点与订阅    3 流量详情", "", false})
			writeCell(&out, cell{prompt - 2, 1, width, "4 服务管理    5 连接日志    6 卸载    0 退出", "", false})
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
			prefix := "请选择 [0–6] > "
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
			next = time.Now().Add(refreshInterval)
			statsKey := m.config.StatsKey
			go func() { results <- m.overviewWithKey(statsKey) }()
		}
		w, h := dims()
		if w != width || h != height {
			width, height = w, h
			draw(true)
		}
		key, err := terminalKey(fd, 45)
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
		case key >= '0' && key <= '6':
			input = string(key)
			fmt.Printf("\x1b[%d;1H请选择 [0–6] > %s\x1b[K", prompt, input)
		case key == 127 || key == 8:
			input = ""
			fmt.Printf("\x1b[%d;1H请选择 [0–6] > \x1b[K", prompt)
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

func tableRule(widths []int, left, join, right string) string {
	segments := make([]string, len(widths))
	for i, width := range widths {
		segments[i] = strings.Repeat("─", width)
	}
	return left + strings.Join(segments, join) + right
}

func writeHeading(out *strings.Builder, width int) {
	termName := os.Getenv("TERM")
	native := os.Getenv("XTERM_VERSION") != "" || strings.EqualFold(os.Getenv("TERM_PROGRAM"), "xterm") ||
		termName == "vt220" || termName == "vt320" || termName == "vt420" || termName == "vt520"
	large := os.Getenv("HY2_LARGE_TITLE")
	if (large == "1" || (large != "0" && native)) && width >= 2*runewidth.StringWidth(appTitle)+2 {
		fmt.Fprintf(out, "\x1b[1;1H\x1b#3%s\x1b[1m%s%s", blue, appTitle, reset)
		fmt.Fprintf(out, "\x1b[2;1H\x1b#4%s\x1b[1m%s%s", blue, appTitle, reset)
		return
	}
	fmt.Fprintf(out, "\x1b[1;1H\x1b#5%s\x1b[1m%s%s", blue, fit(appTitle, max(1, width-1), false), reset)
	fmt.Fprintf(out, "\x1b[2;1H\x1b#5%s%s%s", gray, strings.Repeat("━", min(max(1, width-1), runewidth.StringWidth(appTitle))), reset)
}

func title(name string) {
	width, _ := dims()
	var out strings.Builder
	out.WriteString(clearScreen)
	writeHeading(&out, width)
	writeCell(&out, cell{3, 1, max(1, width-1), name, "\x1b[1m", false})
	writeCell(&out, cell{4, 1, max(1, width-1), strings.Repeat("─", max(1, width-1)), gray, false})
	out.WriteString("\x1b[5;1H")
	fmt.Print(out.String())
}

func printRule(widths []int, left, join, right string) {
	fmt.Println(gray + tableRule(widths, left, join, right) + reset)
}

func tableRow(widths []int, values ...string) string {
	var out strings.Builder
	out.WriteString("│")
	for i, v := range values {
		out.WriteString(fit(v, widths[i], false))
		out.WriteString("│")
	}
	return out.String()
}

func menu(lines ...string) {
	width, _ := dims()
	fmt.Println(gray + strings.Repeat("─", max(1, width-1)) + reset)
	for _, line := range lines {
		fmt.Println(line)
	}
}

func (m *ui) notice(text, color string) {
	width, _ := dims()
	fmt.Println(color + fit(safeText(text), max(1, width-1), false) + reset)
	m.input("按回车返回 > ")
}

func (m *ui) choose(name string) (account, bool, error) { return m.chooseAccount(name, false) }

func (m *ui) chooseAccount(name string, allowCreate bool) (account, bool, error) {
	users, err := listUsers(m.db)
	if err != nil {
		return account{}, false, err
	}
	for page := 0; ; {
		title(name)
		width, height := dims()
		size := max(1, height-headingRows-8)
		page = min(page, max(0, (len(users)-1)/size))
		start := page * size
		end := min(len(users), start+size)
		if len(users) > 0 {
			cols := []int{6, max(1, width-10)}
			printRule(cols, "┌", "┬", "┐")
			fmt.Println(tableRow(cols, "序号", "用户名称"))
			printRule(cols, "├", "┼", "┤")
			for i := start; i < end; i++ {
				fmt.Println(tableRow(cols, strconv.Itoa(i+1), displayName(users[i].Name)))
			}
			printRule(cols, "└", "┴", "┘")
		} else {
			fmt.Println("暂无用户")
		}
		if len(users) > size {
			fmt.Printf("第 %d 页 · P 上一页 · N 下一页\n", page+1)
		}
		if allowCreate {
			menu(fmt.Sprintf("%d 新建用户    0 返回", len(users)+1))
		} else {
			menu("0 返回")
		}
		value, err := m.input("输入序号 > ")
		if err != nil || value == "0" {
			return account{}, false, err
		}
		switch strings.ToLower(value) {
		case "n":
			page++
			continue
		case "p":
			page = max(0, page-1)
			continue
		}
		i, err := strconv.Atoi(value)
		if err != nil {
			continue
		}
		if i >= start+1 && i <= end {
			return users[i-1], true, nil
		}
		if allowCreate && i == len(users)+1 {
			return account{}, true, nil
		}
	}
}

func (m *ui) users() error {
	for {
		u, ok, err := m.chooseAccount("用户管理", true)
		if err != nil || !ok {
			return err
		}
		if u.ID == 0 {
			err = m.newUser()
		} else {
			err = m.manageUser(u)
		}
		if err != nil {
			return err
		}
	}
}

func (m *ui) newUser() error {
	title("用户管理 / 新建用户")
	name, err := m.input("自定义名称 > " + namePrefix)
	if err != nil {
		return err
	}
	if err = validateName(name); err != nil {
		m.notice(err.Error(), red)
		return nil
	}
	fmt.Printf("名称：%s（创建后固定）\n连接密码和订阅码将自动生成。\n", displayName(name))
	ok, err := m.input("确认创建？ [y/N] > ")
	if err != nil || !strings.EqualFold(ok, "y") {
		return err
	}
	if err = createUser(m.db, name, m.config.Obfs); err != nil {
		m.notice(err.Error(), red)
	} else {
		m.notice("已创建 · 可在「节点与订阅」查看链接", green)
	}
	return nil
}

func (m *ui) manageUser(u account) error {
	title("用户管理 / " + displayName(u.Name))
	menu("1 重置连接密码    2 重置订阅码", "3 删除用户        0 返回")
	choice, err := m.input("输入序号 > ")
	if err != nil {
		return err
	}
	op := map[string]string{"1": "password", "2": "token", "3": "delete"}[choice]
	if op == "" {
		return nil
	}
	if op == "token" {
		fmt.Println("旧订阅和从中下载的节点密码都会失效，请重新导入。")
	}
	ok, err := m.input("确认执行？ [y/N] > ")
	if err != nil || !strings.EqualFold(ok, "y") {
		return err
	}
	if err = changeUser(m.db, u.ID, op, m.config.Obfs); err != nil {
		m.notice(err.Error(), red)
		return nil
	}
	if err = kickCredentials(m.config, []string{credentialID(m.config, u.ID, u.Password), strconv.FormatInt(u.ID, 10)}); err != nil {
		m.notice("旧凭据已失效，后台会继续处理旧连接。", yellow)
		return nil
	}
	m.notice("操作成功", green)
	return nil
}

func (m *ui) subscriptions() error {
	u, ok, err := m.choose("节点与订阅")
	if err != nil || !ok {
		return err
	}
	name := "节点与订阅 · " + displayName(u.Name)
	url := subURL(m.config, u)
	node := nodeURL(m.config, u)
	qr, err := qrcode.New(url, qrcode.Low)
	if err != nil {
		return err
	}
	pixels := qr.Bitmap()
	for {
		title(name)
		width, height := dims()
		fmt.Printf("\x1b[1mClash HTTPS 订阅%s\n%s\n\n\x1b[1mHysteria 2 节点%s\n%s\n", reset, url, reset, node)
		lines := headingRows + 3 + (len(url)+max(1, width)-1)/max(1, width) + (len(node)+max(1, width)-1)/max(1, width)
		if len(pixels) <= width-2 && lines+(len(pixels)+1)/2+3 <= height {
			renderQR(pixels)
			menu("0 返回")
			_, err = m.input("输入序号 > ")
			return err
		}
		menu("1 查看订阅二维码    0 返回")
		key, err := m.input("输入序号 > ")
		if err != nil || key != "1" {
			return err
		}
		title("Clash 订阅二维码")
		if len(pixels) <= width-2 && (len(pixels)+1)/2+headingRows+3 <= height {
			renderQR(pixels)
		} else {
			fmt.Println("请扩大终端后扫码，或复制订阅链接。")
		}
		menu("0 返回")
		if _, err = m.input("输入序号 > "); err != nil {
			return err
		}
	}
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
	title("流量详情 · " + displayName(u.Name))
	records, err := history(m.db, u.ID)
	if err != nil {
		return err
	}
	width, height := dims()
	cols := detailWidths(width)
	printRule(cols, "┌", "┬", "┐")
	for _, label := range []string{"实时上传", "实时下载", "累计上传", "累计下载", "累计流量"} {
		fmt.Println(tableRow(cols, label, "—"))
	}
	printRule(cols, "└", "┴", "┘")
	if height >= 16 {
		fmt.Println("\n近期用量（北京时间）")
		for _, line := range records[:min(len(records), max(0, height-17))] {
			fmt.Println(fit(line, max(1, width-1), false))
		}
		if len(records) == 0 {
			fmt.Println("暂无历史用量")
		}
	}
	menu("0 返回")
	fmt.Print("输入序号 > ")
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
				writeCell(&out, cell{headingRows + 2 + i, cols[0] + 3, cols[1], value, "", false})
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
		if time.Since(last) >= refreshInterval {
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
		title("用户连接日志 · " + displayName(u.Name))
		width, height := dims()
		cols := sessionWidths(width)
		pageSize := min(20, max(1, height-headingRows-8))
		records, more, err := readSessionPage(m.db, u.ID, page, pageSize)
		if err != nil {
			return err
		}
		fmt.Printf("北京时间 · 第 %d 页\n", page+1)
		printRule(cols, "┌", "┬", "┐")
		fmt.Println(tableRow(cols, "接入时间", "断开时间", "时长"))
		printRule(cols, "├", "┼", "┤")
		if len(records) == 0 {
			fmt.Println(tableRow(cols, "暂无连接记录", "", ""))
		}
		for _, s := range records {
			fmt.Println(sessionLine(cols, s))
		}
		printRule(cols, "└", "┴", "┘")
		menu("1 上一页    2 下一页    0 返回")
		fmt.Print("输入序号 > ")
		key, err := m.logKey(u.ID, page, pageSize, cols, records)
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

func sessionWidths(width int) []int {
	if width >= 55 {
		return []int{19, 19, min(16, width-43)}
	}
	return []int{14, 14, max(4, width-33)}
}

func sessionLine(cols []int, s session) string {
	end, color, elapsed := "仍在线", green, time.Since(time.UnixMicro(s.Start))
	if s.End != 0 {
		end, color, elapsed = formatTime(s.End), red, time.Duration(s.End-s.Start)*time.Microsecond
	}
	duration := max(0, elapsed.Truncate(time.Second)).String()
	if s.Unknown != 0 {
		end, color, duration = "断开时间未知", yellow, "—"
	}
	start := formatTime(s.Start)
	if cols[0] < 19 {
		start = start[5:]
		if s.End != 0 {
			end = end[5:]
		}
	}
	return "│" + green + fit(start, cols[0], false) + reset + "│" + color + fit(end, cols[1], false) + reset + "│" + fit(duration, cols[2], false) + "│"
}

func (m *ui) logKey(id int64, page, pageSize int, cols []int, records []session) (string, error) {
	width, height := dims()
	// Wrapping would make absolute output positions inaccurate on a narrow terminal.
	if width < 38 || height < headingRows+9 {
		return m.input("")
	}
	scroll := max(0, len(records)+headingRows+8-height)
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
		previous[i] = sessionLine(cols, s)
	}
	for {
		if time.Since(last) >= refreshInterval {
			var out strings.Builder
			fresh, _, err := readSessionPage(m.db, id, page, pageSize)
			if err == nil {
				for i := range records {
					line := ""
					if i < len(fresh) {
						line = sessionLine(cols, fresh[i])
					}
					if row := headingRows + 5 + i - scroll; row > 0 && line != previous[i] {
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
		rows := []detail{{"节点域名", m.config.Domain, ""}, {"节点端口", fmt.Sprintf("%d/UDP", m.config.Port), ""}}
		for _, entry := range [][2]string{{"Hysteria 2", service}, {"管理后台", managerService}, {"订阅 HTTPS", "caddy.service"}} {
			state, _ := command(time.Second, "systemctl", "is-active", entry[1])
			state = strings.TrimSpace(state)
			color := red
			if state == "active" {
				state, color = "运行中", green
			} else if state == "" {
				state = "未知"
			}
			rows = append(rows, detail{entry[0], state, color})
		}
		printDetails(rows)
		menu("1 设置 UDP 端口    2 证书详情    3 服务日志", "4 重启 Hysteria 2  5 检查更新    0 返回")
		key, err := m.input("> ")
		if err != nil {
			return err
		}
		switch key {
		case "0":
			return nil
		case "1":
			title("服务管理 / 设置 UDP 端口")
			fmt.Printf("当前端口：%d/UDP\n", m.config.Port)
			value, err := m.input("新 UDP 端口（0 返回） > ")
			if err != nil {
				return err
			}
			if value == "0" {
				continue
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
				m.showLog(out)
			}
		case "4":
			title("服务管理 / 重启 Hysteria 2")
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
			title("服务管理 / 检查更新")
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
	rows := []detail{
		{"绑定域名", m.config.Domain, ""},
		{"证书覆盖", strings.Join(cert.DNSNames, ", "), ""},
		{"签发机构", cert.Issuer.String(), ""},
		{"签发时间", formatTime(cert.NotBefore.UnixMicro()), ""},
		{"到期时间", formatTime(cert.NotAfter.UnixMicro()), ""},
		{"有效期剩余", fmt.Sprintf("%d 天", max(0, int((time.Until(cert.NotAfter)+24*time.Hour-1)/(24*time.Hour)))), ""},
	}
	now := time.Now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		rows = append(rows, detail{"状态", "证书当前无效", red})
	} else {
		rows = append(rows, detail{"状态", "证书有效", green})
	}
	timer, _ := command(2*time.Second, "systemctl", "is-active", "certbot.timer")
	if strings.TrimSpace(timer) == "active" {
		rows = append(rows, detail{"自动续期", "已启用", green})
	} else {
		rows = append(rows, detail{"自动续期", "定时器未运行", yellow})
	}
	if data, err := os.ReadFile(certRoot + "/deployed"); err == nil {
		if stamp, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data))); err == nil {
			rows = append(rows, detail{"最近部署", formatTime(stamp.UnixMicro()), ""})
		}
	}
	if result, _ := command(2*time.Second, "systemctl", "show", "-p", "Result", "--value", "certbot.service"); result != "" {
		rows = append(rows, detail{"续期任务", strings.TrimSpace(result), ""})
	}
	fmt.Println("时间使用北京时间")
	printDetails(rows)
	menu("0 返回")
	m.input("输入序号 > ")
}

type detail struct{ label, value, color string }

func detailWidths(width int) []int {
	key := min(14, max(8, width/3))
	return []int{key, max(1, width-4-key)}
}

func printDetails(rows []detail) {
	width, _ := dims()
	cols := detailWidths(width)
	printRule(cols, "┌", "┬", "┐")
	for _, row := range rows {
		fmt.Printf("│%s│%s%s%s│\n", fit(row.label, cols[0], false), row.color, fit(row.value, cols[1], false), reset)
	}
	printRule(cols, "└", "┴", "┘")
}

func (m *ui) showLog(out string) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for page := 0; ; {
		title("服务日志")
		width, height := dims()
		size := max(1, height-headingRows-6)
		page = min(page, max(0, (len(lines)-1)/size))
		start := page * size
		fmt.Printf("第 %d 页\n", page+1)
		cols := []int{max(1, width-3)}
		printRule(cols, "┌", "┬", "┐")
		for _, line := range lines[start:min(start+size, len(lines))] {
			fmt.Println(tableRow(cols, safeText(line)))
		}
		printRule(cols, "└", "┴", "┘")
		menu("P 上一页    N 下一页    0 返回")
		answer, err := m.input("输入序号 > ")
		if err != nil || answer == "0" {
			return
		}
		switch strings.ToLower(answer) {
		case "n":
			page++
		case "p":
			page = max(0, page-1)
		}
	}
}

func safeText(text string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || (r >= 127 && r < 160) {
			return -1
		}
		return r
	}, text)
}

var uninstallRequested = errors.New("uninstall requested")

func (m *ui) uninstall() (bool, error) {
	title("卸载")
	printDetails([]detail{
		{"移除", "账号、连接日志、证书和本程序配置", red},
		{"还原", "按安装记录还原服务配置与系统依赖", ""},
		{"旧版安装", "系统依赖可能需要手动清理", ""},
	})
	menu("输入 UNINSTALL 确认    0 返回")
	answer, err := m.input("输入指令 > ")
	if err != nil || answer != "UNINSTALL" {
		return false, err
	}
	return true, uninstallRequested
}
