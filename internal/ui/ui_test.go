package ui

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func TestWidthAndVisibility(t *testing.T) {
	for s, want := range map[string]int{"达梦 DM8": 8, "ＡＢé": 5, "e\u0301": 1, "x\u200d": 1, "😀": 2} {
		if n := DisplayWidth(s); n != want {
			t.Errorf("%q width %d, want %d", s, n, want)
		}
	}
	if Visible("a\x1b\t\n\u0085") != `a\x1b\x09\x0a\x85` {
		t.Fatal(Visible("a\x1b\t\n\u0085"))
	}
	if Clip("中文字符", 5) != "中文…" || Clip("中文", 1) != "…" {
		t.Fatal("unexpected clipping")
	}
	for _, s := range []string{"/目录/很长的路径/keep-this", " aa  b c d ", " 中文 中文 abcd", ""} {
		parts := Wrap(s, 7)
		if strings.Join(parts, "") != s {
			t.Fatalf("lost characters %q", parts)
		}
		for _, part := range parts {
			if DisplayWidth(part) > 7 {
				t.Fatalf("wrapped line too wide %q", part)
			}
		}
	}
	large := int64(1536 * 1024 * 1024)
	if FormatSize(nil) != "-" || FormatSize(&large) != "1.50 GiB" {
		t.Fatal("size formatting")
	}
}

func TestTerminalLayout(t *testing.T) {
	terminal := NewTerminal(&bytes.Buffer{})
	port := 54321
	fields := []Field{
		{Label: "详情", Value: strings.Repeat("/目录", 22), Kind: "warn"},
		{Label: "命令", Value: "cndbgo install kingbase -v8 -m mysql", Command: true, Note: "专用用户"},
	}
	plain := terminal.Notice("warn", "待授权", fields, "kingbase", &port)
	terminal.Color = true
	colored := terminal.Notice("warn", "待授权", fields, "kingbase", &port)
	if logANSI.ReplaceAllString(colored, "") != plain {
		t.Fatalf("alignment changed\n%q\n%q", colored, plain)
	}
	for _, line := range strings.Split(plain, "\n") {
		if DisplayWidth(line) > MaxWidth {
			t.Fatalf("notice exceeds width %q", line)
		}
	}
	row := CatalogRow{Engine: "kingbase", Name: "电科金仓 KingbaseES", SupportedMajors: []string{"v9", "v8"},
		SupportedModes: []string{"oracle", "mysql"}, Port: port, LocalStatus: "未安装", Availability: "待上传介质"}
	table := terminal.Catalog([]CatalogRow{row}, "当前平台", true, "", false)
	for _, want := range []string{"VERSION", "待发布", "oracle(默认)", "快速使用", "预览平台"} {
		if !strings.Contains(table, want) {
			t.Errorf("catalog missing %q", want)
		}
	}
	t.Setenv("NO_COLOR", "")
	if other := NewTerminal(&bytes.Buffer{}); other.Color || other.TTY || other.Width != MaxWidth {
		t.Fatalf("non-TTY %#v", other)
	}
}

func TestWelcomeLayout(t *testing.T) {
	terminal := NewTerminal(&bytes.Buffer{})
	info := WelcomeInfo{Version: "0.2.0", Platform: "centos:8 · amd64", Entry: "/usr/local/bin/cndbgo",
		Mirror: "https://cndbgo.cn", Command: "cndbgo", Cached: true, Majors: map[string][]string{
			"dm8": {"dm8"}, "kingbase": {"v9", "v8"}, "vastbase": {"v3.0", "v2.2"}, "highgo": {"v9.0", "v4.5"},
		}}
	plain := terminal.Welcome(info)
	const note = "（V9 需放 License，-v4.5 内置试用）"
	rule := Indent + strings.Repeat("─", welcomeMaxWidth-len(Indent))
	blocks := strings.Split(plain, "\n"+rule+"\n")
	if len(blocks) != 3 || strings.Count(blocks[1], "\n") != 3 {
		t.Fatalf("expected four database rows at %d columns:\n%s", welcomeMaxWidth, plain)
	}
	for _, want := range []string{
		"  ✓ cndbgo v0.2.0 CLI 已就绪   centos:8 · amd64 · /usr/local/bin/cndbgo",
		"https://cndbgo.cn（介质清单已缓存至本地，离线可查）", "支持数据库（单库默认独占调优 · 多库自动按共存档分配内存）",
		"达梦 DM8", ":5236", "电科金仓 KingbaseES", ":54321", "V9(默认) / V8", "海量 Vastbase G100", ":54322", "V3.0(默认)/2.2",
		"瀚高 HighGo DB", ":5866", "V9.0 / V4.5", "pg" + note, "oracle/mysql/pg/sqlserver/native",
		"常用安装", "日常管理", "$ cndbgo list", "$ cndbgo install dm8", "$ cndbgo install kingbase -v8 -m mysql -d /data/kb",
		"$ cndbgo install dm8 kingbase vastbase", "$ cndbgo status", "$ cndbgo start | stop | restart | reset <数据库|all>",
		"$ cndbgo license <数据库> ./license.dat", "$ cndbgo uninstall <数据库|all> [--purge]",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("welcome missing %q:\n%s", want, plain)
		}
	}
	portColumn := -1
	for _, line := range strings.Split(plain, "\n") {
		for _, port := range []string{":5236", ":54321", ":54322", ":5866"} {
			if left, _, ok := strings.Cut(line, port); ok {
				column := DisplayWidth(left)
				if portColumn >= 0 && column != portColumn {
					t.Errorf("port %s in column %d, want %d", port, column, portColumn)
				}
				portColumn = column
			}
		}
	}
	terminal.Color = true
	colored := terminal.Welcome(info)
	if logANSI.ReplaceAllString(colored, "") != plain || !strings.Contains(colored, terminal.Style("✓", Green)) ||
		!strings.Contains(colored, terminal.Style("kingbase", Bold)) ||
		!strings.Contains(colored, "pg"+terminal.Style(note, Dim)) ||
		!strings.Contains(colored, terminal.Style("$ cndbgo list", Cyan)) {
		t.Fatalf("welcome colors or alignment changed: %q", colored)
	}
	for _, width := range []int{50, MaxWidth, welcomeMaxWidth - 1} {
		narrow := NewTerminal(&bytes.Buffer{})
		narrow.TTY, narrow.Columns = true, width
		lines := strings.Split(narrow.Welcome(info), "\n")
		found, wrapped := false, false
		for i, line := range lines {
			found = found || strings.HasPrefix(strings.TrimSpace(line), "highgo ")
			if !found || !strings.HasSuffix(line, "pg") {
				continue
			}
			indent := spaces(DisplayWidth(strings.TrimSuffix(line, "pg")))
			var rest strings.Builder
			for _, line := range lines[i+1:] {
				part, ok := strings.CutPrefix(line, indent)
				if !ok {
					break
				}
				rest.WriteString(part)
			}
			if rest.String() != note {
				t.Errorf("at %d columns, HighGo note wrapped outside the mode column: %q", width, rest.String())
			}
			wrapped = true
			break
		}
		if !wrapped {
			t.Errorf("at %d columns, expected HighGo note on a continuation line", width)
		}
	}
	info.Entry = "/" + strings.Repeat("安装目录/", 15) + "cndbgo"
	info.Command = info.Entry + " --root '带 空格的目录'"
	for _, tc := range []struct {
		columns, width, want int
		tty                  bool
	}{
		{MaxWidth, MaxWidth, welcomeMaxWidth, false}, {50, MaxWidth, 50, false}, {MaxWidth, 50, 50, false}, {MaxWidth, 90, 90, false},
		{MaxWidth, MaxWidth, MaxWidth, true}, {120, MaxWidth, welcomeMaxWidth, true}, {120, 120, welcomeMaxWidth, false},
		{8, MaxWidth, 8, true}, {MaxWidth, 2, 2, false},
	} {
		narrow := NewTerminal(&bytes.Buffer{})
		narrow.Columns, narrow.Width, narrow.TTY = tc.columns, tc.width, tc.tty
		text := narrow.Welcome(info)
		widest := 0
		for _, line := range strings.Split(text, "\n") {
			widest = max(widest, DisplayWidth(line))
			if !utf8.ValidString(line) || DisplayWidth(line) > tc.want {
				t.Errorf("terminal width %d, line width %d: %q", tc.want, DisplayWidth(line), line)
			}
		}
		if widest != tc.want {
			t.Errorf("TTY=%t columns=%d width=%d: rendered width %d, want %d", tc.tty, tc.columns, tc.width, widest, tc.want)
		}
	}
}

func TestDownloadProgressTTYAndPlain(t *testing.T) {
	for _, tty := range []bool{false, true} {
		var out bytes.Buffer
		terminal := NewTerminal(&out)
		terminal.TTY, terminal.Columns = tty, 80
		progress := NewDownloadProgress(terminal, "介质.bin")
		progress.Update(12, 12, 100, 2)
		progress.Update(100, 100, 100, 2)
		progress.Finish()
		log := out.String()
		if !strings.Contains(log, "12.0%") || !strings.Contains(log, "100.0%") ||
			strings.Contains(log, "\r") != tty || strings.Contains(log, "░") != tty ||
			strings.Count(log, "\n") != map[bool]int{true: 1, false: 2}[tty] {
			t.Fatalf("TTY %v output %q", tty, log)
		}
	}
}

func TestInstallLogRedactionAndTail(t *testing.T) {
	encoded, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("正在初始化\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := InstallLogLine(encoded, nil, false); got != "正在初始化" {
		t.Fatalf("GB18030 %q", got)
	}
	for _, line := range []string{"PASSWORD=secret", "已设置密码 123123", "CREATE USER u IDENTIFIED BY 'x'", "encryption-key=z", "db_pass=z"} {
		if got := InstallLogLine([]byte(line), nil, false); got != "" {
			t.Fatalf("summary leaked %q", got)
		}
		if got := InstallLogLine([]byte(line), nil, true); got != "***" {
			t.Fatalf("verbose leaked %q", got)
		}
	}
	got := InstallLogLine([]byte("\x1b[31muser abcdefg\x1b[0m\x1b]0;hidden\x07"), []string{"abcd", "cdefg"}, true)
	if got != "user ***" {
		t.Fatalf("redaction %q", got)
	}
	file := filepath.Join(t.TempDir(), "stage.log")
	if err := os.WriteFile(file, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tail := newInstallLogTail(file)
	var lines []string
	emit := func(data []byte) { lines = append(lines, string(data)) }
	appendLog(t, file, []byte("pass"))
	tail.lines(false, emit)
	if len(lines) != 0 {
		t.Fatal(lines)
	}
	appendLog(t, file, []byte("word=secret\n"+strings.Repeat("a", LogLineLimit+6)+"tail\nnormal\nlast"))
	tail.lines(false, emit)
	tail.lines(true, emit)
	if strings.Join(lines, "|") != "password=secret\n|normal\n|last" {
		t.Fatalf("tail %q", lines)
	}
	rotated := file + ".old"
	if err := os.Rename(file, rotated); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rotated, file); err != nil {
		t.Fatal(err)
	}
	tail.lines(false, func([]byte) { t.Fatal("followed symlink") })
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tail.lines(false, emit)
	if lines[len(lines)-1] != "rotated\n" {
		t.Fatal(lines)
	}
	if err := os.WriteFile(file, []byte("password="), 0o600); err != nil {
		t.Fatal(err)
	}
	tail = newInstallLogTail(file)
	appendLog(t, file, []byte("secret continued from an earlier stage\nnext line\n"))
	lines = nil
	tail.lines(false, emit)
	if len(lines) != 1 || lines[0] != "next line\n" {
		t.Fatalf("tail started inside a sensitive line %q", lines)
	}
}

func appendLog(t *testing.T, path string, value []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(value); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

type observedOutput struct {
	mu sync.Mutex
	bytes.Buffer
	signal chan struct{}
}

func (o *observedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, err := o.Buffer.Write(p)
	select {
	case o.signal <- struct{}{}:
	default:
	}
	return n, err
}

func (o *observedOutput) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.Buffer.String()
}

func TestInstallProgressLive(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tty, verbose bool
		want         string
		index        int
	}{
		{"tty", true, false, "正在初始化", 3},
		{"plain", false, false, "仍在执行：系统基线", 0},
		{"verbose", true, true, "id ***", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &observedOutput{signal: make(chan struct{}, 1)}
			terminal := NewTerminal(out)
			terminal.TTY = tc.tty
			progress := NewInstallProgress(terminal, tc.verbose)
			if progress.Heartbeat != 15*time.Second {
				t.Fatal(progress.Heartbeat)
			}
			progress.Heartbeat, progress.Interval = 10*time.Millisecond, 3*time.Millisecond
			file := filepath.Join(t.TempDir(), "install.log")
			stop := errors.New("failed")
			err := progress.Stage(file, tc.index, "", []string{"Aa12345678XYZ"}, func() error {
				appendLog(t, file, []byte("正在初始化\npassword=forbidden\nid Aa12345678XYZ\n"))
				deadline := time.After(time.Second)
				for !strings.Contains(out.text(), tc.want) {
					select {
					case <-out.signal:
					case <-deadline:
						return errors.New("output timeout")
					}
				}
				return stop
			})
			if err != stop {
				t.Fatalf("stage returned %v, output %q", err, out.text())
			}
			log := out.text()
			if strings.Contains(log, "forbidden") || strings.Contains(log, "Aa12345678XYZ") ||
				!strings.Contains(log, "失败") || !strings.Contains(log, "安装日志") || !strings.Contains(log, "install.log") {
				t.Fatalf("bad output %q", log)
			}
			if tc.tty && !tc.verbose && (!strings.Contains(log, "⠋") || !strings.Contains(log, "\r  ╵  ✕")) {
				t.Fatalf("missing spinner or final branch %q", log)
			}
		})
	}
}

func (o *observedOutput) WriteString(value string) (int, error) { return o.Write([]byte(value)) }
