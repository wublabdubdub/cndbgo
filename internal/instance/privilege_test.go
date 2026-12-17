package instance

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

func TestElevationSkipsAndRejectsBeforeLookup(t *testing.T) {
	for _, tc := range []struct {
		name, goos, sentinel string
		euid                 int
		layout               Layout
		want                 string
	}{
		{name: "root", goos: "linux"},
		{name: "root after sudo", goos: "linux", sentinel: "1"},
		{name: "isolated", goos: "linux", euid: 1000, layout: Layout{Root: "/isolated"}},
		{name: "non-Linux", goos: "darwin", euid: 1000, want: string(productionPrivilegeError)},
		{name: "sentinel", goos: "linux", euid: 1000, sentinel: "1", want: "仍未以 root 运行"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			e := elevation{
				goos: tc.goos, euid: func() int { return tc.euid },
				lookupEnv: func(string) (string, bool) { return tc.sentinel, tc.sentinel != "" },
				lookPath:  func(string) string { t.Fatal("looked up sudo"); return "" },
			}
			err := e.run(tc.layout, []string{"stop", "dm8"}, &stderr)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) || stderr.Len() != 0 {
				t.Fatalf("error = %v, stderr = %q", err, stderr.String())
			}
		})
	}
}

func TestElevationSudo(t *testing.T) {
	dir := t.TempDir()
	realExe := filepath.Join(dir, "cndbgo")
	link := filepath.Join(dir, "cli")
	if err := os.WriteFile(realExe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realExe, link); err != nil {
		t.Fatal(err)
	}
	realExe, err := filepath.EvalSymlinks(realExe)
	if err != nil {
		t.Fatal(err)
	}
	wantEnv := []string{
		"CNDBGO_MIRROR=https://example.test/path", "CNDBGO_DOWNLOAD_THREADS=8", "NO_COLOR=", "TERM=xterm",
		"LANG=zh_CN.UTF-8", "LC_ALL=C", "LC_CTYPE=C.UTF-8", "HTTP_PROXY=http://proxy", "HTTPS_PROXY=http://proxy",
		"NO_PROXY=localhost", "http_proxy=http://proxy", "https_proxy=http://proxy", "no_proxy=localhost",
	}
	values := map[string]string{
		"PATH": "/untrusted", "LD_PRELOAD": "lib.so", "LD_LIBRARY_PATH": "/untrusted", "GCONV_PATH": "/untrusted",
		"BASH_ENV": "/untrusted/env", "ENV": "/untrusted/env", ElevationEnv: "0", "CNDBGO_HOME": "/untrusted",
	}
	for _, item := range wantEnv {
		key, value, _ := strings.Cut(item, "=")
		values[key] = value
	}
	const sudo = "/usr/bin/sudo"
	argv := []string{"install", "dm8", "--local-dir", "local media", "--license-file=../fixture.key", "--license-dir", "../other"}
	execFailure := errors.New("exec fixture failure")
	for _, tc := range []struct {
		name                    string
		noPass, tty, missing    bool
		exeErr, execErr         error
		wantExec, wantTTYPrompt bool
		wantNotice              string
	}{
		{name: "passwordless", noPass: true, wantExec: true},
		{name: "passwordless with TTY", noPass: true, tty: true, wantExec: true},
		{name: "password with TTY", tty: true, wantExec: true, wantTTYPrompt: true},
		{name: "password without TTY", wantNotice: "缺少免密 sudo 权限，且标准输入不是交互终端"},
		{name: "missing sudo", missing: true, wantNotice: "未找到 sudo"},
		{name: "executable error", exeErr: os.ErrNotExist},
		{name: "exec error", noPass: true, execErr: execFailure, wantExec: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			var probed, executed bool
			e := elevation{
				goos: "linux", euid: func() int { return 1000 },
				lookupEnv: func(key string) (string, bool) { v, ok := values[key]; return v, ok },
				lookPath: func(name string) string {
					if name != "sudo" {
						t.Fatalf("lookup %s", name)
					}
					if tc.missing {
						return ""
					}
					return sudo
				},
				executable: func() (string, error) { return link, tc.exeErr },
				canNoPass: func(path string, env []string) bool {
					probed = true
					if path != sudo || !slices.Equal(env, wantEnv) {
						t.Fatalf("probe path = %q, env = %v", path, env)
					}
					return tc.noPass
				},
				isTTY: func() bool { return tc.tty },
				exec: func(path string, args, env []string) error {
					executed = true
					wantArgs := []string{sudo}
					if !tc.tty {
						wantArgs = append(wantArgs, "-n")
					}
					wantArgs = append(wantArgs, "--", "/usr/bin/env", "--", ElevationEnv+"=1")
					wantArgs = append(wantArgs, wantEnv...)
					wantArgs = append(wantArgs, realExe)
					wantArgs = append(wantArgs, argv...)
					if path != sudo || !slices.Equal(args, wantArgs) || !slices.Equal(env, wantEnv) {
						t.Fatalf("exec path = %q, args = %v, env = %v", path, args, env)
					}
					return tc.execErr
				},
			}
			err := e.run(Layout{}, argv, &stderr)
			if probed != (!tc.missing && tc.exeErr == nil) || executed != tc.wantExec {
				t.Fatalf("probed = %t, executed = %t", probed, executed)
			}
			wantStderr := ""
			if tc.wantTTYPrompt {
				wantStderr = "  → 需要管理员权限，正在通过 sudo 提权执行\n"
			}
			if stderr.String() != wantStderr {
				t.Fatalf("stderr = %q", stderr.String())
			}
			switch {
			case tc.wantNotice != "":
				var notice *core.Notice
				if !errors.As(err, &notice) || !strings.Contains(notice.Title, tc.wantNotice) ||
					!strings.Contains(notice.Error(), "切换到 root") || !strings.Contains(notice.Error(), "--root ~/cndbgo") ||
					!strings.Contains(notice.Error(), "配置") || tc.missing && !strings.Contains(notice.Error(), "安装 sudo") {
					t.Fatalf("expected privilege guidance, got %v", err)
				}
			case tc.exeErr != nil:
				if !errors.Is(err, tc.exeErr) || !strings.Contains(err.Error(), "可执行文件路径") {
					t.Fatalf("error = %v", err)
				}
			case tc.execErr != nil:
				if !errors.Is(err, tc.execErr) || !strings.Contains(err.Error(), "无法执行 sudo") {
					t.Fatalf("error = %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestLoginFieldsPrivilegeHints(t *testing.T) {
	for _, tc := range []struct {
		name, sudoUser, executor string
		euid                     int
		sudo, isolated           bool
	}{
		{name: "native root", executor: "root"},
		{name: "sudo from root", sudoUser: "root", executor: "root"},
		{name: "sudo from user", sudoUser: "operator", sudo: true},
		{name: "ordinary user status", euid: 1000, sudo: true},
		{name: "isolated", euid: 1000, sudoUser: "operator", executor: "当前用户", isolated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, client := range []struct {
				db, auth, edition, suffix string
				passfile                  bool
			}{
				{db: tuner.Vastbase, auth: "socket", suffix: " -r"},
				{db: tuner.DM8, auth: "os", suffix: " / as sysdba"},
				{db: tuner.HighGo, auth: "pgpass", edition: "see"},
				{db: tuner.HighGo, edition: "see", passfile: true},
				{db: tuner.Kingbase, auth: "trust"},
				{db: tuner.HighGo, auth: "trust", edition: "enterprise", passfile: true},
			} {
				if tc.isolated && client.db == tuner.HighGo && client.auth == "" {
					continue // Legacy passfile detection applies only to the production layout.
				}
				t.Run(client.db+"/"+client.auth, func(t *testing.T) {
					l := testLayout(t)
					if !tc.isolated {
						l.Root = ""
					}
					i := New(l, client.db, &Record{LocalAuth: client.auth, Tuning: tuner.Result{Edition: client.edition}})
					name := core.Clients[client.db]
					link := filepath.Join(l.Links, name)
					put(t, i.ClientEntry(), "managed launcher", 0o755)
					if err := os.MkdirAll(l.Links, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(i.ClientEntry(), link); err != nil {
						t.Fatal(err)
					}
					if client.passfile {
						put(t, l.PGPass, "fixture passfile", 0o600)
					}
					cmd := name
					if tc.isolated {
						cmd = ShellQuote(i.ClientEntry())
					}
					note := tc.executor + " 免密直连"
					if tc.sudo {
						if client.auth == "trust" {
							note = "本机免密直连"
						} else {
							cmd = "sudo " + ShellQuote(link)
							note = "root / sudo 免密直连"
						}
					}
					switch client.db {
					case tuner.Vastbase:
						if tc.sudo {
							note += " · 亦可 sudo su - cndbgovb"
						} else {
							note += " · 亦可 su - cndbgovb"
						}
					case tuner.DM8:
						note += "（直接执行 " + cmd + " 亦可）"
					}
					login := i.loginFields(false, tc.euid, tc.sudoUser)[0]
					if login.Value != cmd+client.suffix || login.Note != note {
						t.Fatalf("login = %+v, want command %q and note %q", login, cmd+client.suffix, note)
					}
					if tc.sudo && tc.sudoUser != "" {
						t.Setenv("SUDO_USER", tc.sudoUser)
						if got := i.LoginFields(false)[0]; got != login {
							t.Fatalf("login with SUDO_USER = %+v, want %+v", got, login)
						}
					}
				})
			}
		})
	}
}
