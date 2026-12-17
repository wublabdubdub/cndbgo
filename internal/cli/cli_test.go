package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/instance"
	"github.com/wublabdubdub/cndbgo/internal/testutil"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

func TestArgparseIntermixedAndCompactOptions(t *testing.T) {
	for _, tc := range []struct {
		argv                    []string
		db, version, mode, data string
		verbose                 bool
	}{
		{[]string{"install", "dm8", "-d", "/isoTest/dm", "--verbose"}, "dm8", "", "", "/isoTest/dm", true},
		{[]string{"install", "-v8", "-m", "mysql", "kingbase"}, "kingbase", "8", "mysql", "", false},
		{[]string{"install", "vastbase", "--version=2.2", "--mode", "pg"}, "vastbase", "2.2", "pg", "", false},
		{[]string{"--root", "/installation", "install", "-m=PG", "-v=4.5", "highgo"}, "highgo", "4.5", "pg", "", false},
		{[]string{"install", "-d=/data", "--root=/installation", "dm8", "--verbose"}, "dm8", "", "", "/data", true},
	} {
		args, err := Parse(tc.argv)
		if err != nil || !slices.Equal(args.Targets, []string{tc.db}) || args.Value("version") != tc.version || args.Value("mode") != tc.mode ||
			args.Value("data-dir") != tc.data || args.Has("verbose") != tc.verbose {
			t.Fatalf("%v %#v %v", tc.argv, args, err)
		}
	}
	args, err := Parse([]string{"install", "--password=--root", "dm8", "--root=/installation"})
	if err != nil || args.Value("password") != "--root" || args.Root != "/installation" {
		t.Fatalf("%#v %v", args, err)
	}
	for _, bad := range [][]string{{"install", "all", "kingbase"}, {"install", "-v8", "kingbase", "dm8"}, {"install", "dm8", "-d", "--verbose"},
		{"status", "--json"}, {"install", "dm8", "--cpu=0"}, {"tune"}, {"install", "dm8", "--case-sensitive=y"}} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

func run(t *testing.T, argv ...string) (int, string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	status := Run(context.Background(), argv, &out, &stderr)
	return status, out.String(), stderr.String()
}
func TestExportedCommandsAndExitCodes(t *testing.T) {
	code, out, stderr := run(t)
	if code != 0 || !strings.Contains(out, "子命令") || !strings.Contains(out, "welcome") || stderr != "" {
		t.Fatal(code, out, stderr)
	}
	code, out, stderr = run(t, "--version")
	if code != 0 || !strings.Contains(out, "cndbgo 0.2.0") || stderr != "" {
		t.Fatal(code, out, stderr)
	}
	code, out, stderr = run(t, "install", "--help")
	if code != 0 || !strings.Contains(out, "--verbose") || !strings.Contains(out, "--local-dir") || stderr != "" {
		t.Fatal(code, out, stderr)
	}
	code, _, stderr = run(t, "install", "dm8", "--unknown")
	if code != 2 || !strings.Contains(stderr, "参数错误") || !strings.Contains(stderr, "用法") {
		t.Fatal(code, stderr)
	}
	root := filepath.Join(t.TempDir(), "instance")
	code, out, stderr = run(t, "--root", root, "status")
	if code != 0 || !strings.Contains(out, "0/4 运行中") || !strings.Contains(out, "需 License") || stderr != "" {
		t.Fatal(code, out, stderr)
	}
	code, _, stderr = run(t, "--root", root, "license", "highgo")
	if code != 1 || !strings.Contains(stderr, "请提供 License 文件") {
		t.Fatal(code, stderr)
	}
}

func TestPrivilegeDispatch(t *testing.T) {
	t.Setenv("CNDBGO_HOME", "")
	t.Setenv("CNDBGO_MIRROR", core.DefaultMirror)
	root := t.TempDir()
	for _, tc := range []struct {
		argv     []string
		elevates bool
		want     string
	}{
		{argv: []string{"--version"}, want: core.Version},
		{argv: []string{"--help"}, want: "子命令"},
		{argv: []string{"install", "dm8", "--unknown"}, want: "参数错误"},
		{argv: []string{"install", "highgo", "--mode", "mysql"}, want: "不支持兼容模式"},
		{argv: []string{"list", "--json"}, want: "\"engines\""},
		{argv: []string{"status"}, want: "cndbgo status"},
		{argv: []string{"doctor"}, want: "cndbgo doctor"},
		{argv: []string{"welcome"}, want: "CLI 已就绪"},
		{argv: []string{"install", "dm8", "--dry-run"}, want: "仅预览"},
		{argv: []string{"license", "dm8"}, want: "请提供 License 文件"},
		{argv: []string{"--root", root, "status"}, want: "当前用户"},
		{argv: []string{"--root", root, "stop", "dm8"}},
		{argv: []string{"install", "dm8", "--local-dir", "./fixtures"}, elevates: true},
		{argv: []string{"install", "cli", "--local-dir", "./fixtures"}, elevates: true},
		{argv: []string{"uninstall", "dm8"}, elevates: true},
		{argv: []string{"start", "dm8"}, elevates: true},
		{argv: []string{"stop", "dm8"}, elevates: true},
		{argv: []string{"restart", "dm8"}, elevates: true},
		{argv: []string{"reset", "dm8"}, elevates: true},
		{argv: []string{"license", "dm8", "--", "./license file.key"}, elevates: true},
	} {
		t.Run(strings.Join(tc.argv, " "), func(t *testing.T) {
			var out, stderr bytes.Buffer
			calls := 0
			code := runWithElevation(context.Background(), tc.argv, &out, &stderr,
				func(l instance.Layout, argv []string, _ io.Writer) error {
					calls++
					if !l.Production() || !slices.Equal(argv, tc.argv) {
						t.Fatalf("layout = %+v, argv = %v", l, argv)
					}
					return errors.New("fixture sudo stopped execution")
				})
			if tc.elevates {
				if calls != 1 || code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "fixture sudo stopped execution") {
					t.Fatalf("calls = %d, code = %d, stdout = %q, stderr = %q", calls, code, out.String(), stderr.String())
				}
				return
			}
			if calls != 0 || !strings.Contains(out.String()+stderr.String(), tc.want) {
				t.Fatalf("calls = %d, code = %d, stdout = %q, stderr = %q", calls, code, out.String(), stderr.String())
			}
		})
	}
}

func TestWelcomeEntryAndManifestCache(t *testing.T) {
	t.Setenv("CNDBGO_HOME", "")
	t.Setenv("CNDBGO_MIRROR", "https://mirror.example/")
	t.Setenv("NO_COLOR", "1")
	const note = "介质清单已缓存至本地，离线可查"
	code, out, stderr := run(t, "welcome")
	if code != 0 || stderr != "" || !strings.Contains(out, "cndbgo v"+core.Version+" CLI 已就绪") ||
		!strings.Contains(out, "/usr/local/bin/cndbgo") || !strings.Contains(out, "$ cndbgo list") || strings.Contains(out, "\x1b") {
		t.Fatal(code, out, stderr)
	}
	code, out, stderr = run(t, "welcome", "--entry", "/opt/cndbgo/current/bin/cndbgo")
	if code != 0 || stderr != "" || !strings.Contains(out, "$ /opt/cndbgo/current/bin/cndbgo list") {
		t.Fatal(code, out, stderr)
	}
	code, _, stderr = run(t, "welcome", "dm8")
	if code != 2 || !strings.Contains(stderr, "无法识别参数 dm8") {
		t.Fatal(code, stderr)
	}
	layout, err := instance.NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.State, 0o755); err != nil {
		t.Fatal(err)
	}
	check := func(wantCache bool) {
		t.Helper()
		code, out, stderr := run(t, "--root", layout.Root, "welcome", "--entry", "/path with spaces/cndbgo")
		if code != 0 || stderr != "" || !strings.Contains(out, "https://mirror.example") || strings.Contains(out, note) != wantCache ||
			!strings.Contains(out, "$ '/path with spaces/cndbgo' --root") {
			t.Fatal(code, out, stderr)
		}
	}
	check(false)
	if err := os.WriteFile(layout.ManifestCache(), []byte(`{"invalid":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	check(false)
	manifest, err := core.BundledManifest()
	if err != nil {
		t.Fatal(err)
	}
	for _, mirror := range []string{"https://other.example", "https://mirror.example"} {
		if err := core.SaveManifestCache(layout.ManifestCache(), mirror, manifest); err != nil {
			t.Fatal(err)
		}
		check(mirror == "https://mirror.example")
	}
}

func TestDefaultCatalogIsOfflineAndFiltersSerializedMedia(t *testing.T) {
	t.Setenv("CNDBGO_MIRROR", "http://127.0.0.1:1")
	root := filepath.Join(t.TempDir(), "instance")
	code, out, stderr := run(t, "list", "--root", root, "--json", "--arch", "arm64", "--os", "openeuler:24.03.2", "--version", "dm8")
	if code != 0 || stderr != "" {
		t.Fatal(code, stderr)
	}
	var response struct {
		Source  string `json:"manifest_source"`
		Engines []struct {
			Engine  string
			Match   string
			Package struct{ Path string }
		}
	}
	if err := json.Unmarshal([]byte(out), &response); err != nil {
		t.Fatal(err, out)
	}
	if response.Source != "bundled" || len(response.Engines) != 1 || response.Engines[0].Engine != "dm8" ||
		!strings.Contains(response.Engines[0].Package.Path, "openeuler24") {
		t.Fatal(out)
	}
}

func TestInvalidModeAndRequiredHighGoLicensePrecedeNetwork(t *testing.T) {
	root := filepath.Join(t.TempDir(), "instance")
	code, _, stderr := run(t, "install", "highgo", "--dry-run", "--root", root, "--mode", "mysql", "--mirror", "http://127.0.0.1:1")
	if code != 1 || !strings.Contains(stderr, "不支持兼容模式") || strings.Contains(stderr, "127.0.0.1") {
		t.Fatal(code, stderr)
	}
	code, _, stderr = run(t, "install", "highgo", "--dry-run", "--root", root, "--mirror", "http://127.0.0.1:1")
	if code != 1 || !strings.Contains(stderr, "License") || !strings.Contains(stderr, "license.dat") || strings.Contains(stderr, "127.0.0.1") {
		t.Fatal(code, stderr)
	}
}

func useMediaFixture(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	listener := testutil.NewPipeListener()
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = listener.DialContext
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestInstallChecksAllMediaSpaceBeforeAnyDownload(t *testing.T) {
	args, err := Parse([]string{"install", "kingbase", "vastbase", "--mirror", "http://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	layout, err := instance.NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout.Root = "" // Apply production floors to the temporary layout.
	size := int64(100 * core.MiB)
	kingbaseSHA, vastbaseSHA := strings.Repeat("a", 64), strings.Repeat("b", 64)
	media := []installation{
		{db: tuner.Kingbase, pkg: core.Package{Engine: tuner.Kingbase, Format: "rpm", Path: "pkgs/kingbase.rpm", Size: &size, SHA256: &kingbaseSHA}},
		{db: tuner.Vastbase, pkg: core.Package{Engine: tuner.Vastbase, Format: "tar.gz", Path: "pkgs/vastbase.tar.gz", Size: &size, SHA256: &vastbaseSHA}},
	}
	var requests atomic.Int32
	useMediaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	})
	var out, stderr bytes.Buffer
	a := application{args: args, layout: layout, out: ui.NewTerminal(&out), err: ui.NewTerminal(&stderr)}
	// Kingbase alone fits. The cumulative program, cache and data space does not.
	ctx := instance.WithDiskSpaceProbe(context.Background(), func(string) (uint64, int64, error) {
		return 1, 3000 * core.MiB, nil
	})
	err = a.installMedia(ctx, core.Host{MemoryMiB: 8192}, tuner.Coexist, nil, media, map[string]error{}, "")
	if err == nil || !strings.Contains(err.Error(), "预计峰值至少需要 4.8 GiB") || !strings.Contains(err.Error(), "-d <其他大分区目录>") {
		t.Fatalf("expected cumulative preflight shortage: %v", err)
	}
	if requests.Load() != 0 || out.Len() != 0 {
		t.Fatalf("preflight began media acquisition: requests=%d output=%q", requests.Load(), out.String())
	}
}

func TestInstallWritesPlainDownloadProgressBeforeStartupHeading(t *testing.T) {
	const contents = "fixture media"
	dir := t.TempDir()
	fixture := filepath.Join(dir, "media.tar.gz")
	if err := os.WriteFile(fixture, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.SHA256File(fixture)
	if err != nil {
		t.Fatal(err)
	}
	args, err := Parse([]string{"install", "vastbase", "--mirror", "http://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	layout, err := instance.NewLayout(dir)
	if err != nil {
		t.Fatal(err)
	}
	useMediaFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, contents); err != nil {
			t.Errorf("write media fixture: %v", err)
		}
	})
	var out, stderr bytes.Buffer
	a := application{args: args, layout: layout, out: ui.NewTerminal(&out), err: ui.NewTerminal(&stderr)}
	size := int64(len(contents))
	entry := core.Package{Engine: tuner.Vastbase, Path: "pkgs/vastbase-linux-arm64.tar.gz", Size: &size, SHA256: &digest}
	err = a.installMedia(context.Background(), core.Host{}, tuner.Dedicated, nil,
		[]installation{{db: tuner.Vastbase, pkg: entry}}, map[string]error{}, "")
	// The missing state directory stops the fixture at baseline setup.
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected baseline setup to stop: %v", err)
	}
	output := out.String()
	progress := strings.Index(output, "100.0%")
	success := strings.Index(output, "拉取并校验完成")
	startup := strings.Index(output, "初始化与启动")
	if progress < 0 || success <= progress || startup <= success || stderr.Len() != 0 {
		t.Fatalf("stdout:\n%s\nstderr:\n%s", output, stderr.String())
	}
}

func TestReleaseRootDefaultsAndOverrides(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "opt", "cndbgo", ".release", "v0.2.0", "bin", "cndbgo")
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("fixture"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "cndbgo-link")
	if err := os.Symlink(entry, link); err != nil {
		t.Fatal(err)
	}
	executable := func() (string, error) { return link, nil }
	expected, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CNDBGO_HOME", "")
	args, err := Parse([]string{"status"})
	if err != nil || defaultRoot(args, executable) != expected {
		t.Fatalf("inferred root %q, %v", defaultRoot(args, executable), err)
	}
	t.Setenv("CNDBGO_HOME", "/environment-root")
	args, err = Parse([]string{"status"})
	if err != nil || defaultRoot(args, executable) != "/environment-root" {
		t.Fatalf("environment root %q, %v", defaultRoot(args, executable), err)
	}
	args, err = Parse([]string{"status", "--root", "/explicit-root"})
	if err != nil || defaultRoot(args, executable) != "/explicit-root" {
		t.Fatalf("explicit root %q, %v", defaultRoot(args, executable), err)
	}
	if got := instance.ReleaseRoot(filepath.Join(root, "bin", "cndbgo")); got != "" {
		t.Fatalf("unexpected root %q outside a release", got)
	}
}

func TestOfflineCommandHelpAndPrivileges(t *testing.T) {
	t.Setenv("CNDBGO_HOME", "")
	dir := t.TempDir()
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"bundle", "create", "dm8", "-o", dir, "--local-dir", dir}, "manifest.json"},
		{[]string{"bundle", "verify", dir}, "bundle.json"},
		{[]string{"serve", "--dir", dir}, "manifest.json"},
		{[]string{"bundle", "--help"}, "bundle verify"},
		{[]string{"serve", "--help"}, "--advertise"},
	} {
		var out, stderr bytes.Buffer
		runWithElevation(context.Background(), tc.argv, &out, &stderr, func(instance.Layout, []string, io.Writer) error {
			t.Fatalf("unexpected elevation for %v", tc.argv)
			return nil
		})
		if !strings.Contains(out.String()+stderr.String(), tc.want) {
			t.Fatal(tc.argv, tc.want, out.String(), stderr.String())
		}
	}
}

func TestLocalInstallReadsManifestAndOSPackagesWithoutHTTP(t *testing.T) {
	var requests atomic.Int32
	useMediaFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	})
	local := t.TempDir()
	if err := os.Mkdir(filepath.Join(local, "os-pkgs"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := core.BundledManifest()
	if err != nil {
		t.Fatal(err)
	}
	for i := range m.Packages {
		m.Packages[i].MinGlibc = ""
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"install", "dm8", "--dry-run", "--local-dir", local, "--mirror", "http://example.com", "--root", t.TempDir()}
	code, out, stderr := run(t, args...)
	if code != 0 || !strings.Contains(out, "dm8-linux-") || requests.Load() != 0 {
		t.Fatal(code, out, stderr, requests.Load())
	}
	pkg := filepath.Join(local, "os-pkgs", "runtime.rpm")
	if err := os.WriteFile(pkg, []byte("malicious"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := core.Probe("")
	family := host.Family
	if family == "" {
		family = "rpm"
	}
	if family == "debian" {
		if err := os.Rename(pkg, filepath.Join(local, "os-pkgs", "runtime.deb")); err != nil {
			t.Fatal(err)
		}
		pkg = "runtime.deb"
	} else {
		pkg = "runtime.rpm"
	}
	manifest := fmt.Sprintf(`{"schema":1,"os_family":%q,"arch":%q,"packages":[{"file":%q,"size":9,"sha256":%q}]}`,
		family, host.Arch, pkg, strings.Repeat("a", 64))
	if err := os.WriteFile(filepath.Join(local, "os-pkgs", "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = run(t, args...)
	if code != 1 || !strings.Contains(stderr, pkg) || requests.Load() != 0 {
		t.Fatal(code, stderr, requests.Load())
	}
}
