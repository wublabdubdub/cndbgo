package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

func (p *PackageManager) resolveOffline(ctx context.Context) error {
	if p.OfflineDir == "" && p.OfflineSource != nil {
		source := p.OfflineSource
		p.OfflineSource = nil
		p.OfflineDir, p.offlineErr = source(ctx)
	}
	return p.offlineErr
}

func (p *PackageManager) offline() bool { return p.OfflineDir != "" || p.NoNetwork }

func (p *PackageManager) localPackages() ([]string, error) {
	dir, err := filepath.Abs(p.OfflineDir)
	if err != nil {
		return nil, err
	}
	ext := ".rpm"
	if p.Name == "apt-get" {
		ext = ".deb"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ext && entry.Type().IsRegular() {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}
	return files, nil
}

func (p *PackageManager) installOffline(ctx context.Context, missing []string, log io.Writer) error {
	if p.OfflineDir == "" {
		note(log, "离线目录未提供系统依赖，跳过包管理器（缺少 %s）。", strings.Join(missing, "、"))
		return ctx.Err()
	}
	if p.offlineInstalled {
		return ctx.Err()
	}
	files, err := p.localPackages()
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("未找到适用于 %s 的离线系统依赖 %s", p.Name, p.OfflineDir)
	}
	fallback := []string{"rpm", "-Uvh", "--replacepkgs", "--nosignature"}
	var cmd []string
	switch p.Name {
	case "dnf":
		cmd = []string{"dnf", "--disablerepo=*", "-q", "-y", "install"}
	case "yum":
		cmd = []string{"yum", "--disablerepo=*", "-q", "-y", "localinstall"}
	case "zypper":
		cmd = []string{"zypper", "--no-refresh", "--non-interactive", "--disable-repositories", "install", "--allow-unsigned-rpm"}
		fallback = nil
	case "apt-get":
		cmd = []string{"apt-get", "-o", "Dir::Etc::sourcelist=/dev/null", "-o", "Dir::Etc::sourceparts=-",
			"-o", "APT::Get::List-Cleanup=0", "--no-download", "-y", "install"}
		fallback = []string{"dpkg", "-i"}
	default:
		return fmt.Errorf("无法使用 %s 安装离线系统依赖", p.Name)
	}
	_, err = p.run(ctx, log, append(cmd, files...)...)
	if err != nil && fallback != nil && ctx.Err() == nil {
		note(log, "%s 安装本地依赖失败，重试 %s。", p.Name, fallback[0])
		_, retryErr := p.run(ctx, log, append(fallback, files...)...)
		if retryErr == nil {
			err = nil
		} else {
			err = errors.Join(err, retryErr)
		}
	}
	if err != nil {
		return fmt.Errorf("离线系统依赖安装失败 %s：%w", p.OfflineDir, err)
	}
	p.offlineInstalled = true
	return nil
}

// DownloadPackages downloads the runtime dependency closure using the host's
// package repositories. The caller supplies a private staging directory.
func DownloadPackages(ctx context.Context, dir string, dbs []string) (string, error) {
	// Download uses the host's existing APT indexes.
	p := &PackageManager{Lookup: SystemTool, Runner: Run, updated: true}
	p.Name = DetectManager(p.Lookup)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var pkgs []string
	for _, tool := range tools {
		if p.Name == "apt-get" {
			pkgs = append(pkgs, tool.deb)
		} else {
			pkgs = append(pkgs, tool.rpm)
		}
	}
	for _, db := range dbs {
		if p.Name == "apt-get" {
			for _, pkg := range debLibs[db] {
				names := p.debNames(ctx, pkg, nil)
				if len(names) == 0 {
					return "", fmt.Errorf("APT 索引中缺少 %s，请准备软件包索引或通过 --os-pkgs-dir 导入", pkg)
				}
				pkgs = append(pkgs, names...)
			}
		} else {
			pkgs = append(pkgs, rpmLibs[db]...)
		}
		if db == "kingbase" {
			if p.Name == "apt-get" {
				pkgs = append(pkgs, "gcc", "libc6-dev")
			} else {
				pkgs = append(pkgs, "gcc", "glibc-devel")
			}
		}
	}
	slices.Sort(pkgs)
	pkgs = slices.Compact(pkgs)
	run := func(name string, args ...string) (string, error) {
		program := p.Lookup(name)
		if program == "" {
			return "", fmt.Errorf("缺少依赖下载命令 %s", name)
		}
		out, err := p.Runner(ctx, program, args, CommandOptions{Dir: dir, Env: Environment(os.Environ(), map[string]string{
			"PATH": SystemPath, "LC_ALL": "C", "DEBIAN_FRONTEND": "noninteractive",
		})})
		if err != nil {
			return "", fmt.Errorf("%s 下载或解析系统依赖失败：%w\n%s", name, err, out)
		}
		return string(out), nil
	}
	if p.Name == "apt-get" {
		return "debian", downloadDebian(dir, pkgs, run)
	}
	if p.Name != "dnf" && p.Name != "yum" {
		return "", fmt.Errorf("未找到 dnf、yum 或 apt-get，可用 --os-pkgs-dir 导入已准备的软件包")
	}
	var dnfErr error
	if p.Lookup("dnf") != "" {
		if _, dnfErr = run("dnf", append([]string{"download", "--resolve", "--alldeps", "--destdir=" + dir}, pkgs...)...); dnfErr == nil {
			return "rpm", nil
		}
	}
	if p.Lookup("yumdownloader") != "" {
		args := append([]string{"--resolve", "--destdir", dir}, pkgs...)
		_, err := run("yumdownloader", args...)
		if err == nil {
			return "rpm", nil
		}
		return "", errors.Join(dnfErr, err)
	}
	return "", errors.Join(dnfErr, fmt.Errorf("未找到 yumdownloader"))
}

var aptInstallLine = regexp.MustCompile(`(?m)^Inst ([a-z0-9][a-z0-9+.:_-]*) \(([^ \r\n)]+)`)

func downloadDebian(dir string, pkgs []string, run func(string, ...string) (string, error)) error {
	// An empty status file makes APT resolve the complete Depends and
	// Pre-Depends closure, including packages already present on the builder.
	status := filepath.Join(dir, ".apt-status")
	if err := os.WriteFile(status, nil, 0o600); err != nil {
		return err
	}
	defer os.Remove(status)
	args := append([]string{"-s", "-o", "Dir::State::status=" + status, "--no-install-recommends", "install"}, pkgs...)
	plan, err := run("apt-get", args...)
	if err != nil {
		return err
	}
	var candidates []string
	for _, row := range aptInstallLine.FindAllStringSubmatch(plan, -1) {
		candidates = append(candidates, row[1]+"="+row[2])
	}
	if len(candidates) == 0 {
		return fmt.Errorf("APT 未解析出依赖，请准备本机软件包索引或使用 --os-pkgs-dir")
	}
	for start := 0; start < len(candidates); start += 64 {
		args := append([]string{"download"}, candidates[start:min(start+64, len(candidates))]...)
		if _, err := run("apt-get", args...); err != nil {
			return err
		}
	}
	return nil
}
