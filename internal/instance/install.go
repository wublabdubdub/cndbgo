package instance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

type InstallOptions struct {
	Layout                                               Layout
	DB                                                   string
	Tuning                                               tuner.Result
	Package                                              core.Package
	Filename, DataDir, Password, LicensePath, LicenseURL string
	Progress                                             *ui.InstallProgress
	Packages                                             *bootstrap.PackageManager
	Terminal                                             *ui.Terminal
}

func (i *Instance) engineRuntime(work string, log io.Writer) (*engine.Runtime, error) {
	owner, err := i.Owner()
	if err != nil {
		return nil, err
	}
	setup, err := i.asUser()
	if err != nil {
		return nil, err
	}
	r := &engine.Runtime{DB: i.DB, App: i.App(), Data: i.Base(), Work: work, Bin: i.Bin(), Format: i.Record.MediaFormat,
		User: i.DatabaseUser(), Port: i.Port(), Strict: i.Record.Major != "", VastbaseSilent: i.Record.VastbaseSilent,
		Tuning: i.Record.Tuning, Owner: owner, Configure: setup, Log: log}
	if i.Record.Bin == "" {
		r.Bin = ""
	}
	if i.DB == tuner.HighGo && work == "" {
		r.Work, r.Data = i.Data(), i.Data()
	}
	return r, nil
}

func copyMedium(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Chmod(0o644), out.Close())
}
func chownTree(path string, owner *engine.Owner) error {
	if owner == nil {
		return nil
	}
	return filepath.WalkDir(path, func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(name, owner.UID, owner.GID)
	})
}

func (i *Instance) checkManagedData() error {
	path, err := CheckedDataPath(i.Layout, i.Base())
	if err != nil {
		return err
	}
	if path != i.Base() {
		return fmt.Errorf("实例数据目录路径无效 %s", i.Base())
	}
	records, err := i.Layout.Records()
	if err != nil {
		return err
	}
	if err := checkDataOverlap(i, records); err != nil {
		return err
	}
	if i.DB == tuner.DM8 {
		if err := engine.RejectSymlinkDirs(i.Data()); err != nil {
			return err
		}
	}
	if err := engine.RejectSymlinkDirs(i.App()); err != nil {
		return err
	}
	return nil
}

func Install(ctx context.Context, opts InstallOptions) (instance *Instance, err error) {
	l, db := opts.Layout, opts.DB
	if existing, err := l.Read(db); err != nil {
		return nil, err
	} else if existing != nil {
		return nil, fmt.Errorf("%s 已有安装记录", db)
	}
	record := &Record{Phase: "installing", Installed: boolPtr(false), Tuning: opts.Tuning, Media: opts.Package.Path,
		MediaFormat: opts.Package.Format, PackageVersion: opts.Package.Version, Major: core.PackageMajor(opts.Package),
		LicenseURL: opts.LicenseURL, LicenseRequired: opts.Package.LicenseRequired || HighGoRequiresLicense(opts.Package), DataDir: opts.DataDir}
	if opts.Package.SHA256 != nil {
		record.MediaSHA256 = *opts.Package.SHA256
	}
	if digest := filepath.Base(filepath.Dir(opts.Filename)); cacheDigest.MatchString(digest) {
		record.MediaSHA256 = digest
	}
	if db == tuner.Vastbase {
		record.OSUser, record.DatabaseUser = tuner.Users[db], core.Roles[db]
	}
	i := New(l, db, record)
	if err := i.checkManagedData(); err != nil {
		return nil, err
	}
	if err := checkDataParent(l, i.Base()); err != nil {
		return nil, err
	}
	if err := engine.Empty(i.Base()); err != nil {
		return nil, err
	}
	mediumInfo, err := os.Stat(opts.Filename)
	if err != nil {
		return nil, fmt.Errorf("无法读取安装介质 %s：%w", opts.Filename, err)
	}
	if !mediumInfo.Mode().IsRegular() || mediumInfo.Size() < 1 {
		return nil, fmt.Errorf("安装介质不是非空普通文件 %s", opts.Filename)
	}
	record.MediaSize = mediumInfo.Size()
	if err := CheckInstallSpace(ctx, l, []InstallSpaceRequest{{DB: db, DataDir: i.Base(), Tuning: record.Tuning,
		Format: record.MediaFormat, Size: record.MediaSize, MediaPath: opts.Filename}}); err != nil {
		return nil, err
	}
	licenseSource := opts.LicensePath
	if HighGoRequiresLicense(opts.Package) && licenseSource == "" {
		licenseSource = l.HighGoLicense
		if !LicenseReady(licenseSource) {
			return nil, MissingHighGoLicense(l, true)
		}
	}
	var license []byte
	if licenseSource != "" {
		license, err = LicenseBytes(licenseSource)
		if err != nil {
			return nil, err
		}
	}
	if present(i.App()) {
		return nil, fmt.Errorf("安装目标已存在 %s", i.App())
	}
	if i.portOpen(ctx) {
		return nil, fmt.Errorf("端口 %d 已被占用", i.Port())
	}
	packages := opts.Packages
	if packages == nil {
		packages = bootstrap.NewPackageManager(l.Production())
	}
	progress := opts.Progress
	if progress == nil {
		progress = ui.NewInstallProgress(nil, false)
	}
	start := time.Now()
	progress.Engine(db, i.Port(), start, nil)
	password := opts.Password
	if password == "" {
		password = StrongPassword()
	}
	secrets := []string{password}
	if db == tuner.Vastbase {
		secrets = append(secrets, password[:min(15, len(password))])
	}
	stages := func(index int, note string, operation func() error) error {
		return progress.Stage(i.Log(), index, note, secrets, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return operation()
		})
	}
	var work, medium string
	var saved, registered bool
	defer func() {
		if work != "" {
			err = errors.Join(err, os.RemoveAll(work))
		}
		if err != nil && saved && !registered {
			err = errors.Join(err, i.remove(context.WithoutCancel(ctx), true, nil))
		}
	}()
	if err := stages(1, "", func() error {
		if err := i.ManagedAccount(ctx); err != nil {
			return err
		}
		if err := i.Save(); err != nil {
			return err
		}
		saved = true
		owner, err := i.Owner()
		if err != nil {
			return err
		}
		if err := dirOwned(i.App(), 0o755, owner); err != nil {
			return err
		}
		if err := i.prepareData(); err != nil {
			return err
		}
		i.RestoreSELinux(ctx, "")
		if err := i.PrepareDM8Group(ctx); err != nil {
			return err
		}
		if err := i.CreateCredentials(password); err != nil {
			return err
		}
		work, err = os.MkdirTemp(l.Work, db+"-")
		if err != nil {
			return err
		}
		if owner != nil {
			if err := os.Chown(work, owner.UID, owner.GID); err != nil {
				return err
			}
		}
		medium = filepath.Join(work, filepath.Base(opts.Filename))
		if err := os.Link(opts.Filename, medium); err != nil {
			if err := copyMedium(opts.Filename, medium); err != nil {
				return err
			}
		}
		if err := os.Chmod(medium, 0o644); err != nil {
			return err
		}
		if license != nil {
			return engine.WriteOwned(filepath.Join(work, "license"), license, 0o600, owner)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	log, err := logFile(i.Log())
	if err != nil {
		return nil, err
	}
	defer log.Close()
	note := ""
	if !l.Production() {
		note = "已满足"
	}
	if err := stages(2, note, func() error {
		if err := packages.PrepareEngine(ctx, db, log); err != nil {
			return err
		}
		return ctx.Err()
	}); err != nil {
		return nil, err
	}
	r, err := i.engineRuntime(work, log)
	if err != nil {
		return nil, err
	}
	r.Password, r.Packages = password, packages
	if license != nil {
		r.License = filepath.Join(work, "license")
	}
	var media engine.Media
	if err := stages(3, "", func() error {
		media, err = r.Prepare(medium)
		if err != nil {
			return fmt.Errorf("%s 介质解包失败，详见 %s：%w", db, i.Log(), err)
		}
		if err := chownTree(media.Path, r.Owner); err != nil {
			return err
		}
		nested, _ := filepath.Glob(filepath.Join(work, "nested-*"))
		for _, path := range nested {
			if err := chownTree(path, r.Owner); err != nil {
				return err
			}
		}
		if db == tuner.Vastbase {
			return engine.PrepareHost(ctx, l.Production(), media, bootstrap.CommandOptions{Log: log})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := stages(4, "", func() error {
		result, err := r.Install(ctx, media)
		if err != nil {
			return fmt.Errorf("%s 安装程序失败，详见 %s：%w", db, i.Log(), err)
		}
		bin, err := filepath.EvalSymlinks(result.Bin)
		if err != nil || !Within(i.App(), bin) {
			return fmt.Errorf("厂商 bin 目录超出实例安装目录")
		}
		relative, err := filepath.Rel(i.App(), bin)
		if err != nil {
			return err
		}
		record.Bin, record.Server, record.Client, record.VastbaseSilent = relative, result.Server, result.Client, result.VastbaseSilent
		r.Bin, r.VastbaseSilent = bin, result.VastbaseSilent
		if err := chownTree(i.App(), r.Owner); err != nil {
			return err
		}
		if err := dirOwned(i.SocketDir(), 0o755, r.Owner); err != nil {
			return err
		}
		if license != nil && (db != tuner.HighGo || record.MediaFormat == "bin") {
			if err := i.storeLicense(license); err != nil {
				return err
			}
		}
		return i.Save()
	}); err != nil {
		return nil, err
	}
	if err := stages(5, "", func() error {
		if packages.Active {
			if err := packages.RepairLibraries(ctx, db, i.Bin(), record.Server, record.Client, bootstrap.CommandOptions{
				Env: envList(i.Environment()), Log: log, Configure: r.Configure,
			}); err != nil {
				return err
			}
			if err := chownTree(filepath.Join(i.Bin(), ".."), r.Owner); err != nil {
				return err
			}
		}
		if err := i.initialize(ctx, r, nil); err != nil {
			var invalid *engine.InvalidLicense
			if db == tuner.HighGo && record.MediaFormat == "bin" && (errors.As(err, &invalid) || i.startupLicenseError(ctx, map[string]logOffset{}, nil)) {
				return InvalidHighGoLicense(licenseSource)
			}
			return fmt.Errorf("%s 初始化失败，详见 %s：%w", db, i.Log(), err)
		}
		if license != nil && db == tuner.HighGo && record.MediaFormat != "bin" {
			if err := i.storeLicense(license); err != nil {
				return err
			}
		}
		record.LicensePresent = i.HasLicense()
		if license != nil && record.LicensePresent {
			digest, err := core.SHA256File(i.License())
			if err != nil {
				return err
			}
			record.LicenseSHA256 = digest
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := os.RemoveAll(work); err != nil {
		return nil, fmt.Errorf("无法清理解包工作目录 %s：%w", work, err)
	}
	work = ""
	if err := stages(6, "", func() error {
		if err := i.PublishClient(opts.Terminal); err != nil {
			return err
		}
		if record.LocalAuth == "socket" {
			if err := i.configureVastbaseLogin(); err != nil {
				return err
			}
		}
		if db == tuner.HighGo && l.Production() {
			if err := i.updatePGPass(false); err != nil {
				return err
			}
			if record.LocalAuth == "" {
				record.LocalAuth = "pgpass"
			}
		}
		if err := i.Register(ctx); err != nil {
			return err
		}
		record.Phase = Ready
		if err := i.Save(); err != nil {
			return err
		}
		registered = true
		if err := i.Start(ctx); err != nil {
			var pending *LicenseRequired
			if errors.As(err, &pending) {
				if db == tuner.HighGo && record.MediaFormat == "bin" {
					registered = false
					return InvalidHighGoLicense(licenseSource)
				}
				return nil
			}
			return err
		}
		if err := i.EnableDM8OSAuth(ctx); err != nil {
			return err
		}
		return i.SyncVastbaseRemoteLogin(ctx)
	}); err != nil {
		return nil, err
	}
	ready := record.Phase != NeedLicense
	progress.Engine(db, i.Port(), start, &ready)
	return i, nil
}

func (i *Instance) initialize(ctx context.Context, r *engine.Runtime, previousConfig []byte) error {
	if i.DB == tuner.DM8 {
		if err := CheckDM8InitSpace(i.Data(), i.Record.Tuning); err != nil {
			return err
		}
	}
	result, err := r.Initialize(ctx)
	if err != nil {
		return err
	}
	switch i.DB {
	case tuner.Kingbase:
		if result.Preload != "" {
			if result.Preload != filepath.Join(i.App(), bootstrap.ShimRelative) {
				return fmt.Errorf("金仓 KDF 兼容库路径无效")
			}
			i.Record.LDPreload = bootstrap.ShimRelative
		}
	case tuner.Vastbase:
		if previousConfig != nil {
			if err := i.write(i.Config(), previousConfig, 0o600); err != nil {
				return err
			}
		}
		if i.Record.VastbaseSilent {
			i.Record.Tuning.Settings = tuner.PGConnectionSettings(i.DB, i.Record.Tuning.Disk, "")
			i.Record.Tuning.MemoryCheck = nil
			if err := i.rememberVastbaseTrial(); err != nil {
				return err
			}
		}
	case tuner.HighGo:
		if result.Edition == "see" && i.Record.Tuning.Edition != "see" {
			roles := append([]string(nil), tuner.HighGoRoles[:]...)
			i.Record.Tuning.Edition, i.Record.Tuning.Roles = "see", &roles
			i.Record.Tuning.RoleNote = tuner.HighGoRoleNote
			i.Record.Major, i.Record.PackageVersion = "v4.5", "V4.5"
			if err := i.CreateCredentials(r.Password); err != nil {
				return err
			}
		}
	}
	if err := i.Configure(i.Record.Tuning); err != nil {
		return err
	}
	return i.ConfigureHBA()
}

var cacheDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func RetryableInstall(r *Record) bool {
	return r != nil && (r.Installed == nil || !*r.Installed) && r.Phase != "resetting" && r.Phase != NeedLicense &&
		(r.Phase == "installing" || r.Phase == "failed" || r.Installed != nil)
}
func PrepareInstallRetry(ctx context.Context, l Layout, db string, r *Record) (*Record, error) {
	if r != nil && !RetryableInstall(r) {
		return r, nil
	}
	if r != nil {
		i := New(l, db, r)
		if i.IsRunning(ctx) && i.portOpen(ctx) {
			if r.Bin == "" {
				return nil, fmt.Errorf("%s 已有运行中的实例，保留当前数据", db)
			}
			r.Phase, r.Installed = Ready, boolPtr(true)
			return r, i.Save()
		}
		if (i.Base() == filepath.Join(l.Data, db) || r.ResetBackup) && present(i.ResetBackup()) {
			return nil, fmt.Errorf("%s 保留有实例重建备份 %s", db, i.ResetBackup())
		}
		if err := i.remove(ctx, true, nil); err != nil {
			return nil, err
		}
	}
	scratch, _ := filepath.Glob(filepath.Join(l.Work, db+"-*"))
	for _, path := range scratch {
		if err := os.RemoveAll(path); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

type RetryOption struct{ Flag, Value string }

func InstallRetryCommand(l Layout, targets []string, flags []RetryOption, verbose, dryrun bool) string {
	words := append([]string{"install"}, targets...)
	for _, option := range flags {
		if option.Value != "" && option.Flag != "--password" {
			words = append(words, option.Flag, ShellQuote(option.Value))
		}
	}
	if dryrun {
		words = append(words, "--dry-run")
	}
	if verbose {
		words = append(words, "--verbose")
	}
	return CommandFor(l, strings.Join(words, " "))
}
