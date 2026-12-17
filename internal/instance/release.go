package instance

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
)

// PublishCLI publishes a verified binary in the layout used by the release
// bootstrap. The digest directory also allows ReleaseRoot to recover --root.
func PublishCLI(ctx context.Context, l Layout, source, digest, local string, manifest *core.Manifest) (string, error) {
	if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != 32 {
		return "", fmt.Errorf("发行版 SHA256 无效")
	}
	home := filepath.Join(l.Opt, ".release")
	bin := filepath.Join(home, digest, "bin")
	executable := filepath.Join(bin, "cndbgo")
	entry := filepath.Join(l.Links, "cndbgo")
	target := filepath.Join(home, "current", "bin", "cndbgo")
	err := l.Transaction(ctx, false, func() error {
		for _, dir := range []string{bin, l.Links} {
			if err := engine.RejectSymlinkDirs(dir); err != nil {
				return err
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		info, statErr := os.Lstat(executable)
		if got, err := core.SHA256File(executable); err != nil || got != digest || statErr != nil || info.Mode() != 0o755 {
			if err := stageCLI(source, executable, digest); err != nil {
				return err
			}
		}
		if err := publishReleaseLink(digest, filepath.Join(home, "current")); err != nil {
			return err
		}
		old, _ := os.Readlink(entry)
		if old != target {
			if present(entry) && !strings.HasPrefix(old, home+string(os.PathSeparator)) {
				entry = target
			} else if err := publishReleaseLink(target, entry); err != nil {
				return err
			}
		}
		return core.SaveLocalManifestCache(l.ManifestCache(), local, manifest)
	})
	return entry, err
}

func stageCLI(source, destination, digest string) error {
	in, err := openRegular(source, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(destination), ".offline-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, out.Chmod(0o755), out.Sync(), out.Close()); err != nil {
		return err
	}
	got, err := core.SHA256File(out.Name())
	if err != nil {
		return err
	}
	if got != digest {
		return fmt.Errorf("待发布二进制 SHA256 校验失败 %s", filepath.Base(source))
	}
	return os.Rename(out.Name(), destination)
}

func publishReleaseLink(target, destination string) error {
	if info, err := os.Lstat(destination); err == nil && info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("发行版本入口已被占用 %s", destination)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(destination), ".offline-link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	link := filepath.Join(stage, "link")
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	return os.Rename(link, destination)
}
