package offline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	_ "embed"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

//go:embed install.sh
var installScript string

type CreateOptions struct {
	Output, Arch, OS, Version, Mode, Edition string
	Mirror, LocalDir, CacheDir, OSPkgsDir    string
	DBs                                      []string
	WithOSPkgs                               bool
	Download                                 core.DownloadOptions
}

func Create(ctx context.Context, options CreateOptions) (Summary, error) {
	if options.Output == "" {
		return Summary{}, fmt.Errorf("缺少离线包输出路径")
	}
	if options.OSPkgsDir != "" && options.WithOSPkgs {
		return Summary{}, fmt.Errorf("--os-pkgs-dir 与 --with-os-pkgs 只能指定一个")
	}
	if options.Mode != "" {
		options.Mode = strings.ToLower(options.Mode)
	}
	host := core.Probe("")
	target, err := targetHost(host, options.Arch, options.OS)
	if err != nil {
		return Summary{}, err
	}
	if options.WithOSPkgs && (host.System != "linux" || target.Arch != host.Arch ||
		target.OS != host.OS || normalizeRelease(target.Version) != normalizeRelease(host.Version)) {
		return Summary{}, fmt.Errorf("--with-os-pkgs 需要与目标发行版、版本和架构匹配的 Linux 主机")
	}
	if options.Mirror == "" {
		options.Mirror = core.DefaultMirror
	}
	if options.CacheDir == "" {
		options.CacheDir = "/opt/cndbgo/.cache"
	}
	dbs := options.DBs
	if len(dbs) == 0 || len(dbs) == 1 && dbs[0] == "all" {
		dbs = tuner.Engines[:]
	}
	manifest, err := core.ManifestFrom(ctx, core.ManifestOptions{Mirror: options.Mirror, LocalDir: options.LocalDir, Client: options.Download.Client})
	if err != nil {
		return Summary{}, err
	}
	filtered := *manifest
	filtered.Packages = make([]core.Package, 0, len(manifest.Packages))
	for _, pkg := range manifest.Packages {
		if pkg.Published() {
			filtered.Packages = append(filtered.Packages, pkg)
		}
	}
	selected := make([]core.Package, 0, len(dbs))
	included := make([]string, 0, len(dbs))
	for _, db := range dbs {
		if slices.Contains(included, db) {
			continue
		}
		major, mode := options.Version, options.Mode
		if options.LocalDir != "" {
			savedMajor, savedMode := core.PublishedDefaults(&filtered, db, target.Arch)
			if major == "" && options.Edition == "" {
				major = savedMajor
			}
			if mode == "" {
				mode = savedMode
			}
		}
		pkg, _, err := core.SelectPackage(&filtered, db, target, core.SelectionOptions{Major: major, Mode: mode, Edition: options.Edition})
		if err != nil {
			return Summary{}, fmt.Errorf("无法选择已发布介质：%w", err)
		}
		if !strings.HasPrefix(pkg.Path, "pkgs/"+db+"/") || !publicPath(pkg.Path) {
			return Summary{}, fmt.Errorf("离线介质路径无效 %s", pkg.Path)
		}
		selected, included = append(selected, pkg), append(included, db)
	}
	filtered.Packages = selected

	output, err := filepath.Abs(options.Output)
	if err != nil {
		return Summary{}, err
	}
	format := archiveSuffix(output)
	if format == "" {
		if err := requireAbsent(output); err != nil {
			return Summary{}, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return Summary{}, err
	}
	dir, err := os.MkdirTemp(filepath.Dir(output), ".cndbgo-bundle-")
	if err != nil {
		return Summary{}, err
	}
	defer os.RemoveAll(dir)
	builder := bundleBuilder{dir: dir, options: options}
	if options.LocalDir != "" {
		builder.local, err = os.OpenRoot(options.LocalDir)
		if err != nil {
			return Summary{}, err
		}
		defer builder.local.Close()
	}
	if err := builder.addBinary(ctx, target.Arch); err != nil {
		return Summary{}, fmt.Errorf("%s：%w", binaryPath(target.Arch), err)
	}
	for _, pkg := range selected {
		if err := builder.addMedia(ctx, pkg); err != nil {
			return Summary{}, fmt.Errorf("%s：%w", pkg.Path, err)
		}
	}
	packages, err := builder.addOSPackages(ctx, target, included)
	if err != nil {
		return Summary{}, err
	}
	if err := writeJSON(filepath.Join(dir, "manifest.json"), &filtered); err != nil {
		return Summary{}, err
	}
	var defaults []string
	if options.Mode != "" {
		defaults = append(defaults, "--mode", options.Mode)
	}
	if len(selected) == 1 && options.Version != "" {
		defaults = append(defaults, "--version", core.PackageMajor(selected[0]))
	}
	if options.Edition != "" && slices.Contains(included, tuner.HighGo) {
		defaults = append(defaults, "--edition", core.HighGoEditions[core.PackageMajor(selected[slices.Index(included, tuner.HighGo)])])
	}
	script := strings.NewReplacer("@ARCH@", target.Arch, "@DATABASES@", strings.Join(included, " "),
		"@DEFAULTS@", strings.Join(defaults, " ")).Replace(installScript)
	if err := core.AtomicWrite(filepath.Join(dir, "install.sh"), []byte(script), 0o755); err != nil {
		return Summary{}, err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return Summary{}, err
	}
	targetOS := target.OS
	if target.Version != "" {
		targetOS += ":" + target.Version
	}
	bundle := Bundle{Schema: 1, CreatedAt: time.Now().UTC().Truncate(time.Second), Version: core.Version,
		Arch: target.Arch, TargetOS: targetOS, DBs: included, HasOSPkgs: packages > 0}
	files, err := scanDirectory(ctx, dir)
	if err != nil {
		return Summary{}, err
	}
	bundle.Files = make([]File, 0, len(files))
	for _, file := range files {
		bundle.Files = append(bundle.Files, file.File)
	}
	slices.SortFunc(bundle.Files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	if err := writeJSON(filepath.Join(dir, "bundle.json"), &bundle); err != nil {
		return Summary{}, err
	}
	files["bundle.json"] = scannedFile{File: File{Path: "bundle.json"}}
	summary, err := checkBundle(bundle, files)
	if err != nil {
		return Summary{}, err
	}
	if format != "" {
		return summary, writeArchive(ctx, output, format, dir)
	}
	if err := requireAbsent(output); err != nil {
		return Summary{}, err
	}
	return summary, os.Rename(dir, output)
}

func targetHost(host core.Host, arch, target string) (core.Host, error) {
	if arch == "" {
		arch = host.Arch
	}
	arch = core.NormalizeArch(strings.ToLower(arch))
	if !validArch(arch) {
		return core.Host{}, fmt.Errorf("离线包架构需为 amd64 或 arm64，收到 %s", arch)
	}
	if target == "" && host.System == "linux" {
		host.ABIUnknown = arch != host.Arch
		host.Arch = arch
		return host, nil
	}
	if target == "" {
		return core.Host{System: "linux", OS: "linux", Arch: arch, ABIUnknown: true}, nil
	}
	id, ver, ok := strings.Cut(target, ":")
	if !ok || id == "" || ver == "" {
		return core.Host{}, fmt.Errorf("目标操作系统使用 os:ver 格式")
	}
	id = strings.ToLower(id)
	if host.System == "linux" && id == host.OS && normalizeRelease(ver) == normalizeRelease(host.Version) && arch == host.Arch {
		return host, nil
	}
	return core.Host{System: "linux", OS: id, Version: ver, Arch: arch, Family: core.FamilyFor(id, ver, ""), ABIUnknown: true}, nil
}

func normalizeRelease(ver string) string { return strings.TrimPrefix(strings.ToLower(ver), "v") }

func requireAbsent(name string) error {
	if _, err := os.Lstat(name); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("输出路径已存在 %s", name)
	}
	return nil
}

type bundleBuilder struct {
	dir     string
	options CreateOptions
	local   *os.Root
}

func (b bundleBuilder) addBinary(ctx context.Context, arch string) error {
	name := binaryPath(arch)
	dst := filepath.Join(b.dir, name)
	copyPair := func(root *os.Root, source string) (bool, error) {
		f, err := regular(root, source)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		defer f.Close()
		sum, err := regular(root, source+".sha256")
		if err != nil {
			return false, err
		}
		defer sum.Close()
		digest, err := readChecksum(sum, source)
		if err != nil {
			return false, err
		}
		got, err := copyFile(ctx, dst, f, 0o755)
		if err != nil {
			return false, err
		}
		if got.SHA256 != digest {
			return false, fmt.Errorf("静态二进制 SHA256 不匹配 %s", source)
		}
		return true, writeChecksum(dst, digest)
	}
	if b.local != nil {
		if ok, err := copyPair(b.local, name); ok || err != nil {
			return err
		}
	}

	for _, candidate := range []string{filepath.Join("server", "www", name), filepath.Join(b.options.CacheDir, name),
		filepath.Join(b.options.CacheDir, path.Base(name))} {
		root, err := os.OpenRoot(filepath.Dir(candidate))
		if os.IsNotExist(err) || errors.Is(err, os.ErrPermission) {
			continue
		}
		if err != nil {
			return err
		}
		ok, err := copyPair(root, filepath.Base(candidate))
		root.Close()
		if ok || err != nil {
			return err
		}
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == arch {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		f, err := os.Open(self)
		if err != nil {
			return err
		}
		defer f.Close()
		got, err := copyFile(ctx, dst, f, 0o755)
		if err != nil {
			return err
		}
		return writeChecksum(dst, got.SHA256)
	}
	if b.local != nil {
		return fmt.Errorf("离线来源缺少 %s 及其 SHA256 文件", name)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	sum, err := fetch(ctx, b.options.Download.Client, b.options.Mirror, name+".sha256")
	if err != nil {
		return err
	}
	defer sum.Body.Close()
	if sum.StatusCode != http.StatusOK {
		return fmt.Errorf("%s.sha256 返回 HTTP %d", name, sum.StatusCode)
	}
	digest, err := readChecksum(sum.Body, name)
	if err != nil {
		return err
	}
	f, err := fetch(ctx, b.options.Download.Client, b.options.Mirror, name)
	if err != nil {
		return err
	}
	defer f.Body.Close()
	if f.StatusCode != http.StatusOK {
		return fmt.Errorf("%s 返回 HTTP %d", name, f.StatusCode)
	}
	got, err := copyFile(ctx, dst, f.Body, 0o755)
	if err != nil {
		return err
	}
	if got.SHA256 != digest {
		return fmt.Errorf("静态二进制 SHA256 不匹配 %s", name)
	}
	return writeChecksum(dst, digest)
}

func writeChecksum(dst, digest string) error {
	return core.AtomicWrite(dst+".sha256", []byte(digest+"  "+filepath.Base(dst)+"\n"), 0o644)
}

func (b bundleBuilder) addMedia(ctx context.Context, pkg core.Package) error {
	dst := filepath.Join(b.dir, filepath.FromSlash(pkg.Path))
	copyMedia := func(f *os.File) error {
		defer f.Close()
		entry, err := copyFile(ctx, dst, f, 0o644)
		if err != nil {
			return err
		}
		return matchFile(File{pkg.Path, *pkg.Size, *pkg.SHA256}, entry)
	}
	if b.local != nil {
		f, err := regular(b.local, pkg.Path)
		if err == nil {
			return copyMedia(f)
		}
		if !os.IsNotExist(err) {
			return err
		}
	}
	cache, err := os.OpenRoot(b.options.CacheDir)
	if err == nil {
		f, openErr := regular(cache, *pkg.SHA256+"/"+path.Base(pkg.Path))
		cache.Close()
		if openErr == nil {
			err = copyMedia(f)
			if err == nil || b.local != nil {
				return err
			}
			if rmErr := os.Remove(dst); rmErr != nil {
				return errors.Join(err, rmErr)
			}
		} else if !os.IsNotExist(openErr) && !errors.Is(openErr, os.ErrPermission) {
			return openErr
		}
	} else if !os.IsNotExist(err) && !errors.Is(err, os.ErrPermission) {
		return err
	}
	if b.local != nil {
		return fmt.Errorf("离线目录和缓存中均缺少介质")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	locator, err := core.MirrorURL(b.options.Mirror, pkg.Path)
	if err != nil {
		return err
	}
	if err := core.DownloadFile(ctx, locator, dst+".part", pkg, b.options.Download); err != nil {
		return err
	}
	return os.Rename(dst+".part", dst)
}

func (b bundleBuilder) addOSPackages(ctx context.Context, target core.Host, dbs []string) (int, error) {
	dst := filepath.Join(b.dir, "os-pkgs")
	source := b.options.OSPkgsDir
	if b.options.WithOSPkgs {
		family, err := bootstrap.DownloadPackages(ctx, dst, dbs)
		if err != nil {
			return 0, err
		}
		if target.Family != "" && packageExtension(family) == packageExtension(target.Family) {
			family = target.Family
		}
		return writeOSPackages(ctx, dst, family, target.Arch)
	}
	if source == "" && b.options.LocalDir != "" {
		dir := filepath.Join(b.options.LocalDir, "os-pkgs")
		if info, err := os.Lstat(dir); err == nil && info.IsDir() {
			names, err := listOSPackages(dir)
			if err != nil {
				return 0, err
			}
			if len(names) > 0 {
				source = dir
			}
		} else if err != nil && !os.IsNotExist(err) {
			return 0, err
		}
	}
	if source == "" {
		return 0, nil
	}
	return importOSPackages(ctx, source, dst, target)
}
