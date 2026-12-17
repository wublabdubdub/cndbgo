// Package core handles host detection, media selection, and verified downloads.
package core

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

const (
	Version              = "0.2.0"
	DefaultMirror        = "https://cndbgo.cn"
	UserAgent            = "cndbgo/" + Version
	DefaultManifestCache = "/opt/cndbgo/.state/manifest.json"
	PasswordPattern      = `[A-Za-z0-9_@#%+=,-]{12,47}`
	PathPattern          = `[-A-Za-z0-9_./]+`
	MiB                  = 1024 * 1024
)

var (
	Clients       = map[string]string{tuner.DM8: "disql", tuner.Kingbase: "ksql", tuner.Vastbase: "vsql", tuner.HighGo: "psql"}
	LegacyClients = map[string]string{tuner.DM8: "cndbgo-disql", tuner.Kingbase: "cndbgo-ksql", tuner.Vastbase: "cndbgo-vsql", tuner.HighGo: "cndbgo-hgsql"}
	Roles         = map[string]string{tuner.DM8: "SYSDBA", tuner.Kingbase: "system", tuner.Vastbase: tuner.Users[tuner.Vastbase], tuner.HighGo: "highgo"}
)

type Error string

func (e Error) Error() string { return string(e) }

type NoMatchingPackage struct{ Message string }

func (e *NoMatchingPackage) Error() string { return e.Message }

type Notice struct {
	Title  string
	Fields []ui.Field
	Kind   string
	Engine string
	Port   *int
}

func (n *Notice) Error() string {
	lines := []string{n.Title}
	for _, f := range n.Fields {
		lines = append(lines, fmt.Sprint(f.Value))
	}
	return strings.Join(lines, "\n")
}

func (n *Notice) NoticeDetails() (string, string, []ui.Field, string, *int) {
	kind := n.Kind
	if kind == "" {
		kind = "warn"
	}
	return kind, n.Title, n.Fields, n.Engine, n.Port
}

// AtomicWrite publishes a complete file with the requested permissions.
func AtomicWrite(filename string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".cndbgo-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filename)
}

func readLimited(filename string, limit int64) ([]byte, error) {
	f, err := openRegular(filename, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, limit)
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, Error("文件超过允许大小")
	}
	return data, err
}

func removeIfPresent(filename string) error {
	err := os.Remove(filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
