package offline

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/core"
)

type scannedFile struct {
	File
	data []byte
}

func Verify(ctx context.Context, filename string) (Summary, error) {
	info, err := os.Stat(filename)
	if err != nil {
		return Summary{}, err
	}
	var files map[string]scannedFile
	switch {
	case info.IsDir():
		files, err = scanDirectory(ctx, filename)
	case info.Mode().IsRegular() && archiveSuffix(filename) != "":
		files, err = readArchive(ctx, filename)
	default:
		return Summary{}, fmt.Errorf("请输入离线目录或 .tar、.tar.gz、.tgz 归档")
	}
	if err != nil {
		return Summary{}, err
	}
	var bundle Bundle
	if err := json.Unmarshal(files["bundle.json"].data, &bundle); err != nil {
		return Summary{}, fmt.Errorf("bundle.json 缺失或无效：%w", err)
	}
	return checkBundle(bundle, files)
}

func scanFile(ctx context.Context, name string, r io.Reader) (scannedFile, error) {
	var data []byte
	limit := metadataLimit
	switch {
	case name == "manifest.json":
		limit = core.ManifestLimit
	case strings.HasPrefix(name, "dist/") && strings.HasSuffix(name, ".sha256"):
		limit = 4096
	case name != "bundle.json" && name != "os-pkgs/manifest.json":
		limit = 0
	}
	if limit != 0 {
		var err error
		data, err = readMetadata(r, int64(limit))
		if err != nil {
			return scannedFile{}, err
		}
		r = bytes.NewReader(data)
	}
	file, err := hashFile(ctx, name, r)
	return scannedFile{file, data}, err
}

func scanDirectory(ctx context.Context, dir string) (map[string]scannedFile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := map[string]scannedFile{}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if !safePath(name) {
			return fmt.Errorf("离线包路径无效 %s", name)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("离线包包含非普通文件 %s", name)
		}
		f, err := regular(root, name)
		if err != nil {
			return err
		}
		defer f.Close()
		file, err := scanFile(ctx, name, f)
		if err != nil {
			return fmt.Errorf("%s：%w", name, err)
		}
		files[name] = file
		return nil
	})
	return files, err
}

func matchFile(want, got File) error {
	if want.Size != got.Size {
		return fmt.Errorf("%s 大小不匹配（应为 %d，实际 %d）", want.Path, want.Size, got.Size)
	}
	if want.SHA256 != got.SHA256 {
		return fmt.Errorf("%s SHA256 不匹配", want.Path)
	}
	return nil
}

func checkBundle(bundle Bundle, files map[string]scannedFile) (Summary, error) {
	if bundle.Schema != 1 || !validArch(bundle.Arch) || bundle.CreatedAt.IsZero() || bundle.Version == "" || len(bundle.DBs) == 0 {
		return Summary{}, fmt.Errorf("bundle.json 版本、架构、时间、工具版本或数据库列表无效")
	}
	summary := Summary{Bundle: bundle}
	entries := make(map[string]File, len(bundle.Files))
	last := ""
	for _, entry := range bundle.Files {
		if !safePath(entry.Path) || entry.Path == "bundle.json" || entry.Path <= last || entry.Size < 0 ||
			!digestPattern.MatchString(entry.SHA256) || entry.Size > math.MaxInt64-summary.Size {
			return Summary{}, fmt.Errorf("bundle.json 路径顺序、大小或 SHA256 无效 %s", entry.Path)
		}
		last = entry.Path
		actual, ok := files[entry.Path]
		if !ok {
			return Summary{}, fmt.Errorf("离线包缺少文件 %s", entry.Path)
		}
		if err := matchFile(entry, actual.File); err != nil {
			return Summary{}, err
		}
		entries[entry.Path] = entry
		summary.Size += entry.Size
	}
	for name := range files {
		if _, known := entries[name]; name != "bundle.json" && !known {
			return Summary{}, fmt.Errorf("bundle.json 未登记文件 %s", name)
		}
	}
	if _, ok := entries["install.sh"]; !ok {
		return Summary{}, fmt.Errorf("离线包缺少 install.sh")
	}
	manifest, err := core.DecodeManifest(files["manifest.json"].data)
	if err != nil {
		return Summary{}, fmt.Errorf("manifest.json 缺失或无效：%w", err)
	}
	dbs := map[string]bool{}
	for _, pkg := range manifest.Packages {
		entry, ok := entries[pkg.Path]
		if !ok || !pkg.Published() || pkg.Arch != bundle.Arch || !publicPath(pkg.Path) ||
			!strings.HasPrefix(pkg.Path, "pkgs/"+pkg.Engine+"/") {
			return Summary{}, fmt.Errorf("manifest.json 介质记录与离线包不符 %s", pkg.Path)
		}
		if err := matchFile(File{pkg.Path, *pkg.Size, *pkg.SHA256}, entry); err != nil {
			return Summary{}, fmt.Errorf("manifest.json：%w", err)
		}
		dbs[pkg.Engine] = true
	}
	if len(dbs) != len(bundle.DBs) {
		return Summary{}, fmt.Errorf("manifest.json 与 bundle.json 的数据库列表不一致")
	}
	for _, db := range bundle.DBs {
		if !dbs[db] {
			return Summary{}, fmt.Errorf("bundle.json 数据库重复或缺少介质 %s", db)
		}
		delete(dbs, db)
	}
	name := binaryPath(bundle.Arch)
	digest, err := readChecksum(bytes.NewReader(files[name+".sha256"].data), name)
	if err != nil {
		return Summary{}, err
	}
	if entries[name].SHA256 != digest {
		return Summary{}, fmt.Errorf("%s 与 .sha256 校验文件不一致", name)
	}
	osCheck, hasOS := files[osManifestPath]
	if hasOS != bundle.HasOSPkgs {
		return Summary{}, fmt.Errorf("%s 与 bundle.json 的 has_os_pkgs 不一致", osManifestPath)
	}
	var osFiles map[string]bool
	if hasOS {
		packages, err := decodeOSPackages(osCheck.data)
		if err != nil {
			return Summary{}, fmt.Errorf("%s：%w", osManifestPath, err)
		}
		if packages.Arch != bundle.Arch {
			return Summary{}, fmt.Errorf("%s 架构与 bundle.json 不一致", osManifestPath)
		}
		osFiles = map[string]bool{osManifestPath: true}
		for _, pkg := range packages.Packages {
			name := "os-pkgs/" + pkg.File
			osFiles[name] = true
			if _, found := entries[name]; !found {
				return Summary{}, fmt.Errorf("%s 缺少软件包 %s", osManifestPath, name)
			}
			if err := matchFile(File{name, pkg.Size, pkg.SHA256}, entries[name]); err != nil {
				return Summary{}, fmt.Errorf("%s：%w", osManifestPath, err)
			}
		}
		summary.OSPackages = len(packages.Packages)
	}
	for name := range entries {
		if strings.HasPrefix(name, "os-pkgs/") && !osFiles[name] {
			return Summary{}, fmt.Errorf("%s 未登记文件 %s", osManifestPath, name)
		}
	}
	return summary, nil
}

func readArchive(ctx context.Context, filename string) (map[string]scannedFile, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = cancelReader{ctx, f}
	if archiveSuffix(filename) != ".tar" {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	}
	reader := tar.NewReader(r)
	entries := map[string]bool{}
	files := map[string]scannedFile{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		name := header.Name
		dir := header.Typeflag == tar.TypeDir
		if dir {
			name = strings.TrimSuffix(name, "/")
		}
		name = strings.TrimPrefix(name, "./")
		if dir && name == "." {
			if entries["."] {
				return nil, fmt.Errorf("归档条目重复 %s", header.Name)
			}
			entries["."] = true
			continue
		}
		if !safePath(name) {
			return nil, fmt.Errorf("归档包含不安全路径 %q", header.Name)
		}
		if _, exists := entries[name]; exists {
			return nil, fmt.Errorf("归档条目重复 %s", name)
		}
		entries[name] = dir
		if dir {
			continue
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return nil, fmt.Errorf("归档包含非普通文件 %s", name)
		}
		// The metadata allowed at the archive root may also follow one directory prefix.
		metadataName := name
		if !archiveRootPath(name) {
			_, metadataName, _ = strings.Cut(name, "/")
		}
		file, err := scanFile(ctx, metadataName, reader)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", name, err)
		}
		file.Path = name
		files[name] = file
	}
	// Drain the gzip trailer and reject additional archive contents.
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if slices.ContainsFunc(buf[:n], func(b byte) bool { return b != 0 }) {
			return nil, fmt.Errorf("tar 结束标记后存在额外数据")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	for name := range entries {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if dir, exists := entries[parent]; exists && !dir {
				return nil, fmt.Errorf("归档路径与文件冲突 %s", name)
			}
		}
	}
	if _, flat := files["bundle.json"]; flat {
		return files, nil
	}
	prefix := ""
	for name := range files {
		if first, rest, ok := strings.Cut(name, "/"); ok && rest == "bundle.json" {
			if prefix != "" {
				return nil, fmt.Errorf("归档包含多个 bundle.json")
			}
			prefix = first + "/"
		}
	}
	if prefix == "" {
		return nil, fmt.Errorf("归档缺少 bundle.json")
	}
	trimmed := make(map[string]scannedFile, len(files))
	for name := range entries {
		if name == "." {
			continue
		}
		if name == strings.TrimSuffix(prefix, "/") && entries[name] {
			continue
		}
		relative, ok := strings.CutPrefix(name, prefix)
		if !ok {
			return nil, fmt.Errorf("归档条目不在唯一顶层目录内 %s", name)
		}
		if file, exists := files[name]; exists {
			file.Path = relative
			trimmed[relative] = file
		}
	}
	return trimmed, nil
}

// Recognize metadata at either depth without reserving any top-level directory name.
func archiveRootPath(name string) bool {
	return name == "bundle.json" || name == "manifest.json" || name == osManifestPath ||
		(path.Dir(name) == "dist" && strings.HasSuffix(name, ".sha256"))
}
