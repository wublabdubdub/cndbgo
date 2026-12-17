package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wublabdubdub/cndbgo"
	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
)

func TestReleaseEndToEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("isolated --root installs require a non-root account")
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "cndbgo")
	command := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-trimpath", "-ldflags=-s -w", "-o", cli, "./cmd/cndbgo")
	command.Dir = root
	command.Env = bootstrap.Environment(os.Environ(), map[string]string{"CGO_ENABLED": "0", "GOOS": runtime.GOOS, "GOARCH": runtime.GOARCH})
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}

	t.Run("bootstrap_HTTP", func(t *testing.T) {
		listener := loopback(t, "127.0.0.1:0")
		site := releaseFixture(t, cli)
		var binaries atomic.Int32
		handler := http.FileServer(http.Dir(site))
		server := &httptest.Server{
			Listener: listener,
			Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/dist/"+releaseName {
					binaries.Add(1)
				}
				handler.ServeHTTP(w, request)
			})},
		}
		server.Start()
		defer server.Close()
		installation := testBootstrap(t, root, server.URL, nil)
		if binaries.Load() != 1 {
			t.Fatalf("expected one binary download, got %d", binaries.Load())
		}
		server.Close()
		checkOfflineCatalog(t, installation, server.URL)
	})

	t.Run("bootstrap_local_transport", func(t *testing.T) {
		site := releaseFixture(t, cli)
		tools := t.TempDir()
		requests := filepath.Join(tools, "requests")
		script := `#!/bin/sh
set -eu
out= url=
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) out=$2; shift ;;
        http://*|https://*) url=$1 ;;
    esac
    shift
done
[ -n "$out" ] && [ -n "$url" ]
path=${url#*://}
path=/${path#*/}
printf '%s\n' "$path" >> "$FIXTURE_REQUESTS"
item=$FIXTURE_SITE$path
[ -f "$item" ] || { printf '404\n' >&2; exit 22; }
cp -- "$item" "$out"
`
		write(t, filepath.Join(tools, "curl"), []byte(script), 0o755)
		source := "http://127.0.0.1:1"
		env := map[string]string{
			"PATH": tools + ":" + os.Getenv("PATH"), "FIXTURE_SITE": site, "FIXTURE_REQUESTS": requests,
		}
		installation := testBootstrap(t, root, source, env)
		data, err := os.ReadFile(requests)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(data), "/dist/"+releaseName+"\n") != 1 {
			t.Fatalf("expected one binary fetch, got:\n%s", data)
		}
		current := filepath.Join(installation, "opt", "cndbgo", ".release", "current")
		before, err := os.Readlink(current)
		if err != nil {
			t.Fatal(err)
		}
		fakeDigest := sha256.Sum256([]byte("a different release"))
		write(t, filepath.Join(site, "dist", releaseName+".sha256"), fmt.Appendf(nil, "%x  %s\n", fakeDigest, releaseName), 0o644)
		command := exec.Command("bash", filepath.Join(root, "server", "www", "get"), "--root", installation, "--mirror", source, "cli")
		command.Env = bootstrap.Environment(os.Environ(), env)
		if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "SHA256 校验失败") {
			t.Fatalf("corrupted replacement was accepted: %v\n%s", err, output)
		}
		if after, err := os.Readlink(current); err != nil || after != before {
			t.Fatalf("previous release was displaced: %q, %v", after, err)
		}
		checkOfflineCatalog(t, installation, source)
		write(t, filepath.Join(site, "dist", releaseName+".sha256"), []byte(before+"  "+releaseName+"\n"), 0o644)

		t.Run("occupied_command_path", func(t *testing.T) {
			isolated := t.TempDir()
			entry := filepath.Join(isolated, "usr", "local", "bin", "cndbgo")
			const existing = "unmanaged command"
			write(t, entry, []byte(existing), 0o755)
			out := run(t, env, "bash", filepath.Join(root, "server", "www", "get"), "--root", isolated, "--mirror", source, "cli")
			target := filepath.Join(isolated, "opt", "cndbgo", ".release", "current", "bin", "cndbgo")
			checkBootstrapWelcome(t, out, target, source, true)
			if data, err := os.ReadFile(entry); err != nil || string(data) != existing {
				t.Fatalf("unmanaged command changed: %q, %v", data, err)
			}
		})
		t.Run("welcome_fallback", func(t *testing.T) {
			legacy := []byte("#!/bin/sh\nprintf 'unknown welcome command\\n' >&2\nexit 2\n")
			write(t, filepath.Join(site, "dist", releaseName), legacy, 0o755)
			write(t, filepath.Join(site, "dist", releaseName+".sha256"), fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(legacy), releaseName), 0o644)
			isolated := t.TempDir()
			out := run(t, env, "bash", filepath.Join(root, "server", "www", "get"), "--root", isolated, "--mirror", source, "cli")
			if !strings.Contains(out, "cndbgo CLI 已就绪") || !strings.Contains(out, filepath.Join(isolated, "usr", "local", "bin", "cndbgo")) ||
				!strings.Contains(out, "install dm8") || strings.Contains(out, "unknown welcome command") {
				t.Fatal(out)
			}
		})
	})

	t.Run("four_database_offline_lifecycle", func(t *testing.T) {
		testFourDatabases(t, cli, false)
	})
	t.Run("standalone_bundle", func(t *testing.T) {
		testStandaloneBundle(t, cli)
	})
	t.Run("four_database_TCP_lifecycle", func(t *testing.T) {
		testFourDatabases(t, cli, true)
	})
}

func testStandaloneBundle(t *testing.T, cli string) {
	t.Helper()
	dir, tools := t.TempDir(), t.TempDir()
	repo, dest, root := filepath.Join(dir, "source"), filepath.Join(dir, "bundle"), filepath.Join(dir, "root")
	name := "cndbgo-linux-" + runtime.GOARCH
	binary, err := os.ReadFile(cli)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(repo, "dist", name), binary, 0o755)
	write(t, filepath.Join(repo, "dist", name+".sha256"), fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(binary), name), 0o644)
	m, err := core.BundledManifest()
	if err != nil {
		t.Fatal(err)
	}
	media := []byte("standalone offline test media")
	for n := range m.Packages {
		pkg := &m.Packages[n]
		if pkg.Engine != "dm8" || pkg.Arch != runtime.GOARCH || !pkg.Match.Generic {
			continue
		}
		size, digest := int64(len(media)), fmt.Sprintf("%x", sha256.Sum256(media))
		pkg.Size, pkg.SHA256, pkg.MinGlibc = &size, &digest, ""
		write(t, filepath.Join(repo, pkg.Path), media, 0o644)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(repo, "manifest.json"), raw, 0o644)
	write(t, filepath.Join(dir, "deps", "runtime.rpm"), []byte("fixture package"), 0o644)
	log := filepath.Join(dir, "attempts")
	for _, tool := range []string{"curl", "wget", "sudo"} {
		write(t, filepath.Join(tools, tool), []byte("#!/bin/sh\nprintf '%s\\n' \"$0\" >> \"$FIXTURE_LOG\"\nexit 1\n"), 0o755)
	}
	if runtime.GOOS != "linux" {
		// Exercise the Linux-only shell entry with the host Go fixture binary.
		write(t, filepath.Join(tools, "uname"), []byte("#!/bin/sh\n[ \"$1\" != -s ] || { echo Linux; exit; }\nexec /usr/bin/uname \"$@\"\n"), 0o755)
	}
	env := map[string]string{
		"PATH": tools + ":" + os.Getenv("PATH"), "CNDBGO_HOME": "", "CNDBGO_MIRROR": "http://127.0.0.1:1", "FIXTURE_LOG": log,
	}
	run(t, env, cli, "bundle", "create", "dm8", "--os", "rocky:9", "--local-dir", repo, "--os-pkgs-dir", filepath.Join(dir, "deps"), "-o", dest)
	if out := run(t, env, cli, "bundle", "verify", dest); !strings.Contains(out, "离线包校验通过") {
		t.Fatal(out)
	}
	script := filepath.Join(dest, "install.sh")
	if out := run(t, env, "bash", script, "cli", "--root", root); !strings.Contains(out, "CLI 已就绪") {
		t.Fatal(out)
	}
	entry := filepath.Join(root, "usr", "local", "bin", "cndbgo")
	out := run(t, env, entry, "list", "--json", "--os", "rocky:9")
	if !strings.Contains(out, "\"manifest_source\": \"cache\"") || !strings.Contains(out, "dm8-linux-") {
		t.Fatal(out)
	}
	if out := run(t, env, entry, "status"); !strings.Contains(out, "0/4 运行中") {
		t.Fatal(out)
	}
	if runtime.GOOS != "linux" || core.Probe("").Family == "rhel9" {
		if out := run(t, env, "bash", script, "all", "--root", root, "--dry-run"); !strings.Contains(out, "仅预览") {
			t.Fatal(out)
		}
	}
	binary[0] ^= 1
	write(t, filepath.Join(dest, "dist", name), binary, 0o755)
	cmd := exec.Command("bash", script, "cli", "--root", root)
	cmd.Env = bootstrap.Environment(os.Environ(), env)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "SHA256 校验失败") {
		t.Fatalf("tampered offline executable accepted: %v %s", err, out)
	}
	if data, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("offline commands invoked curl, wget or sudo: %v %s", err, data)
	}
}

func TestBootstrapSudo(t *testing.T) {
	script, err := os.ReadFile(filepath.Join("..", "server", "www", "get"))
	if err != nil {
		t.Fatal(err)
	}
	// Redirect the two production destinations in the test copy only.
	fixture := string(script)
	for _, path := range []string{"/opt/cndbgo", "/usr/local/bin"} {
		original := `"$root` + path + `"`
		if strings.Count(fixture, original) != 1 {
			t.Fatalf("bootstrap fixture cannot redirect %s", path)
		}
		fixture = strings.Replace(fixture, original, `"$FIXTURE_ROOT`+path+`"`, 1)
	}
	const binary = "cndbgo-linux-amd64"
	const mirror = "https://mirror.example"
	cli := []byte(`#!/bin/sh
set -eu
[ "$FIXTURE_SUDO_ACTIVE" = yes ]
[ "$CNDBGO_MIRROR" = https://mirror.example ]
[ "${NO_COLOR+x}" = x ]
[ "$1" = welcome ] && [ "$2" = --entry ]
printf '%s\n' "sudo welcome $3"
`)
	const sudoStub = `#!/bin/sh
set -eu
printf 'sudo %s\n' "$*" >> "$FIXTURE_LOG"
if [ "$*" = '-n true' ]; then
    [ "$FIXTURE_PASSWORDLESS" = yes ]
    exit
fi
[ "$1" = -n ] && [ "$2" = -- ]
shift 2
export FIXTURE_SUDO_ACTIVE=yes
if [ "$FIXTURE_CORRUPT_STAGE" = yes ] && [ "$1" = tee ]; then
    case "$3" in
        */bin/.get.*/cndbgo)
            cat >/dev/null
            printf 'changed after download\n' > "$3"
            exit 0 ;;
    esac
fi
exec "$@"
`
	const curlStub = `#!/bin/sh
set -eu
[ -z "${FIXTURE_SUDO_ACTIVE:-}" ]
out= url=
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) out=$2; shift ;;
        https://*) url=$1 ;;
    esac
    shift
done
case "$out" in "$TMPDIR"/cndbgo-get.*/*) ;; *) exit 2 ;; esac
path=/${url#https://mirror.example/}
printf 'download %s\n' "$path" >> "$FIXTURE_LOG"
cp -- "$FIXTURE_SITE$path" "$out"
`
	for _, tc := range []struct {
		name, passwordless, corruptStage string
		corruptDownload                  bool
		failure                          string
	}{
		{name: "passwordless", passwordless: "yes"},
		{name: "no_TTY", failure: "当前普通用户缺少免密 sudo 权限，且无交互终端可输入密码"},
		{name: "invalid_download", passwordless: "yes", corruptDownload: true, failure: "二进制 SHA256 校验失败"},
		{name: "invalid_staging_copy", passwordless: "yes", corruptStage: "yes", failure: "待发布二进制 SHA256 校验失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, tools, tmp := t.TempDir(), t.TempDir(), t.TempDir()
			root := filepath.Join(dir, "system")
			site := filepath.Join(dir, "site")
			log := filepath.Join(dir, "steps")
			entry := filepath.Join(root, "usr/local/bin/cndbgo")
			prefix := filepath.Join(root, "opt/cndbgo")
			release := filepath.Join(prefix, ".release")
			get := filepath.Join(dir, "get")
			write(t, get, []byte(fixture), 0o644)
			write(t, filepath.Join(tools, "id"), []byte("#!/bin/sh\nprintf '1000\n'\n"), 0o755)
			write(t, filepath.Join(tools, "uname"), []byte("#!/bin/sh\ncase $1 in -s) printf 'Linux\n';; -m) printf 'x86_64\n';; esac\n"), 0o755)
			write(t, filepath.Join(tools, "sudo"), []byte(sudoStub), 0o755)
			write(t, filepath.Join(tools, "curl"), []byte(curlStub), 0o755)
			if runtime.GOOS == "darwin" {
				write(t, filepath.Join(tools, "mv"), []byte("#!/bin/sh\n[ \"$1\" = -fT ] || exit 2\nshift\nexec /bin/mv -fh \"$@\"\n"), 0o755)
			}
			artifact := cli
			if tc.corruptDownload {
				artifact = []byte("unverified download")
			}
			write(t, filepath.Join(site, "dist", binary), artifact, 0o755)
			digest := fmt.Sprintf("%x", sha256.Sum256(cli))
			write(t, filepath.Join(site, "dist", binary+".sha256"), []byte(digest+"  "+binary+"\n"), 0o644)
			write(t, filepath.Join(site, "manifest.json"), []byte(cndbgo.ManifestJSON), 0o644)
			env := map[string]string{
				"PATH": tools + ":" + os.Getenv("PATH"), "CNDBGO_HOME": "", "NO_COLOR": "", "TMPDIR": tmp,
				"CNDBGO_TEST_TTY": "no", "FIXTURE_ROOT": root, "FIXTURE_SITE": site, "FIXTURE_LOG": log,
				"FIXTURE_PASSWORDLESS": tc.passwordless, "FIXTURE_CORRUPT_STAGE": tc.corruptStage, "FIXTURE_SUDO_ACTIVE": "",
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", get, "--mirror", mirror, "cli")
			cmd.Env = bootstrap.Environment(os.Environ(), env)
			output, err := cmd.CombinedOutput()
			data, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatalf("sudo log: %v\n%s", readErr, output)
			}
			steps := string(data)
			if tc.failure != "" {
				if err == nil || !strings.Contains(string(output), tc.failure) || strings.Contains(string(output), "sudo welcome") {
					t.Fatalf("exit = %v\n%s\n%s", err, output, steps)
				}
				if tc.passwordless != "yes" && (steps != "sudo -n true\n" || !strings.Contains(string(output), "--root ~/cndbgo") ||
					!strings.Contains(string(output), mirror+"/get | sudo bash -s cli") || !strings.Contains(string(output), "切换到 root")) {
					t.Fatalf("noninteractive guidance:\n%s\n%s", output, steps)
				}
				if tc.corruptDownload && strings.Contains(steps, "sudo -n --") {
					t.Fatalf("system operations before verification:\n%s", steps)
				}
				if _, err := os.Lstat(entry); !os.IsNotExist(err) {
					t.Fatalf("entry was published despite failure: %v", err)
				}
			} else {
				if err != nil || !strings.Contains(string(output), "sudo welcome "+entry) {
					t.Fatalf("exit = %v\n%s\n%s", err, output, steps)
				}
				checksum := strings.Index(steps, "download /dist/"+binary+".sha256\n")
				download := strings.Index(steps, "download /dist/"+binary+"\n")
				mkdir := strings.Index(steps, "sudo -n -- mkdir -p")
				if checksum < 0 || download <= checksum || mkdir <= download ||
					!strings.Contains(steps, "sudo -n -- mv -fT -- "+filepath.Join(release, digest, "bin/.get.")) ||
					!strings.Contains(steps, "sudo -n -- /usr/bin/env -- CNDBGO_MIRROR="+mirror+" NO_COLOR=") {
					t.Fatalf("unexpected bootstrap steps:\n%s", steps)
				}
				destination, err := filepath.EvalSymlinks(entry)
				if err != nil || destination != filepath.Join(release, digest, "bin/cndbgo") {
					t.Fatalf("CLI destination = %q, %v", destination, err)
				}
				for name, want := range map[string]string{"manifest.json": cndbgo.ManifestJSON, "mirror": mirror + "\n"} {
					data, err := os.ReadFile(filepath.Join(prefix, ".state", name))
					if err != nil || string(data) != want {
						t.Fatalf("invalid cached %s: %v", name, err)
					}
				}
			}
			if _, err := os.Lstat(filepath.Join(release, ".get-lock")); !os.IsNotExist(err) {
				t.Fatalf("release lock remains: %v", err)
			}
			if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
				t.Fatalf("user scratch remains: %v, %v", entries, err)
			}
		})
	}
}

const releaseName = "cndbgo-fixture"

func loopback(t *testing.T, address string) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", address)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("loopback listening unavailable: %v", err)
	}
	if err != nil {
		t.Fatalf("listen on %s: %v", address, err)
	}
	return listener
}

func write(t *testing.T, file string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, mode); err != nil {
		t.Fatal(err)
	}
}

func releaseFixture(t *testing.T, cli string) string {
	t.Helper()
	site := t.TempDir()
	data, err := os.ReadFile(cli)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(site, "dist", releaseName)
	write(t, binary, data, 0o755)
	write(t, binary+".sha256", fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(data), releaseName), 0o644)
	write(t, filepath.Join(site, "manifest.json"), []byte(cndbgo.ManifestJSON), 0o644)
	return site
}

func run(t *testing.T, env map[string]string, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = bootstrap.Environment(os.Environ(), env)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, output)
	}
	return string(output)
}

func testBootstrap(t *testing.T, workspace, source string, env map[string]string) string {
	t.Helper()
	root := t.TempDir()
	prefix := filepath.Join(root, "opt", "cndbgo")
	release := filepath.Join(prefix, ".release")
	write(t, filepath.Join(prefix, ".runtime", "old", "legacy"), []byte("legacy"), 0o600)
	write(t, filepath.Join(release, "v0.1", "bin", "cndbgo"), []byte("old"), 0o755)
	if err := os.Symlink("v0.1", filepath.Join(release, "current")); err != nil {
		t.Fatal(err)
	}
	if env == nil {
		env = map[string]string{}
	}
	env["CNDBGO_TEST_BINARY_NAME"] = releaseName
	env["CNDBGO_HOME"], env["CNDBGO_MIRROR"] = "", ""
	script := filepath.Join(workspace, "server", "www", "get")
	entry := filepath.Join(root, "usr", "local", "bin", "cndbgo")
	for i := range 2 {
		out := run(t, env, "bash", script, "--root", root, "--mirror", source, "cli")
		checkBootstrapWelcome(t, out, entry, source, i == 0)
	}
	for _, name := range []string{filepath.Join(prefix, ".runtime"), filepath.Join(release, "v0.1"), filepath.Join(release, ".get-lock")} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Fatalf("legacy entry remains %s: %v", name, err)
		}
	}
	entries, err := os.ReadDir(release)
	if err != nil || len(entries) != 2 {
		t.Fatalf("release contains unexpected files: %v, %v", entries, err)
	}
	resolved, err := filepath.EvalSymlinks(entry)
	if err != nil || !strings.HasPrefix(resolved, release+string(os.PathSeparator)) {
		t.Fatalf("invalid CLI link %q: %v", resolved, err)
	}
	info, err := os.Stat(entry)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("invalid CLI permissions %v: %v", info, err)
	}
	state := filepath.Join(prefix, ".state")
	data, err := os.ReadFile(filepath.Join(state, "manifest.json"))
	if err != nil || string(data) != cndbgo.ManifestJSON {
		t.Fatalf("raw manifest not published: %v", err)
	}
	data, err = os.ReadFile(filepath.Join(state, "mirror"))
	if err != nil || string(data) != source+"\n" {
		t.Fatalf("mirror record %q: %v", data, err)
	}
	return root
}

func checkBootstrapWelcome(t *testing.T, out, entry, source string, downloaded bool) {
	t.Helper()
	const download = "  → 下载 cndbgo 静态二进制\n"
	const readyPrefix = "  ✓ cndbgo v" + core.Version + " CLI 已就绪"
	prefix := readyPrefix
	if downloaded {
		prefix = download + prefix
	}
	if !strings.HasPrefix(out, prefix) || strings.Count(out, download) > 1 || strings.Contains(out, "SHA256") || strings.Contains(out, "\x1b") {
		t.Fatalf("bootstrap output (downloaded=%t):\n%s", downloaded, out)
	}
	var title strings.Builder
	for _, line := range strings.Split(strings.TrimPrefix(out, download), "\n") {
		if strings.HasPrefix(line, "  ╵") || strings.HasPrefix(line, "  │") {
			break
		}
		title.WriteString(strings.TrimSpace(line))
	}
	if !strings.Contains(title.String(), entry) || !strings.Contains(title.String(), "· "+runtime.GOARCH+" ·") {
		t.Fatalf("welcome entry or host missing: %s", title.String())
	}
	for _, want := range []string{source + "（介质清单已缓存至本地，离线可查）", "支持数据库", "常用安装", "日常管理", "--root", "-v8"} {
		if !strings.Contains(out, want) {
			t.Errorf("welcome missing %q:\n%s", want, out)
		}
	}
}

func checkOfflineCatalog(t *testing.T, root, source string) {
	t.Helper()
	entry := filepath.Join(root, "usr", "local", "bin", "cndbgo")
	// No root flag or environment override. The executable derives its install root.
	out := run(t, map[string]string{"CNDBGO_HOME": "", "CNDBGO_MIRROR": ""}, entry, "list", "--json")
	var result struct {
		Mirror   string `json:"mirror"`
		Source   string `json:"manifest_source"`
		Location string `json:"manifest_location"`
		Engines  []any  `json:"engines"`
	}
	if err := json.NewDecoder(strings.NewReader(out)).Decode(&result); err != nil {
		t.Fatalf("list output: %v\n%s", err, out)
	}
	want := filepath.Join(root, "opt", "cndbgo", ".state", "manifest.json")
	if result.Mirror != source || result.Source != "cache" || result.Location != want || len(result.Engines) != 4 {
		t.Fatalf("did not use the local cache: %#v", result)
	}
}

func copyExecutable(to string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
