// Package ui renders terminal output and installation progress.
package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"

	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"golang.org/x/term"
	"golang.org/x/text/width"
)

const (
	Bold             = "1;37"
	Green            = "32"
	Yellow           = "33"
	Red              = "31"
	Dim              = "2"
	Cyan             = "36"
	Indent           = "  "
	Gap              = "   "
	MaxWidth         = 84
	StatusColumn     = 60
	NoteColumn       = 62
	HighGoLicenseURL = "https://www.highgo.com/download"
)

var marks = map[string]struct{ symbol, color string }{
	"running": {"●", Green}, "success": {"✓", Green}, "stopped": {"■", Red},
	"error": {"✕", Red}, "warn": {"▲", Yellow}, "skip": {"○", Dim}, "progress": {"→", Cyan},
}

var states = map[string]string{
	"运行中": "running", "已停止": "stopped", "待授权": "warn", "安装未完成": "warn",
	"重建未完成": "warn", "未安装": "skip", "待发布": "skip", "不支持": "skip",
}

func runeWidth(r rune) int {
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	default:
		return 1
	}
}

func DisplayWidth(value string) int {
	n := 0
	for _, r := range value {
		n += runeWidth(r)
	}
	return n
}

func Visible(value any) string {
	var result strings.Builder
	for _, r := range fmt.Sprint(value) {
		if unicode.IsControl(r) {
			fmt.Fprintf(&result, "\\x%02x", r)
		} else {
			result.WriteRune(r)
		}
	}
	return result.String()
}

func spaces(n int) string             { return strings.Repeat(" ", max(0, n)) }
func padLeft(s string, w int) string  { return spaces(w-DisplayWidth(s)) + s }
func padRight(s string, w int) string { return s + spaces(w-DisplayWidth(s)) }

func splitWidth(s string, w int) (string, string) {
	for i, r := range s {
		w -= runeWidth(r)
		if w < 0 {
			return s[:i], s[i:]
		}
	}
	return s, ""
}

func Clip(s string, w int) string {
	if DisplayWidth(s) <= w {
		return s
	}
	head, _ := splitWidth(s, w-1)
	return head + "…"
}

// Wrap preserves every character, including spaces and path separators.
func Wrap(s string, w int) []string {
	w = max(2, w)
	var parts []string
	for {
		head, tail := splitWidth(s, w)
		if tail == "" {
			return append(parts, head)
		}
		if !strings.HasPrefix(tail, " ") {
			boundary := strings.LastIndexByte(head, ' ')
			if boundary <= 0 || DisplayWidth(head[:boundary]) < w/2 {
				boundary = strings.LastIndexByte(head, '/') + 1
			}
			if boundary > 0 && DisplayWidth(head[:boundary]) >= w/2 {
				head, tail = head[:boundary], head[boundary:]+tail
			}
		}
		if trimmed := strings.TrimRight(head, " "); trimmed != "" {
			head, tail = trimmed, head[len(trimmed):]+tail
		}
		parts = append(parts, head)
		s = tail
	}
}

func FormatSize(size *int64) string {
	if size == nil {
		return "-"
	}
	mib := float64(*size) / (1024 * 1024)
	if mib < 1024 {
		return fmt.Sprintf("%.1f MiB", mib)
	}
	return fmt.Sprintf("%.2f GiB", mib/1024)
}

type Field struct {
	Label   string
	Value   any
	Note    string
	Command bool
	Kind    string
}

type Terminal struct {
	Stream  io.Writer
	TTY     bool
	Color   bool
	Columns int
	Width   int
	mu      sync.Mutex
}

func NewTerminal(stream io.Writer) *Terminal {
	if stream == nil {
		stream = os.Stdout
	}
	t := &Terminal{Stream: stream, Columns: MaxWidth}
	if f, ok := stream.(interface{ Fd() uintptr }); ok {
		fd := int(f.Fd())
		t.TTY = term.IsTerminal(fd)
		if t.TTY {
			if columns, _, err := term.GetSize(fd); err == nil && columns > 0 {
				t.Columns = columns
			}
		}
	}
	_, noColor := os.LookupEnv("NO_COLOR")
	t.Color = t.TTY && !noColor
	t.Width = min(t.Columns, MaxWidth)
	return t
}

func (t *Terminal) write(value string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _ = io.WriteString(t.Stream, value)
	if stream, ok := t.Stream.(interface{ Flush() error }); ok {
		_ = stream.Flush()
	}
}

func (t *Terminal) Write(value string) { t.write(value + "\n") }

func (t *Terminal) Warn(title, subject string) { t.Write(t.Event("warn", title, subject)) }

func (t *Terminal) Style(value, color string) string {
	if !t.Color || color == "" || value == "" {
		return value
	}
	return "\x1b[" + color + "m" + value + "\x1b[0m"
}

func (t *Terminal) State(label string) string {
	mark := marks[states[label]]
	return t.Style(mark.symbol+" "+label, mark.color)
}

func (t *Terminal) Command(value string) string {
	return t.Style("$ ", Dim) + t.Style(Visible(value), Cyan)
}

func (t *Terminal) Heading(title string, subtitle ...string) string {
	result := Indent + t.Style(Visible(title), Bold)
	if len(subtitle) > 0 && subtitle[0] != "" {
		result += Gap + t.Style(Visible(subtitle[0]), Dim)
	}
	return result
}

func (t *Terminal) Rule(w int) string { return Indent + t.Style(strings.Repeat("─", max(0, w)), Dim) }

func (t *Terminal) Mark(kind string) string {
	mark := marks[kind]
	return t.Style(mark.symbol, mark.color)
}

func (t *Terminal) Event(kind, title, subject string) string {
	if subject != "" {
		subject = t.Style(Visible(subject), Bold) + "  "
	}
	return Indent + t.Mark(kind) + " " + subject + Visible(title)
}

func (t *Terminal) EngineLine(kind, db, name, title string, port *int) string {
	db, name, title = Visible(db), Visible(name), Visible(title)
	lead := Indent + marks[kind].symbol + " " + db + "  " + name
	prefix := Indent + t.Mark(kind) + " " + t.Style(db, Bold) + "  " + name
	portText := ""
	if port != nil {
		portText = fmt.Sprintf(":%d%s", *port, Gap)
	}
	n := DisplayWidth(lead + portText)
	column := max(n+2, min(StatusColumn, t.Width-min(24, DisplayWidth(title))))
	parts := Wrap(title, t.Width-column)
	color := marks[kind].color
	lines := []string{prefix + spaces(column-n) + portText + t.Style(parts[0], color)}
	for _, part := range parts[1:] {
		lines = append(lines, spaces(column)+t.Style(part, color))
	}
	return strings.Join(lines, "\n")
}

func (t *Terminal) FieldLines(fields []Field) []string {
	labels := make([]string, 0, len(fields))
	labelWidth := 4
	for _, field := range fields {
		label := Visible(field.Label)
		if field.Kind != "" {
			label = marks[field.Kind].symbol + " " + label
		}
		labels = append(labels, label)
		labelWidth = max(labelWidth, DisplayWidth(label))
	}
	labelWidth = min(max(4, t.Width/2), labelWidth)
	column := len(Indent) + 3 + labelWidth + len(Gap)
	type row struct {
		label, value, kind, note string
		command, first           bool
		noteColumn               int
	}
	var rows []row
	for i, field := range fields {
		indent := 0
		if field.Command {
			indent = 2
		}
		var values []string
		for _, line := range strings.Split(fmt.Sprint(field.Value), "\n") {
			values = append(values, Wrap(Visible(line), t.Width-column-indent)...)
		}
		note := ""
		if field.Note != "" {
			note = "(" + Visible(field.Note) + ")"
		}
		noteColumn := max(NoteColumn, column+indent+DisplayWidth(values[len(values)-1])+2)
		inline := len(values) == 1 && noteColumn+DisplayWidth(note) <= t.Width
		for j, value := range values {
			r := row{value: value, command: field.Command, first: j == 0}
			if r.first {
				r.label, r.kind = Clip(labels[i], labelWidth), field.Kind
				if inline {
					r.note, r.noteColumn = note, noteColumn
				}
			}
			rows = append(rows, r)
		}
		if note != "" && !inline {
			for _, part := range Wrap(note, t.Width-column) {
				rows = append(rows, row{value: part})
			}
		}
	}
	lines := make([]string, 0, len(rows))
	for i, r := range rows {
		guide := "│"
		if i == len(rows)-1 {
			guide = "╵"
		}
		label := padRight(r.label, labelWidth)
		styled := t.Style(label, Dim)
		if symbol := marks[r.kind].symbol; symbol != "" && strings.HasPrefix(label, symbol) {
			styled = t.Mark(r.kind) + t.Style(label[len(symbol):], Dim)
		}
		line := Indent + t.Style(guide, Dim) + "  " + styled + Gap
		end := column + DisplayWidth(r.value)
		switch {
		case r.command && r.first:
			line += t.Command(r.value)
			end += 2
		case r.command:
			line += "  " + t.Style(r.value, Cyan)
			end += 2
		case r.label == "":
			line += t.Style(r.value, Dim)
		default:
			line += r.value
		}
		if r.note != "" {
			line += spaces(r.noteColumn-end) + t.Style(r.note, Dim)
		}
		lines = append(lines, strings.TrimRightFunc(line, unicode.IsSpace))
	}
	return lines
}

func (t *Terminal) Section(title string, fields []Field) string {
	return strings.Join(append([]string{t.Heading(title)}, t.FieldLines(fields)...), "\n")
}

func (t *Terminal) Notice(kind, title string, fields []Field, subject string, port *int) string {
	var lines []string
	if name, ok := tuner.Names[subject]; ok {
		lines = append(lines, t.EngineLine(kind, subject, name, title, port))
	} else {
		prefix := Indent + marks[kind].symbol + " "
		if subject != "" {
			prefix += Visible(subject) + "  "
		}
		offset := DisplayWidth(prefix)
		parts := Wrap(Visible(title), t.Width-offset)
		lines = append(lines, t.Event(kind, parts[0], subject))
		for _, part := range parts[1:] {
			lines = append(lines, spaces(offset)+part)
		}
	}
	return strings.Join(append(lines, t.FieldLines(fields)...), "\n")
}

func (t *Terminal) Problem(failure error, engine string) string {
	var notice interface {
		NoticeDetails() (kind, title string, fields []Field, engine string, port *int)
	}
	if errors.As(failure, &notice) {
		kind, title, fields, subject, port := notice.NoticeDetails()
		if subject == "" {
			subject = engine
		}
		return t.Notice(kind, title, fields, subject, port)
	}
	message := strings.TrimSpace(failure.Error())
	if message == "" {
		message = fmt.Sprintf("%T", failure)
	}
	message = strings.ReplaceAll(message, "\r\n", "\n")
	message = strings.ReplaceAll(message, "\r", "\n")
	if engine != "" {
		return t.Notice("error", "安装失败", []Field{{Label: "详情", Value: message}}, engine, nil)
	}
	first, details, found := strings.Cut(message, "\n")
	var fields []Field
	if found {
		fields = []Field{{Label: "详情", Value: details}}
	}
	return t.Notice("error", first, fields, "", nil)
}

func (t *Terminal) Card(db, name string, port int, state string, fields []Field) string {
	return strings.Join(append([]string{t.EngineLine(states[state], db, name, state, &port)}, t.FieldLines(fields)...), "\n")
}

func (t *Terminal) Uninstalled(db, name string, port int, command, note string) string {
	details := fmt.Sprintf("%s · :%d", Visible(name), port)
	if note != "" {
		details += " · " + Visible(note)
	}
	db = Visible(db)
	lead := Indent + t.State("未安装") + "  " + t.Style(db, Bold) + " (" + details + ")"
	if DisplayWidth(Indent+"○ 未安装  "+db+" ("+details+")"+Gap+"$ "+Visible(command)) <= t.Width {
		return lead + Gap + t.Command(command)
	}
	return strings.Join(append([]string{lead}, t.FieldLines([]Field{{Label: "安装", Value: command, Command: true}})...), "\n")
}
