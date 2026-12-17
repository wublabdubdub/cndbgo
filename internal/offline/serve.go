package offline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/wublabdubdub/cndbgo"
	"github.com/wublabdubdub/cndbgo/internal/core"
)

type Repository struct {
	dir      string
	root     *os.Root
	manifest *core.Manifest
}

// OpenRepository validates the manifest before a listener is started.
func OpenRepository(dir string) (*Repository, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, err
	}
	repo := &Repository{dir: resolved, root: root}
	f, err := repo.open("manifest.json")
	if err == nil {
		defer f.Close()
		var data []byte
		data, err = readMetadata(f, core.ManifestLimit)
		if err == nil {
			repo.manifest, err = core.DecodeManifest(data)
		}
	}
	if err != nil {
		repo.Close()
		return nil, fmt.Errorf("manifest.json：%w", err)
	}
	return repo, nil
}

func (r *Repository) Close() error { return r.root.Close() }

func (r *Repository) Manifest() *core.Manifest { return r.manifest }

func (r *Repository) Summary(ctx context.Context) (*Summary, error) {
	if _, err := r.root.Lstat("bundle.json"); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	summary, err := Verify(ctx, r.dir)
	return &summary, err
}

func (r *Repository) open(name string) (*os.File, error) {
	if !publicPath(name) {
		return nil, os.ErrNotExist
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(r.dir, filepath.FromSlash(name)))
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(r.dir, resolved)
	if err != nil || !publicPath(filepath.ToSlash(rel)) {
		return nil, os.ErrNotExist
	}
	// Root.OpenFile also contains resolution if a link changes during the request.
	return regular(r.root, filepath.ToSlash(rel))
}

func validateAdvertise(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.User != nil || (u.Path != "" && u.Path != "/") ||
		strings.ContainsAny(base, "'\\") || strings.IndexFunc(base, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return fmt.Errorf("--advertise 需要可公开访问的 HTTP 或 HTTPS 基础地址")
	}
	_, err = core.MirrorURL(base, "get")
	return err
}

type artifactResponse struct{ http.ResponseWriter }

func (w artifactResponse) WriteHeader(code int) {
	// ServeContent removes caching headers from errors such as unsatisfiable ranges.
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(code)
}

func (r *Repository) Handler(advertise string) (http.Handler, error) {
	if err := validateAdvertise(advertise); err != nil {
		return nil, err
	}
	get := strings.ReplaceAll(cndbgo.BootstrapScript, "__CNDBGO_DEFAULT_MIRROR__", strings.TrimRight(advertise, "/"))
	get = strings.ReplaceAll(strings.ReplaceAll(get, "\r\n", "\n"), "\r", "\n")
	health, _ := json.Marshal(map[string]bool{"ok": true, "dir_ready": true})
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "方法不受支持", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(req.URL.Path, "/")
		if !publicPath(name) {
			http.NotFound(w, req)
			return
		}
		switch name {
		case "get":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, req, name, time.Time{}, strings.NewReader(get))
			return
		case "healthz":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, req, name, time.Time{}, bytes.NewReader(health))
			return
		}
		switch {
		case name == "manifest.json" || name == "bundle.json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
		case strings.HasPrefix(name, "dist/"), strings.HasPrefix(name, "pkgs/"), strings.HasPrefix(name, "os-pkgs/"):
			w.Header().Set("Cache-Control", "no-store")
			w = artifactResponse{w}
			if name == osManifestPath {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
			}
		default:
			http.NotFound(w, req)
			return
		}
		f, err := r.open(name)
		if err != nil {
			http.NotFound(w, req)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			http.NotFound(w, req)
			return
		}
		http.ServeContent(w, req, name, info.ModTime(), f)
	}), nil
}

func Advertise(listen, actual, explicit string) (string, error) {
	if explicit != "" {
		return strings.TrimRight(explicit, "/"), validateAdvertise(explicit)
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	_, port, err := net.SplitHostPort(actual)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = lanIPv4()
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

func lanIPv4() string {
	interfaces, _ := net.Interfaces()
	fallback := "127.0.0.1"
	for _, nic := range interfaces {
		if nic.Flags&net.FlagUp == 0 || nic.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := nic.Addrs()
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err != nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
				continue
			}
			if ip.IsPrivate() {
				return ip.String()
			}
			fallback = ip.String()
		}
	}
	return fallback
}

func Serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := server.Shutdown(deadline)
		if err != nil {
			_ = server.Close()
		}
		runErr := <-done
		if !errors.Is(runErr, http.ErrServerClosed) {
			return errors.Join(err, runErr)
		}
		return err
	}
}
