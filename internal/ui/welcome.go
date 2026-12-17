package ui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

const welcomeMaxWidth = 94

type WelcomeInfo struct {
	Version, Platform, Entry, Mirror, Command string
	Cached                                    bool
	Majors                                    map[string][]string
}

func (t *Terminal) Welcome(info WelcomeInfo) string {
	width := welcomeMaxWidth
	if t.Columns > 0 && (t.TTY || t.Columns != MaxWidth) {
		width = min(t.Columns, width)
	}
	if t.Width > 0 && t.Width != MaxWidth {
		width = min(t.Width, width)
	}
	width = max(2, width)
	indent := spaces(min(len(Indent), max(0, width-5)))
	title := Visible("cndbgo v" + info.Version + " CLI 已就绪")
	subtitle := Visible(info.Platform + " · " + info.Entry)
	column := len(indent) + 2
	var lines []string
	if column+DisplayWidth(title+Gap+subtitle) <= width {
		lines = append(lines, indent+t.Mark("success")+" "+t.Style(title, Bold)+Gap+t.Style(subtitle, Dim))
	} else {
		parts := t.welcomeWrap(title, Bold, width, column)
		if column+2 <= width {
			parts[0] = indent + t.Mark("success") + " " + parts[0][column:]
		} else {
			lines = append(lines, t.Mark("success"))
		}
		lines = append(lines, parts...)
		lines = append(lines, t.welcomeWrap(subtitle, Dim, width, column)...)
	}
	mirror := info.Mirror
	if info.Cached {
		mirror += "（介质清单已缓存至本地，离线可查）"
	}
	lines = append(lines, t.welcomeGuide([]Field{{Label: "分发源", Value: mirror}}, width, len(indent))...)

	lines = append(lines, "")
	const databaseTitle = "支持数据库"
	const tuning = "（单库默认独占调优 · 多库自动按共存档分配内存）"
	if len(indent)+DisplayWidth(databaseTitle+tuning) <= width {
		lines = append(lines, indent+t.Style(databaseTitle, Bold)+t.Style(tuning, Dim))
	} else {
		lines = append(lines, t.welcomeWrap(databaseTitle, Bold, width, len(indent))...)
		lines = append(lines, t.welcomeWrap(tuning, Dim, width, len(indent))...)
	}
	rule := indent + t.Style(strings.Repeat("─", width-len(indent)), Dim)
	lines = append(lines, rule)
	lines = append(lines, t.welcomeDatabases(info.Majors, width, indent)...)
	lines = append(lines, rule)

	command := info.Command + " "
	sections := []struct {
		title  string
		fields []Field
	}{
		{"常用安装", []Field{
			{Label: "查看本机可用介质", Value: command + "list", Command: true},
			{Label: "默认安装单库", Value: command + "install dm8", Command: true},
			{Label: "选版本/模式/目录", Value: command + "install kingbase -v8 -m mysql -d /data/kb", Command: true},
			{Label: "多库共存安装", Value: command + "install dm8 kingbase vastbase", Command: true},
		}},
		{"日常管理", []Field{
			{Label: "查看状态与登录方式", Value: command + "status", Command: true},
			{Label: "启停与重建实例", Value: command + "start | stop | restart | reset <数据库|all>", Command: true},
			{Label: "导入或更新授权", Value: command + "license <数据库> ./license.dat", Command: true},
			{Label: "彻底卸载与清缓存", Value: command + "uninstall <数据库|all> [--purge]", Command: true},
		}},
	}
	for _, section := range sections {
		lines = append(lines, "")
		lines = append(lines, t.welcomeWrap(section.title, Bold, width, len(indent))...)
		lines = append(lines, t.welcomeGuide(section.fields, width, len(indent))...)
	}
	return strings.Join(lines, "\n")
}

func (t *Terminal) welcomeWrap(value, color string, width, column int) []string {
	column = min(column, width-2)
	parts := Wrap(value, width-column)
	for i, part := range parts {
		parts[i] = spaces(column) + t.Style(part, color)
	}
	return parts
}

func (t *Terminal) welcomeGuide(fields []Field, width, indent int) []string {
	guideWidth := min(indent+3, width-2)
	labelWidth := 0
	for _, field := range fields {
		labelWidth = max(labelWidth, DisplayWidth(field.Label))
	}
	column := labelWidth + len(Gap)
	var lines []string
	for _, field := range fields {
		value, color := Visible(field.Value), ""
		if field.Command {
			value, color = "$ "+value, Cyan
		}
		available := width - guideWidth
		if available-column >= min(16, max(2, DisplayWidth(value))) {
			parts := t.welcomeWrap(value, color, available, column)
			parts[0] = t.Style(padRight(field.Label, labelWidth), Dim) + Gap + parts[0][column:]
			lines = append(lines, parts...)
		} else {
			lines = append(lines, t.welcomeWrap(field.Label, Dim, available, 0)...)
			lines = append(lines, t.welcomeWrap(value, color, available, 0)...)
		}
	}
	if guideWidth > 0 {
		lead := min(indent, guideWidth-1)
		for i, line := range lines {
			mark := "│"
			if i == len(lines)-1 {
				mark = "╵"
			}
			lines[i] = spaces(lead) + t.Style(mark, Dim) + spaces(guideWidth-lead-1) + line
		}
	}
	return lines
}

func welcomeVersions(db string, majors []string) string {
	versions := slices.Clone(majors)
	for i := range versions {
		versions[i] = strings.ToUpper(versions[i])
	}
	if len(versions) > 1 {
		switch db {
		case tuner.Kingbase:
			versions[0] += "(默认)"
		case tuner.Vastbase:
			versions[0] += "(默认)"
			for i := 1; i < len(versions); i++ {
				versions[i] = strings.TrimPrefix(versions[i], "V")
			}
			return strings.Join(versions, "/")
		}
	}
	return strings.Join(versions, " / ")
}

func (t *Terminal) welcomeDatabases(majors map[string][]string, width int, indent string) []string {
	const gap = "  "
	var widths [4]int
	var rows [][5]string
	for _, db := range tuner.Engines {
		row := [5]string{db, tuner.Names[db], fmt.Sprintf(":%d", tuner.Ports[db]), welcomeVersions(db, majors[db]), strings.Join(tuner.Modes[db], "/")}
		for i := range widths {
			widths[i] = max(widths[i], DisplayWidth(row[i]))
		}
		rows = append(rows, row)
	}
	column := len(indent)
	for _, cellWidth := range widths {
		column += cellWidth + len(gap)
	}
	var lines []string
	for _, row := range rows {
		modeColumn := column
		if width-column >= 16 {
			lead := indent + t.Style(padRight(row[0], widths[0]), Bold) + gap
			for i := 1; i < len(widths); i++ {
				lead += padRight(row[i], widths[i]) + gap
			}
			parts := t.welcomeWrap(row[4], "", width, column)
			parts[0] = lead + parts[0][column:]
			lines = append(lines, parts...)
		} else {
			if len(indent)+DisplayWidth(row[0]+gap+row[1]) <= width {
				lines = append(lines, indent+t.Style(row[0], Bold)+gap+row[1])
			} else {
				lines = append(lines, t.welcomeWrap(row[0], Bold, width, len(indent))...)
				lines = append(lines, t.welcomeWrap(row[1], "", width, len(indent)+2)...)
			}
			parts := t.welcomeWrap(row[2]+gap+row[3]+gap+row[4], "", width, len(indent)+2)
			lines = append(lines, parts...)
			modeColumn = min(len(indent)+2, width-2)
			if lead, ok := strings.CutSuffix(parts[len(parts)-1], row[4]); ok {
				modeColumn = DisplayWidth(lead)
			}
		}
		if row[0] == tuner.HighGo {
			const note = "（V9 需放 License，-v4.5 内置试用）"
			if modeColumn+DisplayWidth(row[4]+note) <= width {
				lines[len(lines)-1] += t.Style(note, Dim)
			} else {
				lines = append(lines, t.welcomeWrap(note, Dim, width, modeColumn)...)
			}
		}
	}
	return lines
}
