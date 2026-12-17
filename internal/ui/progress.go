package ui

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"golang.org/x/sys/unix"
	"golang.org/x/text/encoding/simplifiedchinese"
)

type DownloadProgress struct {
	Terminal *Terminal
	Filename string
	mu       sync.Mutex
	width    int
}

func NewDownloadProgress(terminal *Terminal, filename string) *DownloadProgress {
	return &DownloadProgress{Terminal: terminal, Filename: Visible(filename)}
}

func (p *DownloadProgress) Update(percent, offset, size, rate float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Terminal == nil {
		return
	}
	t := p.Terminal
	fraction := fmt.Sprintf("%.1f%%", percent)
	counts := fmt.Sprintf("%.1f / %.1f MiB  %.1f MiB/s", offset, size, rate)
	if !t.TTY {
		t.Write(t.Event("progress", p.Filename+"  "+fraction+"  "+counts, ""))
		return
	}
	prefix := Indent + "│  进度  "
	metrics := fraction + "  " + counts
	available := t.Columns - 1 - DisplayWidth(prefix+metrics)
	if available < 0 {
		metrics = fraction
	}
	count := min(16, max(0, available-2))
	filled := min(count, max(0, int(float64(count)*percent/100)))
	complete, remaining := strings.Repeat("━", filled), strings.Repeat("░", count-filled)
	line := t.Style(prefix, Dim)
	w := DisplayWidth(prefix + metrics)
	if count > 0 {
		line += t.Style(complete, Cyan) + t.Style(remaining, Dim) + "  "
		w += count + 2
	}
	t.write("\r" + line + metrics + spaces(p.width-w))
	p.width = w
	if percent == 100 {
		p.finish()
	}
}

func (p *DownloadProgress) finish() {
	if p.width > 0 {
		p.Terminal.Write("")
		p.width = 0
	}
}

func (p *DownloadProgress) Finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finish()
}

var InstallSteps = [...]string{"准备账号与目录", "检查系统依赖", "解包安装介质", "安装数据库程序", "初始化建库与调优", "注册服务并启动"}

const (
	InstallInterval  = 120 * time.Millisecond
	InstallHeartbeat = 15 * time.Second
	LogLineLimit     = 64 * 1024
)

var (
	spinner   = []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
	logANSI   = regexp.MustCompile(`(?:\x1b\]|\x{009d})[^\x07\x1b\x{009c}]*(?:\x07|\x1b\\|\x{009c}|$)|(?:\x1b\[|\x{009b})[0-?]*[ -/]*[@-~]|\x1b[ -/]*[@-Z\\-_]`)
	logSecret = regexp.MustCompile(`(?i)password|passwd|pwd|encryption[ _-]*key|db[ _-]*pass|identified\s+by|口令|密码`)
)

func InstallLogLine(data []byte, secrets []string, verbose bool) string {
	if !utf8.Valid(data) {
		data, _ = simplifiedchinese.GB18030.NewDecoder().Bytes(data)
	}
	text := logANSI.ReplaceAllString(string(data), "")
	text = strings.ReplaceAll(text, "\t", " ")
	text = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, text))
	if logSecret.MatchString(text) {
		if verbose {
			return "***"
		}
		return ""
	}
	// Mask overlapping secret matches against the original text.
	var masked []bool
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		for from := 0; from < len(text); {
			index := strings.Index(text[from:], secret)
			if index < 0 {
				break
			}
			if !verbose {
				return ""
			}
			if masked == nil {
				masked = make([]bool, len(text))
			}
			start := from + index
			for i := start; i < start+len(secret); i++ {
				masked[i] = true
			}
			from = start + 1
		}
	}
	if masked == nil {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		if !masked[i] {
			out.WriteByte(text[i])
		} else if i == 0 || !masked[i-1] {
			out.WriteString("***")
		}
	}
	return out.String()
}

type installLogTail struct {
	path    string
	offset  int64
	info    os.FileInfo
	discard bool
}

func newInstallLogTail(path string) *installLogTail {
	t := &installLogTail{path: path}
	f, info := openInstallLog(path)
	if f == nil {
		return t
	}
	defer f.Close()
	t.info, t.offset = info, info.Size()
	if t.offset > 0 {
		var last [1]byte
		_, err := f.ReadAt(last[:], t.offset-1)
		// The existing file can end inside a line that contains a secret.
		t.discard = err != nil || last[0] != '\n'
	}
	return t
}

func openInstallLog(path string) (*os.File, os.FileInfo) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil
	}
	return f, info
}

func (t *installLogTail) lines(final bool, emit func([]byte)) {
	f, info := openInstallLog(t.path)
	if f == nil {
		return
	}
	defer f.Close()
	if t.info == nil || !os.SameFile(t.info, info) || info.Size() < t.offset {
		t.info, t.offset, t.discard = info, 0, false
	}
	if info.Size() == t.offset {
		return
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, t.offset, info.Size()-t.offset), LogLineLimit+1)
	for t.offset < info.Size() {
		line, _ := r.ReadSlice('\n')
		if len(line) == 0 {
			return
		}
		complete := bytes.HasSuffix(line, []byte{'\n'})
		switch {
		case len(line) > LogLineLimit:
			t.discard = !complete
		case !complete && !final:
			return
		case t.discard:
			t.discard = !complete
		default:
			emit(line)
		}
		t.offset += int64(len(line))
	}
}

type InstallProgress struct {
	Terminal  *Terminal
	Verbose   bool
	Interval  time.Duration
	Heartbeat time.Duration
}

func NewInstallProgress(terminal *Terminal, verbose bool) *InstallProgress {
	return &InstallProgress{Terminal: terminal, Verbose: verbose, Interval: InstallInterval, Heartbeat: InstallHeartbeat}
}

func (p *InstallProgress) Engine(db string, port int, started time.Time, ready *bool) {
	if p.Terminal == nil {
		return
	}
	kind, title := "progress", "安装中"
	if ready != nil {
		kind, title = "warn", "待授权"
		if *ready {
			kind, title = "success", "已就绪"
		}
		title += fmt.Sprintf(" (%.1fs)", time.Since(started).Seconds())
	}
	p.Terminal.Write(p.Terminal.EngineLine(kind, db, tuner.Names[db], title, &port))
}

// Stage runs the operation with live progress. Index zero denotes the system baseline.
func (p *InstallProgress) Stage(path string, index int, note string, secrets []string, operation func() error) error {
	t := p.Terminal
	if t == nil {
		return operation()
	}
	if index < 0 || index > len(InstallSteps) {
		return fmt.Errorf("安装步骤无效 %d", index)
	}
	interval, heartbeat := p.Interval, p.Heartbeat
	if interval <= 0 {
		interval = InstallInterval
	}
	if heartbeat <= 0 {
		heartbeat = InstallHeartbeat
	}
	animated := t.TTY && !p.Verbose
	label, branch := "系统基线", Indent
	if index > 0 {
		label = fmt.Sprintf("[%d/%d] %s", index, len(InstallSteps), InstallSteps[index-1])
		branch = "  │  "
		if index == len(InstallSteps) {
			branch = "  ╵  "
		}
	}
	started := time.Now()
	var tail *installLogTail
	if animated || p.Verbose {
		tail = newInstallLogTail(path)
	}
	secrets = slices.Clone(secrets)
	summary, previousWidth := "", 0
	nextHeartbeat := heartbeat
	refresh := func(frame int, final bool) {
		if tail != nil {
			tail.lines(final, func(data []byte) {
				line := InstallLogLine(data, secrets, p.Verbose)
				if line == "" {
					return
				}
				if p.Verbose {
					t.Write(Indent + "    " + line)
				} else {
					summary = line
				}
			})
		}
		elapsed := time.Since(started)
		if animated && !final {
			duration := fmt.Sprintf("   %.1fs", elapsed.Seconds())
			title := Clip(branch+string(spinner[frame%len(spinner)])+" "+label, max(1, t.Columns-DisplayWidth(duration)-1))
			budget := t.Columns - DisplayWidth(title+duration) - 4
			detail := ""
			if summary != "" && budget > 1 {
				detail = Gap + Clip(summary, budget)
			}
			w := DisplayWidth(title + detail + duration)
			t.write("\r" + title + t.Style(detail, Dim) + duration + spaces(previousWidth-w))
			previousWidth = w
		} else if !animated && elapsed >= nextHeartbeat {
			t.Write(fmt.Sprintf("%s仍在执行：%s（已耗时 %.1fs）", branch, label, elapsed.Seconds()))
			nextHeartbeat = (elapsed/heartbeat + 1) * heartbeat
		}
	}
	if animated {
		refresh(0, false)
	} else {
		t.Write(branch + t.Mark("progress") + " " + label)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for frame := 1; ; frame++ {
			delay := interval
			if !animated {
				delay = max(0, nextHeartbeat-time.Since(started))
				if tail != nil {
					delay = min(interval, delay)
				}
			}
			timer := time.NewTimer(delay)
			select {
			case <-stop:
				timer.Stop()
				return
			case <-timer.C:
				refresh(frame, false)
			}
		}
	}()
	finished := false
	defer func() {
		close(stop)
		<-done
		refresh(0, true)
		elapsed := time.Since(started).Seconds()
		kind, title := "success", label
		if note != "" {
			title += Gap + Visible(note)
		}
		title += fmt.Sprintf("   %.1fs", elapsed)
		if !finished {
			if index > 0 {
				branch = "  ╵  "
			}
			kind, title = "error", fmt.Sprintf("%s   失败 (%.1fs)", label, elapsed)
		}
		if animated {
			mark := marks[kind]
			line := Clip(branch+mark.symbol+" "+title, max(1, t.Columns-1))
			t.Write("\r" + t.Style(line, mark.color) + spaces(previousWidth-DisplayWidth(line)))
		} else {
			t.Write(branch + t.Mark(kind) + " " + title)
		}
		if !finished {
			t.Write(t.Section("安装日志", []Field{{Label: "日志", Value: path}}))
		}
	}()
	err := operation()
	finished = err == nil
	return err
}
