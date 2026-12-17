package ui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

type CatalogRow struct {
	Engine          string
	Name            string
	Version         string
	SupportedMajors []string
	SupportedModes  []string
	Size            *int64
	Port            int
	LocalStatus     string
	Availability    string
	EditionHint     bool
}

var QuickInstall = [...]string{
	"cndbgo install <engine> [-v 版本] [-m 模式] [-d 数据目录]",
	"cndbgo install kingbase -v8 -m mysql",
	"cndbgo install dm8 -d /mnt/nvme/dm8",
}

func CatalogState(row CatalogRow) string {
	switch row.LocalStatus {
	case "未安装":
		switch row.Availability {
		case "待上传介质":
			return "待发布"
		case "不支持":
			return "不支持"
		}
	case "已安装（运行中）":
		return "运行中"
	case "已安装（已停止）":
		return "已停止"
	case "已安装（待授权）":
		return "待授权"
	}
	return row.LocalStatus
}

func (t *Terminal) Catalog(rows []CatalogRow, subtitle string, preview bool, highgoLicense string, filtered bool) string {
	headings := []string{"ENGINE", "DATABASE", "VERSION", "SIZE", "PORT", "STATUS"}
	widths := []int{8, 19, 12, 10, 5, 12}
	sumWidths := func() int {
		sum := 0
		for _, n := range widths {
			sum += n
		}
		return sum
	}
	const defaultLabel = "(默认)"
	versions := make([]string, len(rows))
	versionWidth := widths[2]
	for i, row := range rows {
		if filtered {
			versions[i] = row.Version
			if versions[i] == "" {
				versions[i] = "-"
			}
		} else {
			majors := slices.Clone(row.SupportedMajors)
			for j, major := range majors {
				majors[j] = strings.ToUpper(major)
			}
			if len(majors) > 1 {
				majors[0] += defaultLabel
			}
			versions[i] = strings.Join(majors, " / ")
		}
		versionWidth = max(versionWidth, DisplayWidth(versions[i]))
	}
	widths[2] += min(max(0, t.Width-len(Indent)-5*2-sumWidths()), versionWidth-widths[2])
	gap := Gap
	if len(Indent)+sumWidths()+5*len(Gap) > t.Width {
		gap = "  "
	}
	budget := t.Width - len(Indent) - 5*len(gap)
	for _, i := range []int{1, 2, 3, 5} {
		widths[i] -= min(max(0, sumWidths()-budget), widths[i]-len(headings[i]))
	}
	cells := func(values []string) []string {
		shown := make([]string, len(values))
		for i, value := range values {
			value = Clip(Visible(value), widths[i])
			if i == 4 {
				shown[i] = padLeft(value, widths[i])
			} else {
				shown[i] = padRight(value, widths[i])
			}
		}
		return shown
	}
	rule := t.Rule(sumWidths() + 5*len(gap))
	lines := []string{t.Heading("cndbgo", "国产数据库单机环境")}
	for _, part := range Wrap(Visible(subtitle), t.Width-len(Indent)) {
		lines = append(lines, Indent+t.Style(part, Dim))
	}
	lines = append(lines, "", Indent+t.Style(strings.TrimRight(strings.Join(cells(headings), gap), " "), Dim), rule)
	for i, row := range rows {
		state := CatalogState(row)
		mark := marks[states[state]]
		values := cells([]string{row.Engine, row.Name, versions[i], FormatSize(row.Size), strconv.Itoa(row.Port), mark.symbol + " " + state})
		values[0] = t.Style(values[0], Bold)
		values[5] = t.Style(strings.TrimRight(values[5], " "), mark.color)
		lines = append(lines, Indent+strings.Join(values, gap))
	}
	footer := func(label, value string, command bool, color string) {
		prefix := Indent + t.Style(padRight(label, 8), Dim) + Gap
		offset := len(Indent) + 8 + len(Gap)
		if command {
			offset += 2
		}
		parts := Wrap(Visible(value), t.Width-offset)
		if command {
			lines = append(lines, prefix+t.Command(parts[0]))
			color = Cyan
		} else {
			lines = append(lines, prefix+t.Style(parts[0], color))
		}
		for _, part := range parts[1:] {
			lines = append(lines, spaces(offset)+t.Style(part, color))
		}
	}
	lines = append(lines, rule, "")
	editionHint := false
	for i, row := range rows {
		label := ""
		if i == 0 {
			label = "兼容模式"
		}
		defaultMode, _ := tuner.CompatibilityMode(row.Engine, "")
		modes := slices.Clone(row.SupportedModes)
		for j, mode := range modes {
			if mode == defaultMode {
				modes[j] += defaultLabel
			}
		}
		footer(label, padRight(row.Engine, 8)+Gap+strings.Join(modes, " · "), false, "")
		editionHint = editionHint || row.EditionHint
	}
	lines = append(lines, "")
	for i, command := range QuickInstall {
		label := ""
		if i == 0 {
			label = "快速使用"
		}
		footer(label, command, true, "")
	}
	if editionHint {
		lines = append(lines, "")
		footer("瀚高 V9", fmt.Sprintf("安装前放置 License %s", highgoLicense), false, "")
		footer("", "官方下载 "+HighGoLicenseURL, false, Dim)
	}
	if preview {
		lines = append(lines, Indent+t.Style("预览平台的 ABI 以目标主机实际环境为准", Dim))
	}
	return strings.Join(lines, "\n")
}
