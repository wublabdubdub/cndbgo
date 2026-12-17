// Package cli implements the cndbgo command line.
package cli

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

type Args struct {
	Command, Root   string
	Action          string
	Targets         []string
	LicenseArgument string
	Help, Version   bool
	options         map[string]string
}

func (a Args) Value(name string) string { return a.options[name] }
func (a Args) Has(name string) bool     { _, ok := a.options[name]; return ok }
func (a Args) Number(name string) int   { n, _ := strconv.Atoi(a.Value(name)); return n }

func (a Args) needsElevation() bool {
	switch a.Command {
	case "install":
		return !a.Has("dry-run")
	case "license":
		return a.LicenseArgument != ""
	case "uninstall", "start", "stop", "restart", "reset":
		return true
	default:
		return false
	}
}

func (a Args) Engines() []string {
	if len(a.Targets) == 1 && a.Targets[0] == "all" {
		return slices.Clone(tuner.Engines[:])
	}
	var result []string
	for _, db := range a.Targets {
		if !slices.Contains(result, db) {
			result = append(result, db)
		}
	}
	return result
}

type option struct {
	name, short, value, help string
	choices                  []string
}

var rootOption = option{"root", "", "目录", "使用独立安装根目录", nil}
var media = []option{
	{"mirror", "", "URL", "指定分发站", nil}, {"local-dir", "", "目录", "离线目录，包含 manifest.json 和 pkgs", nil},
}
var selection = []option{
	{"version", "v", "大版本", "选择数据库大版本，如 -v8 或 --version=2.2", nil},
	{"mode", "m", "模式", "oracle / mysql / pg / sqlserver / native，瀚高默认 pg，其余默认 oracle", []string{"oracle", "mysql", "pg", "sqlserver", "native"}},
	{"edition", "", "版本", "瀚高默认 V9.0.10 企业版，see 选择 V4.5 安全版", []string{"see", "enterprise"}},
}
var installOptions = []option{
	{"dry-run", "", "", "查看安装计划", nil}, {"verbose", "", "", "实时显示脱敏后的原厂安装日志", nil},
	{"data-dir", "d", "路径", "绝对数据路径，安装多库时按数据库标识创建子目录", nil},
	{"password", "", "口令", "使用指定初始管理员口令", nil}, {"license-file", "", "文件", "单库安装时预置 License", nil},
	{"license-dir", "", "目录", "读取按数据库标识命名的 License", nil},
	{"profile", "", "档位", "单库独占或四库共存", []string{"dedicated", "coexist"}},
	{"mem-mb", "", "MiB", "指定宿主机内存", nil}, {"cpu", "", "核数", "指定 CPU 核数", nil},
	{"disk", "", "类型", "SSD 或 HDD", []string{"ssd", "hdd"}},
	{"case-sensitive", "", "Y|N", "达梦标识符区分大小写", []string{"Y", "N"}},
}
var listOptions = []option{
	{"arch", "", "架构", "预览其他 CPU 架构", []string{"amd64", "arm64"}},
	{"os", "", "os:ver", "预览其他操作系统", nil},
	{"json", "", "", "输出 JSON", nil}, {"refresh", "", "", "联网刷新本地介质清单", nil},
}
var purgeOption = option{"purge", "", "", "一并清理安装包缓存", nil}
var bundleOptions = []option{
	{"output", "o", "路径", "输出目录或 .tar、.tar.gz、.tgz 归档", nil},
	{"arch", "", "架构", "目标架构 amd64 或 arm64，默认使用本机架构", nil},
	{"os", "", "os:ver", "选择目标发行版和版本，如 rocky:9", nil},
	{"with-os-pkgs", "", "", "在匹配的 Linux 主机下载系统运行时依赖", nil},
	{"os-pkgs-dir", "", "目录", "导入已有的 RPM 或 DEB 系统依赖", nil},
}
var serveOptions = []option{
	{"dir", "", "目录", "离线包或分发站的目录", nil},
	{"listen", "", "地址", "监听地址，默认 0.0.0.0:8086", nil},
	{"advertise", "", "URL", "客户端访问地址，默认按监听地址自动生成", nil},
}
var commands = []struct{ name, help string }{
	{"welcome", "显示数据库支持范围和常用命令"},
	{"doctor", "探测系统、CPU、内存、磁盘和解包工具"}, {"list", "查看介质兼容性、发布状态和本机实例"},
	{"install", "匹配、校验并安装介质"}, {"license", "安装并启用厂商 License"}, {"status", "查询四库状态、连接和授权入口"},
	{"start", "启动实例"}, {"stop", "停止实例"}, {"restart", "重启实例"}, {"reset", "清空实例数据并重新初始化"}, {"uninstall", "卸载实例并删除数据"},
	{"bundle", "创建或校验离线安装包"}, {"serve", "启动局域网离线分发站"},
}
var osSpec = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*:[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func optsFor(command string) []option {
	opts := []option{rootOption}
	switch command {
	case "welcome":
		opts = append(opts, option{"entry", "", "路径", "显示生效的 CLI 入口路径", nil})
	case "list":
		opts = append(opts, media...)
		opts = append(opts, selection...)
		opts = append(opts, listOptions...)
	case "install":
		opts = append(opts, installOptions[:2]...)
		opts = append(opts, media...)
		opts = append(opts, installOptions[2:6]...)
		opts = append(opts, selection...)
		opts = append(opts, installOptions[6:]...)
	case "uninstall":
		opts = append(opts, purgeOption)
	case "bundle":
		opts = append(opts, bundleOptions...)
		opts = append(opts, media...)
		opts = append(opts, selection...)
	case "serve":
		opts = append(opts, serveOptions...)
	}
	return opts
}

func Parse(argv []string) (Args, error) {
	args := Args{Root: os.Getenv("CNDBGO_HOME"), options: map[string]string{}}
	positional := false
	for i := 0; i < len(argv); i++ {
		value := argv[i]
		if !positional {
			switch value {
			case "--":
				positional = true
				continue
			case "-h", "--help":
				args.Help = true
				return args, nil
			case "--version":
				if args.Command == "" {
					args.Version = true
					return args, nil
				}
			}
			if strings.HasPrefix(value, "-") && value != "-" {
				key, attached, inline := strings.Cut(value, "=")
				if !strings.HasPrefix(key, "--") && len(key) > 2 {
					if !inline {
						attached = key[2:]
					}
					inline, key = true, key[:2]
				}
				var found option
				for _, candidate := range optsFor(args.Command) {
					if key == "--"+candidate.name || candidate.short != "" && key == "-"+candidate.short ||
						key == "--license" && candidate.name == "license-file" {
						found = candidate
						break
					}
				}
				if found.name == "" {
					return args, fmt.Errorf("无法识别参数 %s", value)
				}
				if found.value == "" {
					if inline {
						return args, fmt.Errorf("参数 %s 不接受参数值", key)
					}
					args.options[found.name] = "true"
					continue
				}
				if !inline {
					if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "-") {
						return args, fmt.Errorf("参数 %s 缺少参数值", key)
					}
					i++
					attached = argv[i]
				}
				if attached == "" && slices.Contains([]string{"local-dir", "mirror", "arch", "output", "dir", "listen", "advertise", "os-pkgs-dir"}, found.name) {
					return args, fmt.Errorf("参数 %s 缺少参数值", key)
				}
				if found.name == "mode" {
					attached = strings.ToLower(attached)
				}
				if len(found.choices) > 0 && !slices.Contains(found.choices, attached) {
					return args, fmt.Errorf("参数 %s 取值无效 %q（可选值 %s）", key, attached, strings.Join(found.choices, "、"))
				}
				switch found.name {
				case "root":
					if attached == "" {
						return args, fmt.Errorf("--root 缺少目录值")
					}
					args.Root = attached
				case "cpu", "mem-mb":
					n, err := strconv.Atoi(attached)
					if err != nil || n < 1 {
						return args, fmt.Errorf("参数 %s 需要正整数", key)
					}
				case "os":
					if !osSpec.MatchString(attached) {
						return args, fmt.Errorf("操作系统使用 os:ver 格式，例如 kylin:V10")
					}
					id, ver, _ := strings.Cut(attached, ":")
					attached = strings.ToLower(id) + ":" + ver
				}
				args.options[found.name] = attached
				continue
			}
		}
		if args.Command == "" {
			found := false
			for _, command := range commands {
				if value == command.name {
					found = true
					break
				}
			}
			if !found {
				return args, fmt.Errorf("子命令取值无效 %q", value)
			}
			args.Command = value
			continue
		}
		if args.Command == "license" && len(args.Targets) == 1 && args.LicenseArgument == "" {
			args.LicenseArgument = value
			continue
		}
		if args.Command == "bundle" && args.Action == "" {
			args.Action = value
			continue
		}
		args.Targets = append(args.Targets, value)
	}
	if args.Command == "" {
		args.Help = true
		return args, nil
	}
	switch args.Command {
	case "bundle":
		switch args.Action {
		case "create":
			if args.Value("output") == "" {
				return args, fmt.Errorf("缺少必填参数 -o/--output")
			}
			if slices.Contains(args.Targets, "all") && len(args.Targets) != 1 {
				return args, fmt.Errorf("all 必须单独指定")
			}
			for _, db := range args.Targets {
				if db != "all" && !slices.Contains(tuner.Engines[:], db) {
					return args, fmt.Errorf("数据库取值无效 %q", db)
				}
			}
		case "verify":
			if len(args.Targets) != 1 {
				return args, fmt.Errorf("bundle verify 需要一个离线目录或归档路径")
			}
			for name := range args.options {
				if name != "root" {
					return args, fmt.Errorf("bundle verify 不接受 --%s", name)
				}
			}
		default:
			return args, fmt.Errorf("bundle 需要子命令 create 或 verify")
		}
	case "serve":
		if args.Value("dir") == "" || len(args.Targets) != 0 {
			return args, fmt.Errorf("serve 需要 --dir 目录")
		}
	case "list", "doctor", "status", "welcome":
		if len(args.Targets) > 0 {
			return args, fmt.Errorf("无法识别参数 %s", strings.Join(args.Targets, " "))
		}
	default:
		if args.Command == "install" && slices.Equal(args.Targets, []string{"cli"}) {
			if args.Value("local-dir") == "" {
				return args, fmt.Errorf("install cli 需要 --local-dir 目录")
			}
			for name := range args.options {
				if name != "root" && name != "local-dir" && name != "dry-run" {
					return args, fmt.Errorf("install cli 不接受 --%s", name)
				}
			}
			return args, nil
		}
		if len(args.Targets) == 0 {
			return args, fmt.Errorf("缺少必填参数 数据库")
		}
		for _, name := range args.Targets {
			if !slices.Contains(tuner.Engines[:], name) && !(name == "all" && args.Command != "license") {
				return args, fmt.Errorf("数据库取值无效 %q", name)
			}
		}
		if args.Command != "install" && len(args.Targets) != 1 {
			return args, fmt.Errorf("无法识别参数 %s", strings.Join(args.Targets[1:], " "))
		}
		if args.Command == "install" && slices.Contains(args.Targets, "all") && len(args.Targets) != 1 {
			return args, fmt.Errorf("all 必须单独指定")
		}
		if args.Command == "install" && args.Has("version") && len(args.Engines()) != 1 {
			return args, fmt.Errorf("指定 -v/--version 时仅支持单个数据库")
		}
	}
	return args, nil
}

func usage(command string) string {
	if command == "" {
		return "cndbgo [-h] [--version] [--root 目录] 子命令 ..."
	}
	switch command {
	case "bundle":
		return "cndbgo bundle create [数据库 ...|all] -o 路径 [选项]\ncndbgo bundle verify <目录|.tar|.tar.gz|.tgz>"
	case "serve":
		return "cndbgo serve --dir 目录 [--listen 0.0.0.0:8086] [--advertise URL]"
	}
	words := []string{"cndbgo", command, "[-h]"}
	for _, opt := range optsFor(command) {
		if opt.name == "root" {
			continue
		}
		label := "--" + opt.name
		if opt.short != "" {
			label = "-" + opt.short
		}
		if opt.value != "" {
			label += " " + opt.value
		}
		words = append(words, "["+label+"]")
	}
	switch command {
	case "license":
		words = append(words, "数据库", "[License 文件]")
	case "install":
		words = append(words, "数据库", "[数据库 ...]")
	case "start", "stop", "restart", "reset", "uninstall":
		words = append(words, "数据库")
	}
	return strings.Join(words, " ")
}
func help(t *ui.Terminal, command string) string {
	title, subtitle := "cndbgo", "国产数据库单机安装与实例管理"
	if command != "" {
		title += " " + command
		subtitle = "命令帮助"
	}
	blocks := []string{t.Heading(title, subtitle), t.Section("用法", []ui.Field{{Value: usage(command), Command: true}})}
	if command == "" {
		fields := []ui.Field{}
		for _, command := range commands {
			fields = append(fields, ui.Field{Label: command.name, Value: command.help})
		}
		blocks = append(blocks, t.Section("子命令", fields))
	} else if command == "bundle" {
		blocks = append(blocks, t.Section("子命令", []ui.Field{
			{Label: "create", Value: "选择已发布介质并创建离线包，默认包含四库"},
			{Label: "verify", Value: "校验离线目录或归档中的文件与 SHA256"},
		}))
	} else if command != "serve" && command != "doctor" && command != "list" && command != "status" && command != "welcome" {
		fields := []ui.Field{{Label: "数据库", Value: "数据库标识，all 表示四库"}}
		if command == "install" {
			fields = append(fields, ui.Field{Label: "cli", Value: "与 --local-dir 一起使用，仅安装离线 CLI"})
		}
		if command == "license" {
			fields = append(fields, ui.Field{Label: "License 文件", Value: "厂商授权文件路径"})
		}
		blocks = append(blocks, t.Section("位置参数", fields))
	}
	fields := []ui.Field{{Label: "-h, --help", Value: "显示帮助并退出"}}
	if command == "" {
		fields = append(fields, ui.Field{Label: "--version", Value: "显示版本"})
	}
	for _, opt := range optsFor(command) {
		label := "--" + opt.name
		if opt.value != "" {
			label += " " + opt.value
		}
		if opt.short != "" {
			label = "-" + opt.short + " " + opt.value + ", " + label
		}
		fields = append(fields, ui.Field{Label: label, Value: opt.help})
	}
	return strings.Join(append(blocks, t.Section("选项", fields)), "\n\n")
}
