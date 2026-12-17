// Package offline creates and verifies portable repositories and serves them over HTTP.
package offline

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"golang.org/x/sys/unix"
)

const metadataLimit = 8 * core.MiB

var digestPattern = regexp.MustCompile("^[a-f0-9]{64}$")

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type Bundle struct {
	Schema    int       `json:"schema"`
	CreatedAt time.Time `json:"created_at"`
	Version   string    `json:"tool_version"`
	Arch      string    `json:"arch"`
	TargetOS  string    `json:"target_os"`
	DBs       []string  `json:"dbs"`
	HasOSPkgs bool      `json:"has_os_pkgs"`
	Files     []File    `json:"files"`
}

type Summary struct {
	Bundle
	Size       int64
	OSPackages int
}

func binaryPath(arch string) string { return "dist/cndbgo-linux-" + arch }
func validArch(arch string) bool    { return arch == "amd64" || arch == "arm64" }

func safePath(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsRune(name, '\\') &&
		strings.IndexFunc(name, unicode.IsControl) < 0 && (len(name) < 2 || name[1] != ':')
}

func publicPath(name string) bool {
	if !safePath(name) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".part") {
			return false
		}
	}
	return true
}

func regular(root *os.Root, name string) (*os.File, error) {
	f, err := root.OpenFile(filepath.FromSlash(name), os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("不是普通文件 %s", name)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type cancelReader struct {
	context.Context
	io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func hashFile(ctx context.Context, name string, r io.Reader) (File, error) {
	h := sha256.New()
	n, err := io.Copy(h, cancelReader{ctx, r})
	return File{name, n, fmt.Sprintf("%x", h.Sum(nil))}, err
}

func readMetadata(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("元数据超过 %d 字节", limit)
	}
	return data, err
}

func writeJSON(filename string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return core.AtomicWrite(filename, append(data, '\n'), 0o644)
}

func copyFile(ctx context.Context, dst string, src io.Reader, mode fs.FileMode) (File, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return File{}, err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return File{}, err
	}
	entry, err := hashFile(ctx, filepath.Base(dst), io.TeeReader(src, f))
	return entry, errors.Join(err, f.Chmod(mode), f.Close())
}

func readChecksum(r io.Reader, name string) (string, error) {
	data, err := readMetadata(r, 4096)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 1 || len(fields) > 2 || !digestPattern.MatchString(fields[0]) ||
		(len(fields) == 2 && strings.TrimPrefix(fields[1], "*") != path.Base(name)) {
		return "", fmt.Errorf("无效的 SHA256 文件 %s.sha256", name)
	}
	return fields[0], nil
}

// VerifyBinary reads the offline release checksum and verifies the matching CLI.
func VerifyBinary(ctx context.Context, dir, arch string) (filename, digest string, err error) {
	if !validArch(arch) {
		return "", "", fmt.Errorf("离线 CLI 不支持架构 %s", arch)
	}
	name := binaryPath(arch)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", "", err
	}
	defer root.Close()
	sum, err := regular(root, name+".sha256")
	if err != nil {
		return "", "", err
	}
	defer sum.Close()
	digest, err = readChecksum(sum, name)
	if err != nil {
		return "", "", err
	}
	f, err := regular(root, name)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	entry, err := hashFile(ctx, name, f)
	if err != nil {
		return "", "", err
	}
	if entry.SHA256 != digest {
		return "", "", fmt.Errorf("%s SHA256 校验失败", name)
	}
	// PublishCLI rechecks the digest of the staged executable before activation.
	resolved, err := filepath.EvalSymlinks(filepath.Join(dir, filepath.FromSlash(name)))
	return resolved, digest, err
}
