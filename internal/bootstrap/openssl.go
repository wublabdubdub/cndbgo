package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wublabdubdub/cndbgo"
)

const ShimRelative = ".cndbgo-compat/libkdf_shim.so"
const OpenSSLBackup = ".cndbgo-disabled-openssl"

func SystemCrypto11() string {
	for _, dir := range []string{"/lib64", "/usr/lib64", "/usr/lib/aarch64-linux-gnu", "/usr/lib/x86_64-linux-gnu",
		"/usr/lib/loongarch64-linux-gnu", "/lib/aarch64-linux-gnu", "/lib/x86_64-linux-gnu", "/usr/lib", "/lib"} {
		path := filepath.Join(dir, "libcrypto.so.1.1")
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

type OpenSSL struct {
	Runner   Runner
	Crypto11 func() string
	Tool     func(string) string
	Arch     string
}

func NewOpenSSL() OpenSSL { return OpenSSL{Run, SystemCrypto11, SystemTool, runtime.GOARCH} }

func (o OpenSSL) probe(ctx context.Context, binary, preload string, options CommandOptions) (string, error) {
	options.Log = nil
	options.Env = Environment(options.Env, map[string]string{"LD_PRELOAD": preload})
	short, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := o.Runner(short, binary, []string{"--version"}, options)
	return string(out), err
}

func safeDir(dir string, mode os.FileMode) error {
	if err := os.MkdirAll(dir, mode); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("目录包含符号链接或不是目录 %s", dir)
	}
	return nil
}

// PrepareKDF returns the tested preload path. The existing vendor library search
// path is retained so Kingbase keeps its bundled SM4 implementation.
func (o OpenSSL) PrepareKDF(ctx context.Context, app, binary string, options CommandOptions, packages *PackageManager) (string, error) {
	output, err := o.probe(ctx, binary, "", options)
	if err == nil || !strings.Contains(output, "EVP_KDF_") {
		return "", nil
	}
	shim := filepath.Join(app, ShimRelative)
	dir := filepath.Dir(shim)
	for _, path := range []string{dir, shim} {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("KDF 兼容库路径包含符号链接 %s", path)
		}
	}
	if info, err := os.Stat(shim); err == nil && info.Mode().IsRegular() && info.Mode()&0o100 != 0 {
		if _, err := o.probe(ctx, binary, shim, options); err == nil {
			return shim, nil
		}
	}
	if err := safeDir(dir, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(dir, ".build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	candidate := filepath.Join(staging, "libkdf_shim.so")
	if o.Arch == "arm64" {
		if err := os.WriteFile(candidate, []byte(cndbgo.KDFShimARM64), 0o755); err != nil {
			return "", err
		}
		// The instance account must be able to read the candidate during the probe.
		if err := os.Chmod(staging, 0o755); err != nil {
			return "", err
		}
		if err := os.Chmod(candidate, 0o755); err != nil {
			return "", err
		}
		if _, err := o.probe(ctx, binary, candidate, options); err == nil {
			note(options.Log, "已为金仓启用预编译 EVP_KDF 兼容库 %s", shim)
			return shim, os.Rename(candidate, shim)
		}
	}
	crypto := o.Crypto11()
	if crypto == "" {
		return "", fmt.Errorf("缺少系统 OpenSSL 1.1，无法修复金仓启动的 EVP_KDF 符号冲突：%s", output)
	}
	if packages != nil {
		if err := packages.EnsureCompiler(ctx, options.Log); err != nil {
			return "", err
		}
	}
	compiler := o.Tool("gcc")
	if compiler == "" {
		compiler = o.Tool("cc")
	}
	if compiler == "" {
		return "", fmt.Errorf("金仓 EVP_KDF 兼容库构建失败：缺少 gcc 或 cc")
	}
	source, version := filepath.Join(staging, "shim.c"), filepath.Join(staging, "shim.map")
	if err := os.WriteFile(source, []byte(cndbgo.KDFShimC), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(version, []byte(cndbgo.KDFShimMap), 0o644); err != nil {
		return "", err
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		return "", err
	}
	// Compile the embedded source with the system search path and libraries.
	compileOptions := CommandOptions{Log: options.Log, Env: Environment(os.Environ(), map[string]string{
		"PATH": SystemPath, "LD_LIBRARY_PATH": "", "LD_PRELOAD": "", "TMPDIR": staging,
	})}
	if err := os.Remove(candidate); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	args := []string{"-std=c99", "-O2", "-Wall", "-Wextra", "-fPIC", "-shared", "-pthread",
		fmt.Sprintf("-DSYSTEM_LIBCRYPTO=%q", crypto), "-Wl,--version-script=" + version, "-Wl,-z,defs", "-o", candidate, source, "-ldl"}
	if _, err := o.Runner(ctx, compiler, args, compileOptions); err != nil {
		return "", fmt.Errorf("金仓 EVP_KDF 兼容库构建失败：%w", err)
	}
	if err := os.Chmod(candidate, 0o755); err != nil {
		return "", err
	}
	if out, err := o.probe(ctx, binary, candidate, options); err != nil {
		return "", fmt.Errorf("金仓 EVP_KDF 兼容库探测失败：%s", out)
	}
	note(options.Log, "已为金仓启用本机编译的 EVP_KDF 兼容库 %s", shim)
	return shim, os.Rename(candidate, shim)
}

func inside(root, name string) bool {
	rel, err := filepath.Rel(root, name)
	return err == nil && filepath.IsLocal(rel)
}

// HealBundledOpenSSLConflict temporarily removes only bundled OpenSSL 1.1
// libraries inside app and rolls back every rename if the probe still fails.
func (o OpenSSL) HealBundledOpenSSLConflict(ctx context.Context, app, binary, libraryPath string, options CommandOptions) (err error) {
	output, probeErr := o.probe(ctx, binary, "", options)
	if probeErr == nil || (!strings.Contains(output, "EVP_KDF_ctrl") && !strings.Contains(output, "OPENSSL_1_1_1")) || o.Crypto11() == "" {
		return nil
	}
	root, err := filepath.EvalSymlinks(app)
	if err != nil {
		return err
	}
	bin := filepath.Dir(binary)
	paths := append(filepath.SplitList(libraryPath), filepath.Join(bin, "../lib"), filepath.Join(bin, "../lib64"),
		filepath.Join(bin, "../../lib"), filepath.Join(bin, "../../lib64"))
	type rename struct{ from, to string }
	var moved []rename
	var created []string
	defer func() {
		if err == nil {
			return
		}
		for i := len(moved) - 1; i >= 0; i-- {
			r := moved[i]
			if _, statErr := os.Lstat(r.from); !os.IsNotExist(statErr) {
				err = errors.Join(err, fmt.Errorf("无法恢复 %s，备份位于 %s", r.from, r.to))
				continue
			}
			err = errors.Join(err, os.Rename(r.to, r.from))
		}
		for _, path := range created {
			err = errors.Join(err, os.Remove(path))
		}
	}()
	seen := map[string]bool{}
	for _, path := range paths {
		if path == "" {
			continue
		}
		dir, err := filepath.EvalSymlinks(path)
		if err != nil || !inside(root, dir) || seen[dir] {
			continue
		}
		seen[dir] = true
		for _, pattern := range []string{"libcrypto.so.1.1*", "libssl.so.1.1*"} {
			files, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil {
				return err
			}
			for _, file := range files {
				info, err := os.Lstat(file)
				if err != nil || !(info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
					continue
				}
				backup := filepath.Join(dir, OpenSSLBackup)
				target := filepath.Join(backup, filepath.Base(file))
				if info, err := os.Lstat(backup); os.IsNotExist(err) {
					if err := os.Mkdir(backup, 0o755); err != nil {
						return err
					}
					created = append(created, backup)
				} else if err != nil || !info.IsDir() {
					return fmt.Errorf("OpenSSL 备份路径无效 %s", backup)
				}
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					return fmt.Errorf("OpenSSL 备份路径已被占用 %s", target)
				}
				if err := os.Rename(file, target); err != nil {
					return err
				}
				moved = append(moved, rename{file, target})
			}
		}
	}
	if len(moved) == 0 {
		return nil
	}
	if output, err := o.probe(ctx, binary, "", options); err != nil {
		return fmt.Errorf("切换后探测仍然失败，正在恢复厂商 OpenSSL 库：%s", output)
	}
	note(options.Log, "已切换至系统 OpenSSL 1.1，符号解析恢复正常。厂商库已备份至 %s。", OpenSSLBackup)
	return nil
}
