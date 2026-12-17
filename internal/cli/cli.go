package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/instance"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

type application struct {
	args     Args
	layout   instance.Layout
	out, err *ui.Terminal
}

func Run(ctx context.Context, argv []string, out, err io.Writer) int {
	return runWithElevation(ctx, argv, out, err, instance.Elevate)
}

func runWithElevation(ctx context.Context, argv []string, out, err io.Writer, elevate func(instance.Layout, []string, io.Writer) error) int {
	app := application{out: ui.NewTerminal(out), err: ui.NewTerminal(err)}
	args, parseErr := Parse(argv)
	app.args = args
	if parseErr != nil {
		app.err.Write(app.err.Notice("error", "参数错误", []ui.Field{{Label: "详情", Value: parseErr.Error()},
			{Label: "用法", Value: usage(args.Command), Command: true}}, "", nil))
		return 2
	}
	if args.Version {
		app.out.Write(app.out.Heading("cndbgo " + core.Version))
		return 0
	}
	if args.Help {
		app.out.Write(help(app.out, args.Command))
		return 0
	}
	layout, failure := instance.NewLayout(defaultRoot(args, os.Executable))
	app.layout = layout
	if failure == nil && args.Command == "install" && !slices.Equal(args.Targets, []string{"cli"}) {
		failure = validateInstallation(args)
	}
	if failure == nil && ctx.Err() == nil && layout.Production() && args.needsElevation() {
		failure = elevate(layout, argv, err)
	}
	if failure == nil && ctx.Err() == nil {
		failure = app.execute(ctx)
	}
	if args.Command == "serve" && failure == nil {
		return 0
	}
	if ctx.Err() != nil {
		app.err.Write(app.err.Notice("warn", "操作已中断", []ui.Field{{Label: "提示", Value: instance.CommandFor(layout, "status"),
			Note: "查看状态", Command: true}}, "", nil))
		return 130
	}
	if failure != nil {
		app.err.Write(app.err.Problem(failure, ""))
		return 1
	}
	return 0
}

func defaultRoot(args Args, executable func() (string, error)) string {
	if args.Root != "" {
		return args.Root
	}
	if path, err := executable(); err == nil {
		return instance.ReleaseRoot(path)
	}
	return ""
}

func (a application) execute(ctx context.Context) error {
	switch a.args.Command {
	case "bundle":
		return a.bundle(ctx)
	case "serve":
		return a.serve(ctx)
	case "welcome":
		if info, err := os.Stat(a.layout.State); err == nil && info.IsDir() {
			_ = a.layout.Transaction(ctx, false, func() error {
				instance.RefreshClients(a.layout)
				return nil
			})
		}
		a.welcome(core.Probe(""))
		return nil
	case "list", "doctor", "install":
		disk := ""
		if a.args.Command == "doctor" {
			disk = a.layout.Data
		}
		host := core.Probe(disk)
		host.Fixture = !a.layout.Production()
		switch a.args.Command {
		case "list":
			return a.catalog(ctx, host)
		case "doctor":
			return a.doctor(ctx, host)
		default:
			if slices.Equal(a.args.Targets, []string{"cli"}) {
				return a.installCLI(ctx, host)
			}
			return a.installation(ctx, host)
		}
	case "uninstall":
		return a.uninstall(ctx)
	default:
		manifest, err := core.BundledManifest()
		if err != nil {
			return err
		}
		if a.args.Command == "status" {
			if cached, source, err := core.LoadManifestCache(a.layout.ManifestCache(), ""); err == nil && core.IsLocalManifestSource(source) {
				manifest = cached
			}
			return a.status(ctx, manifest.Licenses)
		}
		return a.admin(ctx, manifest.Licenses)
	}
}

func (a application) welcome(host core.Host) {
	defaultEntry := filepath.Join(a.layout.Links, "cndbgo")
	entry := a.args.Value("entry")
	if entry == "" {
		entry = defaultEntry
	}
	command := strings.TrimSuffix(instance.CommandFor(a.layout, ""), " ")
	if !a.layout.Production() || entry != defaultEntry {
		command = instance.ShellQuote(entry) + strings.TrimPrefix(command, "cndbgo")
	}
	platform := host.OS
	if host.Version != "" {
		platform += ":" + host.Version
	}
	mirror := strings.TrimRight(a.mirror(), "/")
	_, _, cacheErr := core.LoadManifestCache(a.layout.ManifestCache(), mirror)
	if _, source, err := core.LoadManifestCache(a.layout.ManifestCache(), ""); err == nil && core.IsLocalManifestSource(source) {
		mirror, cacheErr = source, nil
	}
	a.out.Write(a.out.Welcome(ui.WelcomeInfo{Version: core.Version, Platform: platform + " · " + host.Arch,
		Entry: entry, Mirror: mirror, Command: command, Cached: cacheErr == nil, Majors: core.Majors}))
}

func configuredMirror(l instance.Layout) string {
	if value := os.Getenv("CNDBGO_MIRROR"); value != "" {
		return value
	}
	data, _ := os.ReadFile(filepath.Join(l.State, "mirror"))
	return strings.TrimSpace(string(data))
}
func (a application) mirror() string {
	if a.args.Has("mirror") {
		return a.args.Value("mirror")
	}
	if mirror := configuredMirror(a.layout); mirror != "" {
		return mirror
	}
	return core.DefaultMirror
}
func (a application) local() string {
	value := a.args.Value("local-dir")
	if value == "" {
		return ""
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return value
	}
	return abs
}
func optional(value string) any {
	if value == "" {
		return nil
	}
	return value
}

type catalogSource struct {
	m                      *core.Manifest
	name, location, mirror string
	refreshFailed          bool
}

func (a application) catalogSource(ctx context.Context) (catalogSource, error) {
	l, local, mirror := a.layout, a.local(), a.mirror()
	refresh := a.args.Has("refresh") || a.args.Has("mirror")
	if local != "" {
		file := filepath.Join(local, "manifest.json")
		m, err := core.ManifestFrom(ctx, core.ManifestOptions{LocalDir: local})
		return catalogSource{m, "local", file, mirror, false}, err
	}
	if !refresh {
		if cached, source, err := core.LoadManifestCache(l.ManifestCache(), ""); err == nil && core.IsLocalManifestSource(source) {
			return catalogSource{cached, "cache", l.ManifestCache(), source, false}, nil
		}
	}
	if refresh {
		retries := 0
		m, err := core.ManifestFrom(ctx, core.ManifestOptions{Mirror: mirror, Timeout: 5 * time.Second, Retries: &retries})
		if err == nil {
			_ = core.SaveManifestCache(l.ManifestCache(), mirror, m)
			location, _ := core.MirrorURL(mirror, "manifest.json")
			return catalogSource{m, "online", location, mirror, false}, nil
		}
	}
	configured := configuredMirror(l)
	if a.args.Has("mirror") || refresh {
		configured = mirror
	}
	if cached, source, err := core.LoadManifestCache(l.ManifestCache(), configured); err == nil {
		return catalogSource{cached, "cache", l.ManifestCache(), source, refresh}, nil
	}
	m, err := core.BundledManifest()
	return catalogSource{m, "bundled", "server/www/manifest.json", mirror, refresh}, err
}

func previewHost(args Args, host core.Host) core.Host {
	if arch := args.Value("arch"); arch != "" && arch != host.Arch {
		host.Arch, host.ABIUnknown = arch, true
	}
	if id, release, ok := strings.Cut(args.Value("os"), ":"); ok && (id != host.OS || release != host.Version) {
		host.OS, host.Version, host.Family, host.ABIUnknown = id, release, core.FamilyFor(id, release, ""), true
		host.System = "linux"
		if slices.Contains([]string{"darwin", "windows", "freebsd", "openbsd", "netbsd"}, id) {
			host.System = id
		}
	}
	return host
}

var installExamples = []string{"cndbgo install kingbase -v8 -m mysql", "cndbgo install vastbase -v2.2 -m pg",
	"cndbgo install dm8 -d /mnt/nvme/dm8"}

func (a application) catalog(ctx context.Context, host core.Host) error {
	selection := a.args.Value("version")
	mode := a.args.Value("mode")
	edition := a.args.Value("edition")
	var targets []string
	var applicable []string
	for _, db := range tuner.Engines {
		if selection != "" && core.NormalizeMajor(db, selection) == "" {
			continue
		}
		applicable = append(applicable, db)
		if mode == "" || slices.Contains(tuner.Modes[db], mode) {
			targets = append(targets, db)
		}
	}
	if len(applicable) == 0 {
		var supported []string
		for _, db := range tuner.Engines {
			supported = append(supported, db+" "+strings.ToUpper(strings.Join(core.Majors[db], " / ")))
		}
		return fmt.Errorf("不支持大版本 %s，支持 %s", selection, strings.Join(supported, "，"))
	}
	if len(targets) == 0 {
		return fmt.Errorf("大版本 %s 不支持兼容模式 %s", selection, mode)
	}
	for _, db := range targets {
		if _, err := core.RequestedMajor(db, selection, edition); err != nil {
			return err
		}
	}
	source, err := a.catalogSource(ctx)
	if err != nil {
		return err
	}
	host = previewHost(a.args, host)
	local := ""
	if source.name == "local" {
		local = a.local()
	}
	var rows []ui.CatalogRow
	var jsonRows []map[string]any
	selectedMajor := ""
	for _, db := range targets {
		major, _ := core.RequestedMajor(db, selection, edition)
		compat, _ := tuner.CompatibilityMode(db, mode)
		if local != "" || core.IsLocalManifestSource(source.mirror) {
			savedMajor, savedMode := core.PublishedDefaults(source.m, db, host.Arch)
			if savedMajor != "" && selection == "" && edition == "" {
				major = savedMajor
			}
			if savedMode != "" && mode == "" {
				compat = savedMode
			}
		}
		if selectedMajor == "" || db != tuner.DM8 {
			if selectedMajor == "" || selectedMajor == "dm8" {
				selectedMajor = major
			}
		}
		var pkg core.Package
		tier := ""
		var item any
		if host.System == "linux" {
			pkg, tier, err = core.SelectPackage(source.m, db, host, core.SelectionOptions{Edition: edition, Major: major, Mode: compat, PreferPublished: true, LocalDir: local})
			var missing *core.NoMatchingPackage
			if err != nil && !errors.As(err, &missing) {
				return err
			}
			if err == nil {
				item = pkg
			}
		}
		size := pkg.Size
		if artifact := core.LocalArtifact(local, pkg); artifact != "" {
			if info, err := os.Stat(artifact); err == nil {
				n := info.Size()
				size = &n
			}
		}
		availability := "不支持"
		if item != nil {
			availability = "待上传介质"
		}
		if size != nil {
			availability = "可安装"
		}
		localStatus := "未安装"
		record, err := a.layout.Read(db)
		if err != nil {
			return err
		}
		if record != nil {
			switch state := instance.New(a.layout, db, record).State(ctx); state {
			case "运行中":
				localStatus = "已安装（运行中）"
			case "已停止":
				localStatus = "已安装（已停止）"
			case "待授权":
				localStatus = instance.NeedLicenseText
			case "重建未完成":
				localStatus = "安装未完成"
			default:
				localStatus = state
			}
		}
		hint := db == tuner.HighGo && major == "v9.0"
		rows = append(rows, ui.CatalogRow{Engine: db, Name: tuner.Names[db], Size: size, Version: pkg.Version, Port: tuner.Ports[db],
			LocalStatus: localStatus, Availability: availability, SupportedMajors: core.Majors[db], SupportedModes: tuner.Modes[db], EditionHint: hint})
		row := map[string]any{"engine": db, "name": tuner.Names[db], "availability": availability, "local_status": localStatus,
			"version": optional(pkg.Version), "major": major, "mode": compat, "supported_majors": core.Majors[db], "supported_modes": tuner.Modes[db],
			"size": size, "port": tuner.Ports[db], "match": optional(tier), "package": item, "license_url": source.m.Licenses[db]}
		if hint {
			row["edition_hint"] = "瀚高 V9.0.10 安装前请将官方 License 放到 " + a.layout.HighGoLicense + " · " + ui.HighGoLicenseURL
		}
		jsonRows = append(jsonRows, row)
	}
	if a.args.Has("json") {
		encoder := json.NewEncoder(a.out.Stream)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		return encoder.Encode(map[string]any{"host": map[string]string{"system": host.System, "os": host.OS, "version": host.Version, "family": host.Family, "arch": host.Arch},
			"mirror": source.mirror, "manifest_source": source.name, "manifest_location": source.location, "abi_checked": host.System == "linux" && !host.ABIUnknown,
			"engines": jsonRows, "hint": "执行 cndbgo install <引擎名> 或 cndbgo install all 开始安装", "examples": installExamples})
	}
	location := map[string]string{"bundled": "随包内置清单", "cache": "本地缓存清单", "online": source.mirror, "local": "离线目录 " + local}[source.name]
	version := host.Version
	if version == "" {
		version = "未知"
	}
	subtitle := fmt.Sprintf("%s:%s · %s · %s", host.OS, version, host.Arch, location)
	if selection != "" {
		subtitle += " · 版本 " + strings.ToUpper(selectedMajor)
	}
	if mode != "" {
		subtitle += " · 模式 " + mode
	}
	if edition != "" && selection == "" {
		version := "V9.0"
		if edition == "see" {
			version = "V4.5"
		}
		subtitle += " · 瀚高版本 " + version
	}
	if source.refreshFailed {
		subtitle += " · 分发站不可达或清单无效"
	} else if source.name == "cache" || source.name == "bundled" {
		subtitle += " · --refresh 刷新"
	}
	if a.local() != "" && source.name != "local" {
		subtitle += " · 离线目录 " + a.local() + " 缺少 manifest.json"
	}
	a.out.Write(a.out.Catalog(rows, subtitle, host.ABIUnknown, a.layout.HighGoLicense, selection != "" || mode != "" || edition != ""))
	return nil
}

func (a application) doctor(_ context.Context, h core.Host) error {
	memory := fmt.Sprintf("%d MiB", h.MemoryMiB)
	if h.MemoryMiB == 0 {
		memory = "未检测到，请通过 --mem-mb 指定"
	}
	or := func(s, fallback string) string {
		if s == "" {
			return fallback
		}
		return s
	}
	manager := "独立进程"
	if instance.Systemd(a.layout) {
		manager = "systemd"
	}
	a.out.Write(a.out.Heading("cndbgo doctor", "系统环境与介质自检"))
	a.out.Write(a.out.Rule(42))
	a.out.Write(a.out.Section("宿主机环境", []ui.Field{
		{Label: "系统", Value: h.OS + " " + or(h.Version, "版本未知")}, {Label: "架构", Value: h.Arch},
		{Label: "CPU / 内存", Value: fmt.Sprintf("%d 核 · %s", h.CPU, memory)}, {Label: "默认磁盘", Value: strings.ToUpper(h.Disk)},
		{Label: "glibc / OpenSSL", Value: or(h.Glibc, "未检测到") + " · " + or(h.OpenSSL, "未检测到")},
		{Label: "OpenSSL ABI", Value: or(strings.Join(h.SSLAbis, "、"), "未检测到")},
		{Label: "服务管理", Value: manager}, {Label: "安装根", Value: a.layout.Opt},
		{Label: "安装依赖", Value: "以 root 在 Linux 裸机安装时会自动补齐基础工具与兼容库。"},
	}))
	iso := []string{}
	for _, tool := range []string{"bsdtar", "7z"} {
		if _, err := exec.LookPath(tool); err == nil {
			iso = append(iso, tool)
		}
	}
	iso = append(iso, "内置 Go ISO9660 / Rock Ridge / Joliet")
	a.out.Write("\n" + a.out.Section("解包能力", []ui.Field{{Label: "ISO", Value: strings.Join(iso, " → ")},
		{Label: "TAR", Value: "内置 TAR / gzip / bzip2 / XZ / Zstandard"}, {Label: "RPM", Value: "内置 RPM / CPIO"},
		{Label: "DEB", Value: "内置 ar / TAR，支持 gzip、XZ、bzip2 和 Zstandard"}}))
	m, err := core.BundledManifest()
	if err != nil {
		return err
	}
	var fields []ui.Field
	for _, db := range tuner.Engines {
		if h.System != "linux" {
			fields = append(fields, ui.Field{Label: db, Value: "厂商介质需在 Linux 上安装", Kind: "skip"})
			continue
		}
		p, tier, err := core.SelectPackage(m, db, h, core.SelectionOptions{})
		if err != nil {
			fields = append(fields, ui.Field{Label: db, Value: err.Error(), Kind: "skip"})
		} else {
			fields = append(fields, ui.Field{Label: db, Value: tier + "匹配  " + p.Path, Kind: "running"})
		}
	}
	a.out.Write("\n" + a.out.Section("默认介质匹配", fields))
	return nil
}
