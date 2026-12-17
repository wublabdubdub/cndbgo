package offline

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/testutil"
)

const fixtureMedia = "0123456789abcdefghijklmnop"
const fixturePath = "pkgs/dm8/dm8-linux-amd64.iso"

func fixtureWrite(t *testing.T, root, name string, data []byte) {
	t.Helper()
	filename := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixtureRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	m, err := core.BundledManifest()
	if err != nil {
		t.Fatal(err)
	}
	for n := range m.Packages {
		if m.Packages[n].Path == fixturePath {
			size := int64(len(fixtureMedia))
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(fixtureMedia)))
			m.Packages[n].Size, m.Packages[n].SHA256 = &size, &digest
		}
	}
	if err := writeJSON(filepath.Join(dir, "manifest.json"), m); err != nil {
		t.Fatal(err)
	}
	fixtureWrite(t, dir, fixturePath, []byte(fixtureMedia))
	bin := []byte("synthetic CLI binary")
	fixtureWrite(t, dir, binaryPath("amd64"), bin)
	fixtureWrite(t, dir, binaryPath("amd64")+".sha256", fmt.Appendf(nil, "%x  cndbgo-linux-amd64\n", sha256.Sum256(bin)))
	return dir
}

func fixtureOptions(t *testing.T, name string) CreateOptions {
	t.Helper()
	pkgs := t.TempDir()
	fixtureWrite(t, pkgs, "libaio_1_amd64.deb", []byte("local deb"))
	return CreateOptions{LocalDir: fixtureRepository(t), Output: filepath.Join(t.TempDir(), name), OS: "ubuntu:22.04",
		Arch: "x86_64", DBs: []string{"dm8"}, OSPkgsDir: pkgs, Mirror: "http://must-not-resolve.invalid"}
}

func TestCreateVerifyDirectoryAndArchives(t *testing.T) {
	for _, name := range []string{"bundle", "bundle.tar", "bundle.tar.gz", "bundle.tgz"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			options := fixtureOptions(t, name)
			made, err := Create(ctx, options)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Verify(ctx, options.Output)
			if err != nil {
				t.Fatal(err)
			}
			if got.Arch != "amd64" || got.TargetOS != "ubuntu:22.04" || got.OSPackages != 1 || !slices.Equal(got.DBs, []string{"dm8"}) ||
				!slices.Equal(got.Files, made.Files) || got.Size != made.Size || got.Size <= 0 || len(got.Files) != 7 {
				t.Fatalf("unexpected summary %+v", got)
			}
			if name == "bundle" {
				info, err := os.Stat(filepath.Join(options.Output, "install.sh"))
				if err != nil || info.Mode().Perm() != 0o755 {
					t.Fatalf("install.sh mode %v: %v", info, err)
				}
				repack := options
				repack.LocalDir, repack.OSPkgsDir = options.Output, ""
				repack.Output += "-repacked"
				got, err := Create(ctx, repack)
				if err != nil || !slices.Equal(got.Files, made.Files) {
					t.Fatalf("repack %#v: %v", got, err)
				}
			}
			if name == "bundle.tar" {
				f, err := os.Open(options.Output)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				h, err := tar.NewReader(f).Next()
				if err != nil || h.Name != "bundle/" || h.Typeflag != tar.TypeDir {
					t.Fatalf("missing top directory %v: %v", h, err)
				}
			}
		})
	}
}

func TestVerifyRejectsChangedMissingAndUnsealedFiles(t *testing.T) {
	for _, mutation := range []string{"changed", "missing", "extra", "manifest_sha256", "checksum_file", "os_manifest"} {
		t.Run(mutation, func(t *testing.T) {
			ctx := context.Background()
			options := fixtureOptions(t, "bundle")
			if _, err := Create(ctx, options); err != nil {
				t.Fatal(err)
			}
			target, want := fixturePath, "SHA256"
			switch mutation {
			case "changed":
				fixtureWrite(t, options.Output, fixturePath, []byte("X"+fixtureMedia[1:]))
			case "missing":
				if err := os.Remove(filepath.Join(options.Output, fixturePath)); err != nil {
					t.Fatal(err)
				}
				want = "缺少"
			case "extra":
				target, want = "extra", "未登记"
				fixtureWrite(t, options.Output, target, []byte("extra"))
			case "manifest_sha256":
				target = "manifest.json"
				m, err := core.ManifestFrom(ctx, core.ManifestOptions{LocalDir: options.Output})
				if err != nil {
					t.Fatal(err)
				}
				wrong := strings.Repeat("a", 64)
				m.Packages[0].SHA256 = &wrong
				reseal(t, options.Output, target, m)
			case "checksum_file":
				target = binaryPath("amd64")
				fixtureWrite(t, options.Output, target, []byte("wrong binary"))
				reseal(t, options.Output, target, nil)
			case "os_manifest":
				target = osManifestPath
				opened, err := os.OpenRoot(filepath.Join(options.Output, "os-pkgs"))
				if err != nil {
					t.Fatal(err)
				}
				m, err := readOSPackages(opened)
				opened.Close()
				if err != nil {
					t.Fatal(err)
				}
				m.Packages[0].SHA256 = strings.Repeat("a", 64)
				reseal(t, options.Output, target, m)
			}
			_, err := Verify(ctx, options.Output)
			if err == nil || !strings.Contains(err.Error(), target) || (mutation != "checksum_file" && !strings.Contains(err.Error(), want)) {
				t.Fatalf("expected %s integrity error: %v", target, err)
			}
		})
	}
}

func reseal(t *testing.T, dir, name string, value any) {
	t.Helper()
	if value != nil {
		if err := writeJSON(filepath.Join(dir, name), value); err != nil {
			t.Fatal(err)
		}
	}
	seal := filepath.Join(dir, "bundle.json")
	var m Bundle
	data, err := os.ReadFile(seal)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	newData, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	for n, entry := range m.Files {
		if entry.Path == name {
			m.Files[n] = File{name, int64(len(newData)), fmt.Sprintf("%x", sha256.Sum256(newData))}
		}
	}
	if err := writeJSON(seal, &m); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyArchiveEntrySafetyAndFlatLayout(t *testing.T) {
	ctx := context.Background()
	opts := fixtureOptions(t, "dir")
	if _, err := Create(ctx, opts); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "../escape", "/absolute", "dir/../escape", "duplicate", "symlink", "hardlink"} {
		t.Run(bad, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "flat.tar")
			f, err := os.Create(filename)
			if err != nil {
				t.Fatal(err)
			}
			w := tar.NewWriter(f)
			write := func(h tar.Header, data []byte) {
				t.Helper()
				if err := w.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
				if _, err := w.Write(data); err != nil {
					t.Fatal(err)
				}
			}
			write(tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}, nil)
			err = filepath.WalkDir(opts.Output, func(name string, entry os.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(opts.Output, name)
				data, err := os.ReadFile(name)
				if err != nil {
					return err
				}
				write(tar.Header{Name: "./" + filepath.ToSlash(rel), Mode: 0o644, Size: int64(len(data))}, data)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			switch bad {
			case "":
			case "duplicate":
				write(tar.Header{Name: "bundle.json", Mode: 0o644}, nil)
			case "symlink":
				write(tar.Header{Name: "escape", Typeflag: tar.TypeSymlink, Linkname: "../outside"}, nil)
			case "hardlink":
				write(tar.Header{Name: "escape", Typeflag: tar.TypeLink, Linkname: "../outside"}, nil)
			default:
				write(tar.Header{Name: bad, Mode: 0o644}, nil)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			f.Close()
			if _, err := Verify(ctx, filename); (err != nil) != (bad != "") {
				t.Fatalf("entry %q: %v", bad, err)
			}
		})
	}
}

func TestRepositoryHTTPAndSafePaths(t *testing.T) {
	dir := fixtureRepository(t)
	fixtureWrite(t, dir, "pkgs/dm8/upload.part", []byte("in progress"))
	fixtureWrite(t, dir, "pkgs/dm8/.hidden", []byte("hidden"))
	outside := filepath.Join(t.TempDir(), "outside")
	fixtureWrite(t, filepath.Dir(outside), "outside", []byte("private"))
	if err := os.Symlink(outside, filepath.Join(dir, "pkgs", "dm8", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(fixturePath), filepath.Join(dir, "pkgs", "dm8", "alias")); err != nil {
		t.Fatal(err)
	}
	repo, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	const advertised = "http://192.168.1.7:8086"
	h, err := repo.Handler(advertised)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, byteRange string
		status                  int
		cache, contains         string
	}{
		{"GET", "/get", "", 200, "no-cache", "default_mirror='" + advertised + "'"},
		{"HEAD", "/get", "", 200, "no-cache", ""},
		{"GET", "/manifest.json", "", 200, "no-cache", `"schema": 1`},
		{"GET", "/" + fixturePath, "bytes=0-9", 206, "no-store", "0123456789"},
		{"HEAD", "/" + fixturePath, "bytes=0-9", 206, "no-store", ""},
		{"GET", "/" + fixturePath, "bytes=100-110", 416, "no-store", ""},
		{"GET", "/pkgs/dm8/alias", "", 200, "no-store", fixtureMedia},
		{"GET", "/pkgs/dm8/upload.part", "", 404, "", ""},
		{"GET", "/pkgs/dm8/.hidden", "", 404, "", ""},
		{"GET", "/pkgs/dm8/escape", "", 404, "", ""},
		{"GET", "/pkgs/dm8/", "", 404, "", ""},
		{"GET", "/pkgs/%2e%2e/manifest.json", "", 404, "", ""},
		{"GET", "/get/../manifest.json", "", 404, "", ""},
		{"GET", "/healthz", "", 200, "no-cache", `"dir_ready":true`},
		{"POST", "/manifest.json", "", 405, "", ""},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Range", tc.byteRange)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status || (tc.cache != "" && w.Header().Get("Cache-Control") != tc.cache) ||
			!strings.Contains(w.Body.String(), tc.contains) || (tc.method == "HEAD" && w.Body.Len() != 0) {
			t.Fatalf("%s %s: status=%d headers=%v body=%.100q", tc.method, tc.path, w.Code, w.Header(), w.Body.String())
		}
		if tc.status == 206 && (w.Header().Get("Accept-Ranges") != "bytes" || w.Header().Get("Content-Range") != "bytes 0-9/26") {
			t.Fatal(w.Header())
		}
		if tc.path == "/get" && (strings.Contains(w.Body.String(), "__CNDBGO_DEFAULT_MIRROR__") ||
			w.Header().Get("Content-Type") != "text/plain; charset=utf-8") {
			t.Fatal("bootstrap rendering failed", w.Header())
		}
	}
	if _, err := repo.Handler("http://intranet.example/'injected"); err == nil {
		t.Fatal("unsafe advertise accepted")
	}
	got, err := Advertise("127.0.0.1:0", "127.0.0.1:12345", "")
	if err != nil || got != "http://127.0.0.1:12345" {
		t.Fatal(got, err)
	}
}

func TestMirrorSystemPackagesVerifiedAndCached(t *testing.T) {
	ctx := context.Background()
	opts := fixtureOptions(t, "bundle")
	if _, err := Create(ctx, opts); err != nil {
		t.Fatal(err)
	}
	repo, err := OpenRepository(opts.Output)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	handler, err := repo.Handler("http://intranet.example")
	if err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int32
	pipe := testutil.NewPipeListener()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".deb") {
			downloads.Add(1)
		}
		handler.ServeHTTP(w, r)
	})}
	go server.Serve(pipe)
	defer server.Close()
	transport := &http.Transport{DialContext: pipe.DialContext}
	defer transport.CloseIdleConnections()
	options := core.DownloadOptions{Client: &http.Client{Transport: transport}}
	root := t.TempDir()
	host := core.Host{Arch: "amd64", Family: "debian", System: "linux"}
	for n := range 2 {
		name, err := MirrorOSDir(ctx, "http://intranet.example", root, host, options)
		if err != nil || !strings.HasPrefix(name, filepath.Join(root, "os-pkgs")+string(os.PathSeparator)) {
			t.Fatal(name, err)
		}
		data, err := os.ReadFile(filepath.Join(name, "libaio_1_amd64.deb"))
		if err != nil || string(data) != "local deb" || (n == 1 && downloads.Load() != 1) {
			t.Fatal(string(data), err, downloads.Load())
		}
	}
	fixtureWrite(t, opts.Output, "os-pkgs/libaio_1_amd64.deb", []byte("bad bytes"))
	if _, err := MirrorOSDir(ctx, "http://intranet.example", t.TempDir(), host, options); err == nil {
		t.Fatal("corrupted download accepted")
	}
	if _, err := LocalOSDir(ctx, opts.Output, core.Host{Arch: runtime.GOARCH}); err == nil {
		t.Fatal("corrupted local package accepted")
	}
	if err := os.Remove(filepath.Join(opts.Output, osManifestPath)); err != nil {
		t.Fatal(err)
	}
	if dir, err := MirrorOSDir(ctx, "http://intranet.example", root, host, options); dir != "" || err != nil {
		t.Fatal(dir, err)
	}
}

func TestCreateFromMirrorUsesVerifiedMedia(t *testing.T) {
	dir := fixtureRepository(t)
	repo, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	handler, err := repo.Handler("http://intranet.example")
	if err != nil {
		t.Fatal(err)
	}
	pipe := testutil.NewPipeListener()
	server := &http.Server{Handler: handler}
	go server.Serve(pipe)
	defer server.Close()
	transport := &http.Transport{DialContext: pipe.DialContext}
	defer transport.CloseIdleConnections()
	opts := CreateOptions{Output: filepath.Join(t.TempDir(), "bundle"), Arch: "amd64", OS: "rocky:9",
		DBs: []string{"dm8"}, Mirror: "http://intranet.example", CacheDir: t.TempDir(),
		Download: core.DownloadOptions{Client: &http.Client{Transport: transport}}}
	if _, err := Create(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(opts.Output, fixturePath))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil || string(data) != fixtureMedia {
		t.Fatal(string(data), err)
	}
}
