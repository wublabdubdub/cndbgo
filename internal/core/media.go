package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/ui"
	"golang.org/x/sys/unix"
)

const cacheOwners = ".cndbgo:media.json"

func openRegular(filename string, flags int, mode os.FileMode) (*os.File, error) {
	fd, err := unix.Open(filename, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, uint32(mode.Perm()))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: filename, Err: err}
	}
	f := os.NewFile(uintptr(fd), filename)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("介质路径不是普通文件 %s", filename)
	}
	return f, nil
}

func regularSize(filename string) (int64, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("介质路径不是普通文件 %s", filename)
	}
	return info.Size(), nil
}

func SHA256File(filename string) (string, error) {
	f, err := openRegular(filename, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return sha256Reader(f)
}

func sha256Reader(reader io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, reader); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

type integrityError struct{ message string }

func (e *integrityError) Error() string { return e.message }

func Verify(filename string, p Package) error {
	if !p.Published() || *p.Size < 1 || !digestPattern.MatchString(*p.SHA256) {
		return Error("介质缺少有效的大小或 SHA256")
	}
	f, err := openRegular(filename, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != *p.Size {
		return &integrityError{fmt.Sprintf("介质大小不匹配 %s", filepath.Base(filename))}
	}
	digest, err := sha256Reader(f)
	if err != nil {
		return err
	}
	if digest != *p.SHA256 {
		return &integrityError{fmt.Sprintf("介质 SHA256 不匹配 %s", filepath.Base(filename))}
	}
	return nil
}

func ensureMediaReadable(filename string) error {
	f, err := openRegular(filename, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Mode() != 0o644 {
		return f.Chmod(0o644)
	}
	return nil
}

// Lock the directory descriptor so acquisitions of the same cache entry also
// serialize across processes. Closing it releases the lock.
func lockDirectory(ctx context.Context, path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, err
		}
		if err := waitRetry(ctx, 50*time.Millisecond); err != nil {
			f.Close()
			return nil, err
		}
	}
}

type AcquireOptions struct {
	CacheDir string
	Mirror   string
	LocalDir string
	Download DownloadOptions
}

func prepareMedia(entry Package, cacheDir, localDir string) (Package, string, string, error) {
	locator, err := RelativePath(entry.Path)
	if err != nil {
		return entry, "", "", err
	}
	source := LocalArtifact(localDir, entry)
	if source != "" && !entry.Published() {
		size, err := regularSize(source)
		if err != nil {
			return entry, "", "", err
		}
		digest, err := SHA256File(source)
		if err != nil {
			return entry, "", "", err
		}
		entry.Size, entry.SHA256 = &size, &digest
	}
	if !entry.Published() || *entry.Size < 1 || !digestPattern.MatchString(*entry.SHA256) {
		return entry, "", "", fmt.Errorf("介质尚未发布 %s，请在分发站同步大小和 SHA256", locator)
	}
	if cacheDir == "" {
		cacheDir = "/opt/cndbgo/.cache"
	}
	return entry, source, filepath.Join(cacheDir, *entry.SHA256, path.Base(locator)), nil
}

type MediaSpace struct {
	Package    Package
	CachePath  string
	CacheBytes int64
}

// PlanMediaSpace measures cache growth without downloading or changing the cache.
func PlanMediaSpace(entry Package, cacheDir, localDir string) (MediaSpace, error) {
	entry, _, cache, err := prepareMedia(entry, cacheDir, localDir)
	if err != nil {
		return MediaSpace{}, err
	}
	size := *entry.Size
	plan := MediaSpace{Package: entry, CachePath: cache}
	if cached, err := regularSize(cache); err == nil && cached == size {
		// Acquire verifies the file. A replacement can reuse its occupied blocks.
		if allocatedMediaBytes(cache) >= size || Verify(cache, entry) == nil {
			return plan, nil
		}
	}
	plan.CacheBytes = size - min(size, allocatedMediaBytes(cache+".part"))
	return plan, nil
}

func allocatedMediaBytes(filename string) int64 {
	info, err := os.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		// Parallel downloads truncate to the final length before any chunks are written.
		return min(info.Size(), max(0, int64(stat.Blocks))*512)
	}
	return 0
}

func Acquire(ctx context.Context, entry Package, options AcquireOptions) (string, error) {
	entry, source, cache, err := prepareMedia(entry, options.CacheDir, options.LocalDir)
	if err != nil {
		return "", err
	}
	locator := entry.Path
	dir := filepath.Dir(cache)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	lock, err := lockDirectory(ctx, dir)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	partial := cache + ".part"
	if entry.Engine != "" {
		if err := recordCacheOwner(dir, path.Base(locator), entry.Engine); err != nil {
			return "", err
		}
	}
	if _, err := regularSize(cache); err == nil {
		err := Verify(cache, entry)
		if err == nil {
			if err = ensureMediaReadable(cache); err != nil {
				return "", err
			}
			if _, err := os.Lstat(partial + DownloadStateSuffix); err == nil {
				if err := errors.Join(removeIfPresent(partial), removeIfPresent(partial+DownloadStateSuffix)); err != nil {
					return "", err
				}
			}
			mediaEvent(options.Download.Terminal, "success",
				fmt.Sprintf("本地已有缓存 %s（%s）", path.Base(locator), ui.FormatSize(entry.Size)), entry.Engine)
			return cache, nil
		}
		var invalid *integrityError
		if !errors.As(err, &invalid) {
			return "", err
		}
		if err := os.Remove(cache); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if options.LocalDir != "" {
		if source == "" {
			return "", fmt.Errorf("离线介质不存在 %s", locator)
		}
		if err := Verify(source, entry); err != nil {
			return "", err
		}
		if err := errors.Join(removeIfPresent(partial), removeIfPresent(partial+DownloadStateSuffix)); err != nil {
			return "", err
		}
		mediaEvent(options.Download.Terminal, "success",
			fmt.Sprintf("使用离线介质 %s（%s）", source, ui.FormatSize(entry.Size)), entry.Engine)
		if err := copyLocal(source, partial); err != nil {
			_ = removeIfPresent(partial)
			return "", err
		}
		if err := Verify(partial, entry); err != nil {
			_ = removeIfPresent(partial)
			return "", err
		}
	} else {
		mirror := options.Mirror
		if mirror == "" {
			mirror = DefaultMirror
		}
		locator, err := MirrorURL(mirror, locator)
		if err != nil {
			return "", err
		}
		if err := newDownloader(options.Download).download(ctx, locator, partial, entry); err != nil {
			return "", err
		}
	}
	if err := os.Rename(partial, cache); err != nil {
		return "", err
	}
	if options.LocalDir == "" {
		mediaEvent(options.Download.Terminal, "success", path.Base(locator)+" 拉取并校验完成", entry.Engine)
	}
	return cache, nil
}

func copyLocal(source, destination string) error {
	input, err := openRegular(source, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := openRegular(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	return errors.Join(copyErr, output.Chmod(0o644), output.Sync(), output.Close())
}

func recordCacheOwner(dir, name, engine string) error {
	filename := filepath.Join(dir, cacheOwners)
	var owners map[string][]string
	if data, err := readLimited(filename, ManifestCacheLimit); err == nil {
		if err := json.Unmarshal(data, &owners); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if owners == nil {
		owners = make(map[string][]string)
	}
	if slices.Contains(owners[name], engine) {
		return nil
	}
	owners[name] = append(owners[name], engine)
	slices.Sort(owners[name])
	data, err := json.MarshalIndent(owners, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWrite(filename, append(data, '\n'), 0o600)
}

func mediaEvent(t *ui.Terminal, kind, title, engine string) {
	if t == nil {
		return
	}
	if kind == "warn" {
		t.Warn(title, engine)
		return
	}
	t.Write(t.Event(kind, title, engine))
}
