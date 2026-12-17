package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/instance"
	"github.com/wublabdubdub/cndbgo/internal/offline"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

type installation struct {
	db, data, filename, license, url string
	pkg                              core.Package
	tuning                           tuner.Result
}

func (a application) licenseFor(db string) string {
	if path := a.args.Value("license-file"); path != "" {
		return path
	}
	if dir := a.args.Value("license-dir"); dir != "" {
		path := filepath.Join(dir, db)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}
func (a application) highgoLicense() string {
	for _, path := range []string{a.args.Value("license-file"), a.licenseFor(tuner.HighGo), a.layout.HighGoLicense} {
		if instance.LicenseReady(path) {
			return path
		}
	}
	return ""
}
func (a application) retryCommand() string {
	values := []instance.RetryOption{}
	for _, flag := range []string{"data-dir", "local-dir", "mirror", "version", "mode", "edition", "license-file", "license-dir",
		"profile", "mem-mb", "cpu", "disk", "case-sensitive"} {
		value := a.args.Value(flag)
		if flag == "mirror" && value == core.DefaultMirror || flag == "case-sensitive" && value == "N" {
			continue
		}
		values = append(values, instance.RetryOption{Flag: "--" + flag, Value: value})
	}
	return instance.InstallRetryCommand(a.layout, a.args.Targets, values, a.args.Has("verbose"), a.args.Has("dry-run"))
}

func validateInstallation(args Args) error {
	dbs := args.Engines()
	for _, db := range dbs {
		if _, err := core.RequestedMajor(db, args.Value("version"), args.Value("edition")); err != nil {
			return err
		}
		if _, err := tuner.CompatibilityMode(db, args.Value("mode")); err != nil {
			return err
		}
	}
	if pw := args.Value("password"); pw != "" && !instance.GoodPassword(pw) {
		return fmt.Errorf("初始口令需为 12 至 47 位，包含大小写字母、数字和 _@#%%+=,- 中的符号")
	}
	if args.Has("license-file") && len(dbs) > 1 {
		return fmt.Errorf("多库授权请使用 --license-dir")
	}
	return nil
}

func (a application) installation(ctx context.Context, host core.Host) error {
	dbs := a.args.Engines()
	failures := map[string]error{}
	process := func() error {
		localOSDir := ""
		if local := a.local(); local != "" {
			var err error
			localOSDir, err = offline.LocalOSDir(ctx, local, host)
			if err != nil {
				return err
			}
		}
		records, err := a.layout.Records()
		if err != nil {
			return err
		}
		dirs, err := instance.InstallDataDirs(a.layout, dbs, a.args.Value("data-dir"), records)
		if err != nil {
			return err
		}
		if !a.args.Has("dry-run") {
			for _, db := range dbs {
				recovered, err := instance.PrepareInstallRetry(ctx, a.layout, db, records[db])
				if err != nil {
					return err
				}
				if recovered == nil {
					delete(records, db)
					continue
				}
				if instance.New(a.layout, db, recovered).Base() != dirs[db] {
					return fmt.Errorf("当前安装根已有 %s 实例且数据目录不同", db)
				}
				records[db] = recovered
			}
		}
		known := map[string]*instance.Record{}
		for db, r := range records {
			if !instance.RetryableInstall(r) {
				known[db] = r
			}
		}
		profile, media, err := a.plan(ctx, host, known, dirs, failures)
		if err != nil || a.args.Has("dry-run") {
			return err
		}
		return a.installMedia(ctx, host, profile, known, media, failures, localOSDir)
	}
	var err error
	if a.args.Has("dry-run") {
		err = process()
	} else {
		err = a.layout.Transaction(ctx, true, process)
	}
	for _, db := range dbs {
		if failure := failures[db]; failure != nil {
			a.err.Write(a.err.Problem(failure, db))
		}
	}
	if err != nil {
		return err
	}
	if len(failures) > 0 {
		var failed []string
		for _, db := range dbs {
			if failures[db] != nil {
				failed = append(failed, db)
			}
		}
		return &core.Notice{Title: "安装未完成", Fields: []ui.Field{{Label: "待处理", Value: strings.Join(failed, "、")},
			{Label: "重试", Value: a.retryCommand(), Command: true}}}
	}
	return nil
}

func (a application) plan(ctx context.Context, host core.Host, known map[string]*instance.Record, dirs map[string]string, failures map[string]error) (string, []installation, error) {
	dbs := a.args.Engines()
	union := map[string]bool{}
	for db := range known {
		union[db] = true
	}
	for _, db := range dbs {
		union[db] = true
	}
	profile := a.args.Value("profile")
	if profile == "" {
		profile = tuner.Dedicated
		if len(union) > 1 {
			profile = tuner.Coexist
		}
	}
	if len(union) > 1 && profile == tuner.Dedicated {
		return "", nil, fmt.Errorf("同一根目录安装多库需采用 coexist 档位")
	}
	version, mode, edition := a.args.Value("version"), a.args.Value("mode"), a.args.Value("edition")
	local, mirror := a.local(), a.mirror()
	var manifest *core.Manifest
	if local != "" && slices.ContainsFunc(dbs, func(db string) bool { return known[db] == nil }) {
		var err error
		manifest, err = core.ManifestFrom(ctx, core.ManifestOptions{LocalDir: local})
		if err != nil {
			return "", nil, err
		}
	}
	majors := map[string]string{}
	modes := map[string]string{}
	for _, db := range dbs {
		majors[db], _ = core.RequestedMajor(db, version, edition)
		modes[db] = mode
		if manifest != nil && known[db] == nil {
			major, savedMode := core.PublishedDefaults(manifest, db, host.Arch)
			if major != "" && version == "" && edition == "" {
				majors[db] = major
			}
			if mode == "" {
				modes[db] = savedMode
			}
		}
	}
	var highgo string
	if majors[tuner.HighGo] == "v9.0" && known[tuner.HighGo] == nil {
		highgo = a.highgoLicense()
		if highgo == "" {
			err := instance.MissingHighGoLicense(a.layout, !a.args.Has("dry-run"))
			if len(dbs) == 1 {
				return "", nil, err
			}
			failures[tuner.HighGo] = err
		}
	}
	for _, db := range dbs {
		if known[db] == nil && failures[db] == nil {
			if manifest == nil {
				var err error
				manifest, err = core.ManifestFrom(ctx, core.ManifestOptions{Mirror: mirror, DryRun: a.args.Has("dry-run")})
				if err != nil {
					return "", nil, err
				}
			}
			if local != "" && !a.args.Has("dry-run") {
				if err := core.SaveLocalManifestCache(a.layout.ManifestCache(), local, manifest); err != nil {
					return "", nil, err
				}
			} else if local == "" && (!a.args.Has("dry-run") || mirror != core.DefaultMirror) {
				_ = core.SaveManifestCache(a.layout.ManifestCache(), mirror, manifest)
			}
			break
		}
	}
	subtitle := "安装计划"
	if a.args.Has("dry-run") {
		subtitle += " · 仅预览"
	}
	a.out.Write(a.out.Heading("cndbgo install", subtitle))
	var result []installation
	for _, db := range dbs {
		if failures[db] != nil {
			continue
		}
		port := tuner.Ports[db]
		if r := known[db]; r != nil {
			current := instance.New(a.layout, db, r)
			if r.Phase != instance.Ready && r.Phase != instance.NeedLicense {
				return "", nil, fmt.Errorf("%s 存在尚未完成的实例重建", db)
			}
			if (version != "" || db == tuner.HighGo && edition != "") && current.Major() != majors[db] {
				return "", nil, fmt.Errorf("当前安装根已有其他 %s 版本，请使用独立安装根或先卸载现有实例", db)
			}
			if mode != "" && r.Tuning.Mode != mode {
				return "", nil, fmt.Errorf("当前安装根已有其他 %s 兼容模式，请使用独立安装根或先卸载现有实例", db)
			}
			var fields []ui.Field
			if a.args.Has("data-dir") {
				fields = append(fields, ui.Field{Label: "数据目录", Value: dirs[db]})
			}
			a.out.Write("\n" + a.out.Notice("running", "已安装", fields, db, &port))
			continue
		}
		wantedEdition := edition
		if db == tuner.HighGo && (version != "" || edition != "") {
			wantedEdition = core.HighGoEditions[majors[db]]
		}
		pkg, tier, err := core.SelectPackage(manifest, db, host, core.SelectionOptions{Edition: wantedEdition, Major: majors[db],
			Mode: modes[db], PreferPublished: true, LocalDir: local})
		if err != nil {
			return "", nil, err
		}
		license := a.licenseFor(db)
		if instance.HighGoRequiresLicense(pkg) {
			license = highgo
			if license == "" {
				license = a.highgoLicense()
			}
			if license == "" {
				err := instance.MissingHighGoLicense(a.layout, !a.args.Has("dry-run"))
				if len(dbs) == 1 {
					return "", nil, err
				}
				failures[db] = err
				continue
			}
		}
		if license != "" {
			if _, err := instance.LicenseBytes(license); err != nil {
				return "", nil, err
			}
		}
		mem, cpu, disk := a.args.Number("mem-mb"), a.args.Number("cpu"), a.args.Value("disk")
		if mem == 0 {
			mem = host.MemoryMiB
		}
		if cpu == 0 {
			cpu = host.CPU
		}
		if disk == "" {
			disk = core.Probe(dirs[db]).Disk
		}
		edition := pkg.Edition
		if edition == "" && db == tuner.HighGo {
			edition = core.HighGoEditions[majors[db]]
		}
		if edition == "" {
			edition = a.args.Value("edition")
		}
		calculated, err := tuner.Calculate(db, mem, cpu, disk, profile, modes[db], tuner.Options{Count: 4,
			CaseSensitive: a.args.Value("case-sensitive"), Edition: edition})
		if err != nil {
			return "", nil, err
		}
		kind, title := "warn", "待同步 SHA256"
		if pkg.Published() || core.LocalArtifact(local, pkg) != "" {
			kind, title = "progress", "可安装"
		}
		label := pkg.Path
		if pkg.Size != nil {
			label += " · " + ui.FormatSize(pkg.Size)
		}
		version := pkg.Version
		if version == "" {
			version = strings.ToUpper(majors[db])
		}
		data := dirs[db]
		if db == tuner.DM8 {
			data = filepath.Join(data, "DAMENG")
		}
		a.out.Write("\n" + a.out.Notice(kind, title, []ui.Field{{Label: "介质", Value: label, Note: tier + "匹配"},
			{Label: "版本 / 模式", Value: version + " · " + calculated.Mode}, {Label: "数据目录", Value: data}, {Label: "档位", Value: profile}}, db, &port))
		result = append(result, installation{db: db, data: dirs[db], license: license, url: manifest.Licenses[db], pkg: pkg, tuning: calculated})
	}
	return profile, result, nil
}

func (a application) showInstallAccess(ctx context.Context, dbs []string) {
	var cards []string
	for _, db := range dbs {
		r, err := a.layout.Read(db)
		if err != nil || r == nil || r.Bin == "" {
			continue
		}
		i := instance.New(a.layout, db, r)
		state := i.State(ctx)
		cards = append(cards, a.out.Card(db, tuner.Names[db], i.Port(), state, i.AccessFields(state, r.LicenseURL, true)))
	}
	if len(cards) > 0 {
		a.out.Write("\n" + strings.Join(append([]string{a.out.Notice("success", "安装完成，数据库访问信息", nil, "", nil)}, cards...), "\n\n"))
	}
}
func (a application) startInstalled(ctx context.Context, i *instance.Instance, license string) error {
	if err := i.PublishClient(a.out); err != nil {
		return err
	}
	if license != "" {
		return i.ApplyLicense(ctx, license)
	}
	if i.Record.Phase != instance.NeedLicense || i.DB == tuner.Vastbase && i.HasLicense() {
		var pending *instance.LicenseRequired
		if err := i.Start(ctx); err != nil && !errors.As(err, &pending) {
			return err
		}
	}
	if i.DB == tuner.DM8 && i.Record.DM8OriginalMembers != nil && i.Record.LocalAuth == "" {
		if err := i.PrepareDM8Group(ctx); err != nil {
			return err
		}
		if err := i.EnableDM8OSAuth(ctx); err != nil {
			return err
		}
	}
	if i.DB == tuner.Vastbase && i.Record.Phase == instance.Ready && i.Record.VastbaseRemoteUser == "" {
		return i.SyncVastbaseRemoteLogin(ctx)
	}
	return nil
}
func (a application) installMedia(ctx context.Context, h core.Host, profile string, known map[string]*instance.Record, media []installation, failures map[string]error, localOSDir string) error {
	dbs := a.args.Engines()
	var completed []string
	defer func() { a.showInstallAccess(ctx, completed) }()
	if len(media) == 0 {
		for _, db := range dbs {
			if failures[db] != nil {
				continue
			}
			if err := a.startInstalled(ctx, instance.New(a.layout, db, known[db]), a.licenseFor(db)); err != nil {
				return err
			}
			completed = append(completed, db)
		}
		return nil
	}
	minimum := tuner.MinInstallMemory[profile]
	if a.layout.Production() && (h.MemoryMiB < minimum || a.args.Number("mem-mb") > h.MemoryMiB) {
		return fmt.Errorf("%s 档位需要至少 %d MiB 宿主机内存，--mem-mb 不得超过实际容量", profile, minimum)
	}
	local := a.local()
	space := make([]instance.InstallSpaceRequest, 0, len(media))
	for n := range media {
		candidate := &media[n]
		plan, err := core.PlanMediaSpace(candidate.pkg, a.layout.Cache, local)
		if err != nil {
			return err
		}
		candidate.pkg = plan.Package
		space = append(space, instance.InstallSpaceRequest{DB: candidate.db, DataDir: candidate.data, Tuning: candidate.tuning,
			Format: candidate.pkg.Format, Size: *candidate.pkg.Size, MediaPath: plan.CachePath, CacheBytes: plan.CacheBytes})
	}
	if err := instance.CheckInstallSpace(ctx, a.layout, space); err != nil {
		return err
	}
	a.out.Write("\n" + a.out.Heading("准备介质"))
	// Keep plain progress and install events on the same stream for log readers.
	progressTerminal := a.out
	if a.out.TTY && a.err.TTY {
		progressTerminal = a.err
	}
	for n := range media {
		candidate := &media[n]
		progress := ui.NewDownloadProgress(progressTerminal, filepath.Base(candidate.pkg.Path))
		filename, err := core.Acquire(ctx, candidate.pkg, core.AcquireOptions{CacheDir: a.layout.Cache, Mirror: a.mirror(), LocalDir: local,
			Download: core.DownloadOptions{Terminal: a.out, Progress: progress}})
		if err != nil {
			failures[candidate.db] = err
			return nil
		}
		candidate.filename = filename
	}
	a.out.Write("\n" + a.out.Heading("初始化与启动"))
	progress := ui.NewInstallProgress(a.out, a.args.Has("verbose"))
	packages := bootstrap.NewPackageManager(a.layout.Production())
	packages.NoNetwork = local != ""
	packages.OfflineDir = localOSDir
	if packages.Active && localOSDir != "" && packages.Name == "" {
		if packages.Lookup("dpkg") != "" {
			packages.Name = "apt-get"
		} else if packages.Lookup("rpm") != "" {
			packages.Name = "dnf"
		}
	}
	if packages.Active && local == "" {
		packages.OfflineSource = func(ctx context.Context) (string, error) {
			return offline.MirrorOSDir(ctx, a.mirror(), a.layout.Cache, h, core.DownloadOptions{})
		}
	}
	logPath := filepath.Join(a.layout.State, "bootstrap.log")
	err := progress.Stage(logPath, 0, "已检查运行环境与内核参数", []string{a.args.Value("password")}, func() error {
		log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer log.Close()
		if err := log.Chmod(0o600); err != nil {
			return err
		}
		if err := packages.PrepareTools(ctx, log); err != nil {
			return err
		}
		if err := instance.ApplyBaseline(ctx, a.layout, h, log); err != nil {
			return err
		}
		if profile == tuner.Coexist {
			for _, db := range tuner.Engines {
				r := known[db]
				if r == nil {
					continue
				}
				if r.Phase != instance.Ready && r.Phase != instance.NeedLicense {
					return fmt.Errorf("%s 未完成安装，请先清理该实例", db)
				}
				if err := instance.New(a.layout, db, r).ConvertToCoexist(ctx, h, log); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, candidate := range media {
		_, err := instance.Install(ctx, instance.InstallOptions{Layout: a.layout, DB: candidate.db, Tuning: candidate.tuning, Package: candidate.pkg,
			Filename: candidate.filename, DataDir: candidate.data, Password: a.args.Value("password"), LicensePath: candidate.license,
			LicenseURL: candidate.url, Progress: progress, Packages: packages, Terminal: a.out})
		if err != nil {
			failures[candidate.db] = err
		}
	}
	for _, db := range dbs {
		if failures[db] != nil {
			continue
		}
		if r := known[db]; r != nil && r.Phase != instance.NeedLicense && !instance.New(a.layout, db, r).IsRunning(ctx) {
			continue
		}
		completed = append(completed, db)
	}
	return nil
}
