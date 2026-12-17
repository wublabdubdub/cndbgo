package bootstrap

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestPackageManagerPriorityAndT64(t *testing.T) {
	if name := DetectManager(func(s string) string {
		if s == "apt-get" || s == "dnf" {
			return s
		}
		return ""
	}); name != "dnf" {
		t.Fatal(name)
	}
	cache := t.TempDir()
	if err := os.WriteFile(filepath.Join(cache, "repo_Packages"), []byte("cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	p := &PackageManager{Name: "apt-get", Lookup: func(s string) string { return s }, APTLists: cache}
	p.Runner = func(_ context.Context, program string, args []string, _ CommandOptions) ([]byte, error) {
		calls = append(calls, program+" "+strings.Join(args, " "))
		switch program {
		case "dpkg-query":
			if slices.Contains(args, "libaio1t64") {
				return []byte("installed"), nil
			}
			if slices.Contains(args, "libicu[0-9]*") {
				return []byte("installed libicu72\ninstalled libicu76\n"), nil
			}
		case "apt-cache":
			if slices.Contains(args, "libreadline8t64") {
				return []byte("Package: libreadline8t64\n"), nil
			}
		case "apt-get":
			return nil, nil
		}
		return nil, errors.New("not installed")
	}
	p.PrepareEngine(context.Background(), "vastbase", io.Discard)
	var install string
	for _, line := range calls {
		if strings.HasPrefix(line, "apt-get") {
			install = line
		}
	}
	if !strings.Contains(install, "--no-install-recommends install") || !strings.Contains(install, "libreadline8t64") ||
		!strings.Contains(install, "libicu76") || strings.Contains(install, "libaio1") {
		t.Fatal(calls)
	}
	if got := MissingSONAMEs("  libaio.so.1 => not found\n libicuuc.so.74 => not found\n x.so.2 => /lib/x.so.2\n libaio.so.1 => not found\n"); !reflect.DeepEqual(got, []string{"libaio.so.1", "libicuuc.so.74"}) {
		t.Fatal(got)
	}
}

func TestLinkLibAIONeverReplacesInstanceOrSystemFiles(t *testing.T) {
	root := t.TempDir()
	system, local := filepath.Join(root, "system"), filepath.Join(root, "local")
	if err := os.Mkdir(system, 0o700); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(system, "libaio.so.1t64")
	if err := os.WriteFile(lib, []byte("system"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LinkLibAIO(local, lib); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(local, "libaio.so.1")
	if target, err := os.Readlink(dst); err != nil || target != lib {
		t.Fatalf("%s %v", target, err)
	}
	if _, err := os.Lstat(filepath.Join(system, "libaio.so.1")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("vendor"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LinkLibAIO(local, lib); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "vendor" {
		t.Fatal(string(data))
	}
}

func TestKDFShimProbeAndCompilerFallback(t *testing.T) {
	for _, arch := range []string{"arm64", "amd64"} {
		t.Run(arch, func(t *testing.T) {
			app := t.TempDir()
			var compiled bool
			o := NewOpenSSL()
			o.Arch = arch
			o.Crypto11 = func() string { return "/usr/lib/libcrypto.so.1.1" }
			o.Tool = func(s string) string {
				if s == "gcc" {
					return "/fixture/gcc"
				}
				return ""
			}
			o.Runner = func(_ context.Context, name string, args []string, opts CommandOptions) ([]byte, error) {
				if strings.HasSuffix(name, "gcc") {
					compiled = true
					for i, arg := range args {
						if arg == "-o" {
							return nil, os.WriteFile(args[i+1], []byte("compiled"), 0o755)
						}
					}
					t.Fatal(args)
				}
				if !slices.Contains(opts.Env, "LD_LIBRARY_PATH=/vendor/lib") {
					t.Fatal(opts.Env)
				}
				for _, env := range opts.Env {
					if path, found := strings.CutPrefix(env, "LD_PRELOAD="); found && path != "" {
						if info, err := os.Stat(path); err != nil || info.Size() == 0 {
							t.Fatalf("%v %v", info, err)
						}
						return nil, nil
					}
				}
				return []byte("undefined symbol: EVP_KDF_ctrl"), errors.New("loader")
			}
			path, err := o.PrepareKDF(context.Background(), app, "/fixture/initdb", CommandOptions{Env: []string{"LD_LIBRARY_PATH=/vendor/lib"}}, nil)
			if err != nil || path != filepath.Join(app, ShimRelative) || compiled != (arch == "amd64") {
				t.Fatalf("%s %v compiled=%v", path, err, compiled)
			}
		})
	}
}

func TestHealOpenSSLRollsBackAndKeepsVendorSM4(t *testing.T) {
	for _, succeeds := range []bool{false, true} {
		root := t.TempDir()
		lib := filepath.Join(root, "lib")
		if err := os.Mkdir(lib, 0o700); err != nil {
			t.Fatal(err)
		}
		crypto := filepath.Join(lib, "libcrypto.so.1.1")
		ssl := filepath.Join(lib, "libssl.so.1.1")
		sm4 := filepath.Join(lib, "libsm4.so")
		for _, name := range []string{crypto, sm4} {
			if err := os.WriteFile(name, []byte(name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(filepath.Base(crypto), ssl); err != nil {
			t.Fatal(err)
		}
		o := NewOpenSSL()
		o.Crypto11 = func() string { return "/fixture/system" }
		o.Runner = func(_ context.Context, _ string, _ []string, _ CommandOptions) ([]byte, error) {
			if _, err := os.Lstat(crypto); err == nil {
				return []byte("OPENSSL_1_1_1 not found"), errors.New("loader")
			}
			if succeeds {
				return nil, nil
			}
			return []byte("still failing"), errors.New("loader")
		}
		err := o.HealBundledOpenSSLConflict(context.Background(), root, filepath.Join(root, "bin/initdb"), lib, CommandOptions{})
		if (err == nil) != succeeds {
			t.Fatal(err)
		}
		if _, err := os.Stat(sm4); err != nil {
			t.Fatal(err)
		}
		if succeeds {
			ssl = filepath.Join(lib, OpenSSLBackup, filepath.Base(ssl))
		}
		if target, err := os.Readlink(ssl); err != nil || target != filepath.Base(crypto) {
			t.Fatalf("%q %v", target, err)
		}
	}
}

func TestOfflinePackageManagersAndFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name, extension, command, fallback string
	}{
		{"dnf", ".rpm", "dnf --disablerepo=* -q -y install", "rpm -Uvh --replacepkgs --nosignature"},
		{"yum", ".rpm", "yum --disablerepo=* -q -y localinstall", "rpm -Uvh --replacepkgs --nosignature"},
		{"zypper", ".rpm", "zypper --no-refresh --non-interactive --disable-repositories install --allow-unsigned-rpm", ""},
		{"apt-get", ".deb", "apt-get -o Dir::Etc::sourcelist=/dev/null -o Dir::Etc::sourceparts=- -o APT::Get::List-Cleanup=0 --no-download -y install", "dpkg -i"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			filename := filepath.Join(dir, "libexample"+tc.extension)
			if err := os.WriteFile(filename, []byte("fixture"), 0o644); err != nil {
				t.Fatal(err)
			}
			var calls []string
			p := &PackageManager{Name: tc.name, OfflineDir: dir, APTLists: filepath.Join(dir, "apt"),
				Lookup: func(s string) string { return s }}
			p.Runner = func(_ context.Context, name string, args []string, _ CommandOptions) ([]byte, error) {
				call := name + " " + strings.Join(args, " ")
				calls = append(calls, call)
				if strings.Contains(call, " update") || strings.Contains(call, "/etc/yum.repos.d") || strings.Contains(call, "/etc/apt/sources.list") {
					t.Fatalf("offline command touched a repository: %s", call)
				}
				if call == tc.command+" "+filename && tc.fallback == "" || tc.fallback != "" && call == tc.fallback+" "+filename {
					return nil, nil
				}
				return nil, errors.New("fixture unavailable")
			}
			if err := p.Ensure(context.Background(), []string{"libexample"}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(calls, tc.command+" "+filename) ||
				(tc.fallback != "" && !slices.Contains(calls, tc.fallback+" "+filename)) {
				t.Fatal(calls)
			}
		})
	}
}

func TestOfflineWithoutPackagesAndLazyMirrorProbe(t *testing.T) {
	var commands []string
	probes := 0
	p := &PackageManager{Name: "apt-get", NoNetwork: true, Lookup: func(s string) string { return s }}
	p.Runner = func(_ context.Context, name string, args []string, _ CommandOptions) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
		if name == "dpkg-query" && slices.Contains(args, "installed-fixture") {
			return []byte("installed"), nil
		}
		return nil, errors.New("missing")
	}
	if err := p.PrepareEngine(context.Background(), "vastbase", io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, call := range commands {
		if !strings.HasPrefix(call, "dpkg-query ") {
			t.Fatal(commands)
		}
	}
	p.OfflineSource = func(context.Context) (string, error) {
		probes++
		return "", nil
	}
	if err := p.Ensure(context.Background(), []string{"installed-fixture"}, io.Discard); err != nil || probes != 0 {
		t.Fatal(err, probes)
	}
	for range 2 {
		if err := p.Ensure(context.Background(), []string{"absent"}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if probes != 1 {
		t.Fatal(probes)
	}
}

func TestAPTResolvesAndDownloadsDependencyClosure(t *testing.T) {
	dir := t.TempDir()
	var calls [][]string
	err := downloadDebian(dir, []string{"libfirst"}, func(program string, args ...string) (string, error) {
		if program != "apt-get" {
			t.Fatal(program)
		}
		calls = append(calls, slices.Clone(args))
		if args[0] == "-s" {
			status := strings.TrimPrefix(args[2], "Dir::State::status=")
			if info, err := os.Stat(status); err != nil || info.Size() != 0 {
				t.Fatalf("APT must ignore locally installed dependencies: %v %v", info, err)
			}
			return "Inst libsecond (1.2 Vendor:stable [arm64])\nInst libfirst (2:3.0-1 Vendor:stable [arm64])\n", nil
		}
		return "", nil
	})
	if err != nil || len(calls) != 2 || !slices.Equal(calls[1], []string{"download", "libsecond=1.2", "libfirst=2:3.0-1"}) {
		t.Fatal(calls, err)
	}
}
