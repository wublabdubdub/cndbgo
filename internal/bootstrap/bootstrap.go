// Package bootstrap provisions host tools and repairs vendor runtime dependencies.
package bootstrap

import (
	"context"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

const SystemPath = "/usr/sbin:/usr/bin:/sbin:/bin"

func SystemTool(name string) string {
	for _, dir := range filepath.SplitList(SystemPath) {
		filename := filepath.Join(dir, name)
		if info, err := os.Stat(filename); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return filename
		}
	}
	return ""
}

var tools = []struct{ name, rpm, deb, suse string }{
	{"tar", "tar", "tar", "tar"}, {"gzip", "gzip", "gzip", "gzip"}, {"bzip2", "bzip2", "bzip2", "bzip2"},
	{"xz", "xz", "xz-utils", "xz"}, {"which", "which", "debianutils", "which"},
	{"hostname", "hostname", "hostname", "hostname"}, {"ps", "procps-ng", "procps", "procps"},
	{"sysctl", "procps-ng", "procps", "procps"}, {"openssl", "openssl", "openssl", "openssl"},
}

var rpmLibs = map[string][]string{
	tuner.DM8:      {"libstdc++", "libaio"},
	tuner.Kingbase: {"libstdc++", "zlib", "libuuid", "krb5-libs", "ncurses-libs", "xz-libs", "pcre2"},
	tuner.Vastbase: {"libicu", "libxslt", "tcl", "libaio", "readline", "bzip2", "libatomic"},
	tuner.HighGo:   {"openssl", "libstdc++", "libaio", "readline", "zlib", "libicu", "libxslt"},
}
var debLibs = map[string][]string{
	tuner.DM8:      {"libstdc++6", "libaio1"},
	tuner.Kingbase: {"libstdc++6", "zlib1g", "libuuid1", "libkrb5-3", "libgssapi-krb5-2", "libtinfo6", "liblzma5", "libpcre2-8-0"},
	tuner.Vastbase: {"libxslt1.1", "tcl", "bzip2", "libatomic1", "libaio1", "libreadline8", "libicu"},
	tuner.HighGo:   {"openssl", "libstdc++6", "libaio1", "libreadline8", "zlib1g", "libicu", "libxslt1.1"},
}
var suseLibs = map[string][]string{
	"libstdc++": {"libstdc++6"}, "libaio": {"libaio1"}, "zlib": {"libz1"},
	"libuuid": {"libuuid1"}, "krb5-libs": {"libkrb5-3", "libgssapi_krb5-2"}, "ncurses-libs": {"libncurses6"},
	"xz-libs": {"liblzma5"}, "pcre2": {"libpcre2-8-0"}, "libicu": {"libicu"}, "libxslt": {"libxslt1"},
	"readline": {"libreadline8"}, "libatomic": {"libatomic1"},
}
var sonames = map[string]string{
	"libstdc++.so.6": "libstdc++6", "libgcc_s.so.1": "libgcc-s1", "libaio.so.1": "libaio1", "libaio.so.1t64": "libaio1t64",
	"libz.so.1": "zlib1g", "libuuid.so.1": "libuuid1", "libnsl.so.1": "libc6", "libnsl.so.2": "libnsl2", "libcrypt.so.1": "libcrypt1",
	"libkrb5.so.3": "libkrb5-3", "libgssapi_krb5.so.2": "libgssapi-krb5-2", "libk5crypto.so.3": "libk5crypto3", "libkrb5support.so.0": "libkrb5support0",
	"libncurses.so.5": "libncurses5", "libncursesw.so.5": "libncursesw5", "libtinfo.so.5": "libtinfo5",
	"libncurses.so.6": "libncurses6", "libncursesw.so.6": "libncursesw6", "libtinfo.so.6": "libtinfo6",
	"libreadline.so.8": "libreadline8", "libreadline.so.7": "libreadline7", "liblzma.so.5": "liblzma5",
	"libpcre2-8.so.0": "libpcre2-8-0", "libpcre.so.3": "libpcre3", "libxslt.so.1": "libxslt1.1", "libexslt.so.0": "libxslt1.1",
	"libxml2.so.2": "libxml2", "libatomic.so.1": "libatomic1", "libbz2.so.1.0": "libbz2-1.0", "libtcl8.6.so": "libtcl8.6",
	"libssl.so.1.1": "libssl1.1", "libcrypto.so.1.1": "libssl1.1", "libssl.so.3": "libssl3", "libcrypto.so.3": "libssl3",
}
var initializers = map[string][]string{tuner.DM8: {"dminit"}, tuner.Kingbase: {"initdb", "sys_ctl"},
	tuner.Vastbase: {"vb_initdb", "vb_ctl"}, tuner.HighGo: {"initdb", "pg_ctl"}}
var missingLibrary = regexp.MustCompile(`(?m)^\s*([A-Za-z0-9_][A-Za-z0-9_.+-]*\.so(?:\.[A-Za-z0-9_.+-]+)?)\s+=>\s+not found[ \t\r]*$`)
var icuSoname = regexp.MustCompile(`^libicu(?:data|i18n|io|tu|uc)\.so\.(\d+)$`)
var installedICU = regexp.MustCompile(`(?m)^installed (libicu\d+)$`)
var availableICU = regexp.MustCompile(`(?m)^(libicu\d+)\s+-`)

type CommandOptions struct {
	Dir       string
	Env       []string
	Stdin     io.Reader
	Log       io.Writer
	Configure func(*exec.Cmd)
}

type Runner func(context.Context, string, []string, CommandOptions) ([]byte, error)

func Run(ctx context.Context, name string, args []string, options CommandOptions) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir, command.Env, command.Stdin = options.Dir, options.Env, options.Stdin
	if options.Configure != nil {
		options.Configure(command)
	}
	if options.Log != nil {
		command.Stdout, command.Stderr = options.Log, options.Log
		return nil, command.Run()
	}
	return command.CombinedOutput()
}

func Environment(base []string, overrides map[string]string) []string {
	values := make([]string, 0, len(base)+len(overrides))
	for _, field := range base {
		key, _, _ := strings.Cut(field, "=")
		if _, exists := overrides[key]; !exists {
			values = append(values, field)
		}
	}
	for key, value := range overrides {
		values = append(values, key+"="+value)
	}
	return values
}

type PackageManager struct {
	Active        bool
	Name          string
	Lookup        func(string) string
	Runner        Runner
	APTLists      string
	OfflineDir    string
	NoNetwork     bool
	OfflineSource func(context.Context) (string, error)

	updated          bool
	offlineInstalled bool
	offlineErr       error
}

func DetectManager(lookup func(string) string) string {
	for _, name := range []string{"dnf", "yum", "apt-get", "zypper"} {
		if lookup(name) != "" {
			return name
		}
	}
	return ""
}

func NewPackageManager(production bool) *PackageManager {
	p := &PackageManager{Active: production && runtime.GOOS == "linux" && os.Geteuid() == 0, Lookup: SystemTool, Runner: Run, APTLists: "/var/lib/apt/lists"}
	if p.Active {
		p.Name = DetectManager(p.Lookup)
	}
	return p
}

func (p *PackageManager) run(ctx context.Context, log io.Writer, args ...string) (string, error) {
	path := p.Lookup(args[0])
	if path == "" {
		return "", fmt.Errorf("缺少宿主命令 %s", args[0])
	}
	out, err := p.Runner(ctx, path, args[1:], CommandOptions{Log: log, Env: Environment(os.Environ(), map[string]string{
		"PATH": SystemPath, "LC_ALL": "C", "DEBIAN_FRONTEND": "noninteractive", "LD_PRELOAD": "", "LD_LIBRARY_PATH": "",
	})})
	return string(out), err
}

func (p *PackageManager) installed(ctx context.Context, pkg string) bool {
	if p.Name == "apt-get" {
		data, err := p.run(ctx, nil, "dpkg-query", "-W", "-f=${db:Status-Status}", pkg)
		return err == nil && data == "installed"
	}
	args := []string{"rpm", "-q"}
	if strings.HasSuffix(pkg, "()(64bit)") {
		args = append(args, "--whatprovides")
	}
	_, err := p.run(ctx, nil, append(args, pkg)...)
	return err == nil
}

func (p *PackageManager) aptUpdate(ctx context.Context, log io.Writer) {
	p.updated = true
	_, _ = p.run(ctx, log, "apt-get", "-q", "update")
}

func (p *PackageManager) aptPrepare(ctx context.Context, log io.Writer) {
	if p.updated {
		return
	}
	list, _ := filepath.Glob(filepath.Join(p.APTLists, "*_Packages*"))
	for _, file := range list {
		if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return
		}
	}
	p.aptUpdate(ctx, log)
}

func (p *PackageManager) aptQuery(ctx context.Context, log io.Writer, args ...string) string {
	if p.resolveOffline(ctx) != nil || p.offline() {
		return ""
	}
	p.aptPrepare(ctx, log)
	query := append([]string{"apt-cache"}, args...)
	out, err := p.run(ctx, nil, query...)
	if (err != nil || strings.TrimSpace(out) == "") && !p.updated {
		p.aptUpdate(ctx, log)
		out, err = p.run(ctx, nil, query...)
	}
	if err != nil {
		return ""
	}
	return out
}

func note(log io.Writer, format string, args ...any) {
	if log != nil {
		fmt.Fprintf(log, "[cndbgo] "+format+"\n", args...)
	}
}

func (p *PackageManager) debNames(ctx context.Context, pkg string, log io.Writer) []string {
	switch pkg {
	case "libaio1", "libreadline8", "libssl3":
		alternate := pkg + "t64"
		for _, name := range []string{pkg, alternate} {
			if p.installed(ctx, name) {
				return []string{name}
			}
		}
		if p.aptQuery(ctx, log, "show", alternate) != "" {
			return []string{alternate}
		}
	case "libicu":
		out, _ := p.run(ctx, nil, "dpkg-query", "-W", "-f=${db:Status-Status} ${Package}\n", "libicu[0-9]*")
		names := installedICU.FindAllStringSubmatch(out, -1)
		if len(names) == 0 {
			names = availableICU.FindAllStringSubmatch(p.aptQuery(ctx, log, "search", "--names-only", `^libicu[0-9]+$`), -1)
		}
		number, best := -1, ""
		for _, name := range names {
			n, err := strconv.Atoi(strings.TrimPrefix(name[1], "libicu"))
			if err == nil && n > number {
				number, best = n, name[1]
			}
		}
		if best != "" {
			return []string{best}
		}
		if p.offline() {
			// The offline transaction supplies the concrete distribution package.
			return []string{pkg}
		}
		note(log, "未找到可用的 libicu 运行库软件包")
		return nil
	}
	return []string{pkg}
}

func (p *PackageManager) Ensure(ctx context.Context, pkgs []string, log io.Writer) error {
	if p.offlineErr != nil {
		return p.offlineErr
	}
	if p.Name == "" {
		return nil
	}
	seen := map[string]bool{}
	var missing []string
	for _, pkg := range pkgs {
		if !seen[pkg] && !p.installed(ctx, pkg) {
			missing = append(missing, pkg)
		}
		seen[pkg] = true
	}
	if len(missing) == 0 {
		return nil
	}
	if err := p.resolveOffline(ctx); err != nil {
		return err
	}
	if p.offline() {
		return p.installOffline(ctx, missing, log)
	}
	cmd := []string{p.Name, "-q", "-y", "install"}
	switch p.Name {
	case "apt-get":
		p.aptPrepare(ctx, log)
		cmd = []string{p.Name, "-q", "-y", "--no-install-recommends", "install"}
	case "dnf":
		cmd = []string{p.Name, "-q", "-y", "--setopt=install_weak_deps=False", "install"}
	case "zypper":
		cmd = []string{p.Name, "--non-interactive", "install", "-y"}
	}
	if _, err := p.run(ctx, log, append(slices.Clone(cmd), missing...)...); err == nil {
		return nil
	}
	if p.Name == "apt-get" && !p.updated {
		p.aptUpdate(ctx, log)
		if _, err := p.run(ctx, log, append(slices.Clone(cmd), missing...)...); err == nil {
			return nil
		}
	}
	for _, pkg := range missing {
		if !p.installed(ctx, pkg) {
			if _, err := p.run(ctx, log, append(slices.Clone(cmd), pkg)...); err != nil {
				note(log, "依赖包 %s 暂未安装，继续检查其余依赖。", pkg)
			}
		}
	}
	return nil
}

func (p *PackageManager) PrepareTools(ctx context.Context, log io.Writer) error {
	if p.Name == "" {
		return nil
	}
	var pkgs []string
	for _, tool := range tools {
		if p.Lookup(tool.name) != "" {
			continue
		}
		switch p.Name {
		case "apt-get":
			pkgs = append(pkgs, tool.deb)
		case "zypper":
			pkgs = append(pkgs, tool.suse)
		default:
			pkgs = append(pkgs, tool.rpm)
		}
	}
	return p.Ensure(ctx, pkgs, log)
}

func (p *PackageManager) PrepareEngine(ctx context.Context, db string, log io.Writer) error {
	var pkgs []string
	switch p.Name {
	case "apt-get":
		for _, pkg := range debLibs[db] {
			pkgs = append(pkgs, p.debNames(ctx, pkg, log)...)
		}
	case "zypper":
		for _, pkg := range rpmLibs[db] {
			if names, ok := suseLibs[pkg]; ok {
				pkgs = append(pkgs, names...)
			} else {
				pkgs = append(pkgs, pkg)
			}
		}
	default:
		pkgs = rpmLibs[db]
	}
	return p.Ensure(ctx, pkgs, log)
}

func MissingSONAMEs(output string) []string {
	var libraries []string
	for _, match := range missingLibrary.FindAllStringSubmatch(output, -1) {
		libraries = append(libraries, match[1])
	}
	slices.Sort(libraries)
	return slices.Compact(libraries)
}

func (p *PackageManager) RepairLibraries(ctx context.Context, db, bin, server, client string, options CommandOptions) error {
	ldd := p.Lookup("ldd")
	if p.Name == "" || ldd == "" {
		return nil
	}
	missing := map[string]bool{}
	probe := options
	probe.Log = nil
	probe.Env = Environment(options.Env, map[string]string{"PATH": SystemPath, "LC_ALL": "C"})
	for _, name := range append(slices.Clone(initializers[db]), server, client) {
		filename := filepath.Join(bin, name)
		binary, err := elf.Open(filename)
		if err != nil {
			continue
		}
		binary.Close()
		short, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err := p.Runner(short, ldd, []string{filename}, probe)
		cancel()
		if err != nil {
			note(options.Log, "ldd 检查 %s 失败：%v", name, err)
		}
		for _, lib := range MissingSONAMEs(string(out)) {
			missing[lib] = true
		}
	}
	var pkgs, libs []string
	for key := range missing {
		libs = append(libs, key)
	}
	slices.Sort(libs)
	for _, lib := range libs {
		if p.Name != "apt-get" {
			pkgs = append(pkgs, lib+"()(64bit)")
			continue
		}
		pkg := sonames[lib]
		if match := icuSoname.FindStringSubmatch(lib); pkg == "" && len(match) > 1 {
			pkg = "libicu" + match[1]
		}
		if pkg == "" {
			note(options.Log, "缺少动态库 %s，当前没有对应的 DEB 包名。", lib)
			continue
		}
		pkgs = append(pkgs, p.debNames(ctx, pkg, options.Log)...)
	}
	if err := p.Ensure(ctx, pkgs, options.Log); err != nil {
		return err
	}
	if p.Name == "apt-get" && missing["libaio.so.1"] {
		list, _ := p.run(ctx, nil, "dpkg-query", "-L", "libaio1t64")
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64", "loong64": "loongarch64"}[runtime.GOARCH]
		if arch == "" {
			return nil
		}
		for _, prefix := range []string{"/usr/lib", "/lib"} {
			file := filepath.Join(prefix, arch+"-linux-gnu", "libaio.so.1t64")
			if !slices.Contains(strings.Fields(list), file) {
				continue
			}
			dir := filepath.Join(filepath.Dir(bin), "lib")
			if err := LinkLibAIO(dir, file); err != nil {
				note(options.Log, "无法设置实例 libaio 兼容名称：%v", err)
			}
			break
		}
	}
	return nil
}

func LinkLibAIO(dir, target string) error {
	if info, err := os.Stat(target); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("libaio 运行库不存在 %s", target)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(target), "libaio.so.1")); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("实例库目录无效 %s", dir)
	}
	dst := filepath.Join(dir, "libaio.so.1")
	if _, err := os.Lstat(dst); err == nil {
		return nil
	}
	return os.Symlink(target, dst)
}

func (p *PackageManager) EnsureCompiler(ctx context.Context, log io.Writer) error {
	if p.Name != "" && p.Lookup("gcc") == "" && p.Lookup("cc") == "" {
		headers := "glibc-devel"
		if p.Name == "apt-get" {
			headers = "libc6-dev"
		}
		return p.Ensure(ctx, []string{"gcc", headers}, log)
	}
	return nil
}
