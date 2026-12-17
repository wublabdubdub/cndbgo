package offline

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/core"
)

const osManifestPath = "os-pkgs/manifest.json"

type osPackage struct {
	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type osPackages struct {
	Schema   int         `json:"schema"`
	OSFamily string      `json:"os_family"`
	Arch     string      `json:"arch"`
	Packages []osPackage `json:"packages"`
}

func packageExtension(family string) string {
	if family == "debian" {
		return ".deb"
	}
	return ".rpm"
}

func compatibleFamily(want, have string) bool {
	return want == "" || want == have || (have == "rpm" && packageExtension(want) == ".rpm")
}

func decodeOSPackages(data []byte) (osPackages, error) {
	var m osPackages
	err := json.Unmarshal(data, &m)
	if err != nil {
		return m, err
	}
	if m.Schema != 1 || !validArch(m.Arch) || m.OSFamily == "" || len(m.Packages) == 0 {
		return m, fmt.Errorf("系统依赖清单版本、发行版族、架构或软件包列表无效")
	}
	ext := packageExtension(m.OSFamily)
	seen := map[string]bool{}
	for _, pkg := range m.Packages {
		if !publicPath(pkg.File) || path.Base(pkg.File) != pkg.File || !strings.HasSuffix(pkg.File, ext) ||
			pkg.Size <= 0 || !digestPattern.MatchString(pkg.SHA256) || seen[pkg.File] {
			return m, fmt.Errorf("系统依赖清单条目无效 %q", pkg.File)
		}
		seen[pkg.File] = true
	}
	return m, nil
}

func readOSPackages(root *os.Root) (osPackages, error) {
	f, err := regular(root, "manifest.json")
	if err != nil {
		return osPackages{}, err
	}
	defer f.Close()
	data, err := readMetadata(f, metadataLimit)
	if err != nil {
		return osPackages{}, err
	}
	return decodeOSPackages(data)
}

func listOSPackages(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if filepath.Ext(name) != ".rpm" && filepath.Ext(name) != ".deb" {
			continue
		}
		if !entry.Type().IsRegular() || !publicPath(name) {
			return nil, fmt.Errorf("系统依赖路径无效 %s", filepath.Join(dir, name))
		}
		names = append(names, name)
	}
	return names, nil
}

// LocalOSDir verifies the optional OS package manifest without contacting a repository.
func LocalOSDir(ctx context.Context, local string, host core.Host) (string, error) {
	dir := filepath.Join(local, "os-pkgs")
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("系统依赖路径不是目录 %s", dir)
	}
	names, err := listOSPackages(dir)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	m, err := readOSPackages(root)
	if os.IsNotExist(err) {
		if len(names) == 0 {
			return "", nil
		}
		return dir, nil
	}
	if err != nil {
		return "", fmt.Errorf("%s：%w", filepath.Join(dir, "manifest.json"), err)
	}
	if host.System == "linux" && (m.Arch != host.Arch || !compatibleFamily(host.Family, m.OSFamily)) {
		return "", fmt.Errorf("%s 的架构或发行版族与当前 Linux 不匹配", filepath.Join(dir, "manifest.json"))
	}
	if err := verifyOSFiles(ctx, root, names, m); err != nil {
		return "", err
	}
	return dir, nil
}

func verifyOSFiles(ctx context.Context, root *os.Root, names []string, m osPackages) error {
	for _, pkg := range m.Packages {
		f, err := regular(root, pkg.File)
		if err != nil {
			return fmt.Errorf("系统依赖 %s：%w", pkg.File, err)
		}
		entry, err := hashFile(ctx, pkg.File, f)
		f.Close()
		if err != nil {
			return err
		}
		if err := matchFile(File{pkg.File, pkg.Size, pkg.SHA256}, entry); err != nil {
			return err
		}
	}
	if len(names) != len(m.Packages) {
		for _, name := range names {
			if !slices.ContainsFunc(m.Packages, func(pkg osPackage) bool { return pkg.File == name }) {
				return fmt.Errorf("系统依赖清单未登记文件 %s", name)
			}
		}
	}
	return nil
}

func importOSPackages(ctx context.Context, source, dst string, target core.Host) (int, error) {
	source, err := filepath.Abs(source)
	if err != nil {
		return 0, err
	}
	names, err := listOSPackages(source)
	if err != nil {
		return 0, err
	}
	if len(names) == 0 {
		return 0, fmt.Errorf("系统依赖目录中没有 .rpm 或 .deb 文件 %s", source)
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	m, err := readOSPackages(root)
	family := target.Family
	expected := map[string]osPackage{}
	switch {
	case err == nil:
		if m.Arch != target.Arch || !compatibleFamily(family, m.OSFamily) {
			return 0, fmt.Errorf("%s 的系统依赖架构或发行版族与目标不符", source)
		}
		family = m.OSFamily
		for _, pkg := range m.Packages {
			expected[pkg.File] = pkg
		}
	case !os.IsNotExist(err):
		return 0, fmt.Errorf("%s：%w", filepath.Join(source, "manifest.json"), err)
	}
	if family == "" {
		family = "rpm"
		if filepath.Ext(names[0]) == ".deb" {
			family = "debian"
		}
	}
	out := osPackages{Schema: 1, OSFamily: family, Arch: target.Arch}
	for _, name := range names {
		if filepath.Ext(name) != packageExtension(family) {
			return 0, fmt.Errorf("系统依赖格式与目标发行版族 %s 不符 %s", family, name)
		}
		f, err := regular(root, name)
		if err != nil {
			return 0, err
		}
		entry, err := copyFile(ctx, filepath.Join(dst, name), f, 0o644)
		f.Close()
		if err != nil {
			return 0, err
		}
		if entry.Size == 0 {
			return 0, fmt.Errorf("系统依赖为空 %s", name)
		}
		if m.Schema == 1 {
			want, ok := expected[name]
			if !ok {
				return 0, fmt.Errorf("系统依赖清单未登记文件 %s", name)
			}
			if err := matchFile(File{name, want.Size, want.SHA256}, entry); err != nil {
				return 0, err
			}
			delete(expected, name)
		}
		out.Packages = append(out.Packages, osPackage{name, entry.Size, entry.SHA256})
	}
	for name := range expected {
		return 0, fmt.Errorf("系统依赖目录缺少文件 %s", name)
	}
	return len(out.Packages), writeJSON(filepath.Join(dst, "manifest.json"), out)
}

func writeOSPackages(ctx context.Context, dir, family, arch string) (int, error) {
	names, err := listOSPackages(dir)
	if err != nil {
		return 0, err
	}
	if len(names) == 0 {
		return 0, fmt.Errorf("未下载任何系统依赖 %s", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	m := osPackages{Schema: 1, OSFamily: family, Arch: arch}
	for _, name := range names {
		f, err := regular(root, name)
		if err != nil {
			return 0, err
		}
		entry, err := hashFile(ctx, name, f)
		f.Close()
		if err != nil {
			return 0, err
		}
		if filepath.Ext(name) != packageExtension(family) || entry.Size == 0 {
			return 0, fmt.Errorf("系统依赖文件无效 %s", name)
		}
		if err := os.Chmod(filepath.Join(dir, name), 0o644); err != nil {
			return 0, err
		}
		m.Packages = append(m.Packages, osPackage{name, entry.Size, entry.SHA256})
	}
	return len(m.Packages), writeJSON(filepath.Join(dir, "manifest.json"), m)
}

// MirrorOSDir probes the repository when a dependency is needed. An unavailable
// manifest leaves the normal package-manager path available.
func MirrorOSDir(ctx context.Context, mirror, cache string, host core.Host, download core.DownloadOptions) (string, error) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	response, err := fetch(probe, download.Client, mirror, osManifestPath)
	if err != nil {
		return "", ctx.Err()
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", nil
	}
	data, err := readMetadata(response.Body, metadataLimit)
	if err != nil {
		if probe.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%s：%w", osManifestPath, err)
	}
	m, err := decodeOSPackages(data)
	if err != nil {
		return "", fmt.Errorf("%s：%w", osManifestPath, err)
	}
	if host.Arch != m.Arch || !compatibleFamily(host.Family, m.OSFamily) {
		return "", fmt.Errorf("%s 的架构或发行版族与当前 Linux 不匹配", osManifestPath)
	}
	parent := filepath.Join(cache, "os-pkgs")
	dir := filepath.Join(parent, fmt.Sprintf("%x", sha256.Sum256(data)))
	verify := func() error {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		names, err := listOSPackages(dir)
		if err != nil {
			return err
		}
		return verifyOSFiles(ctx, root, names, m)
	}
	if err := verify(); err == nil {
		return dir, nil
	} else if _, statErr := os.Lstat(dir); !os.IsNotExist(statErr) {
		return "", fmt.Errorf("系统依赖缓存 %s：%w", dir, err)
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	// The installation transaction serializes cache writes. A private stage
	// also allows other callers to observe only complete repositories.
	stage, err := os.MkdirTemp(parent, ".fetch-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	for _, pkg := range m.Packages {
		locator, err := core.MirrorURL(mirror, "os-pkgs/"+pkg.File)
		if err != nil {
			return "", err
		}
		filename := filepath.Join(stage, pkg.File)
		if err := core.DownloadFile(ctx, locator, filename+".part", core.Package{Path: pkg.File, Size: &pkg.Size, SHA256: &pkg.SHA256}, download); err != nil {
			return "", fmt.Errorf("系统依赖 %s：%w", pkg.File, err)
		}
		if err := os.Rename(filename+".part", filename); err != nil {
			return "", err
		}
	}
	if err := core.AtomicWrite(filepath.Join(stage, "manifest.json"), data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(stage, dir); err != nil {
		if check := verify(); check != nil {
			return "", err
		}
	}
	return dir, nil
}
