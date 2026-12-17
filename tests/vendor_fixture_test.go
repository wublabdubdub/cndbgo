package e2e

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/cli"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/instance"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

const fileReadiness = ".fixture-file-readiness"

type fixtureClientInvocation struct {
	PID  int
	Args []string
	Env  map[string]string
}

func TestMain(m *testing.M) {
	name := filepath.Base(os.Args[0])
	if slices.Contains([]string{"DMInstall.bin", "dminit", "dmserver", "disql", "initdb", "kingbase", "sys_ctl",
		"ksql", "vb_initdb", "gaussdb", "vb_ctl", "vsql", "licchk", "postgres", "pg_ctl", "psql"}, name) {
		if err := runVendor(name, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func valueOf(args []string, flag string) string {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
		if value, ok := strings.CutPrefix(arg, flag+"="); ok {
			return value
		}
	}
	return ""
}

func runVendor(name string, args []string) error {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "--help" || args[0] == "help") {
		fmt.Println("  -m, --dbmode=MODE\nAUTO_ADJ_PARA AUTO_ADJ_MEM AUTO_ADJ_CPUS BUFFER LENGTH_IN_CHAR")
		return nil
	}
	switch name {
	case "DMInstall.bin":
		if len(args) != 2 || args[0] != "-q" {
			return errors.New("invalid DM installer arguments")
		}
		content, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		var response struct {
			InstallPath string `xml:"INSTALL_PATH"`
			Init        string `xml:"INIT_DB"`
		}
		if err := xml.Unmarshal(content, &response); err != nil {
			return err
		}
		if response.InstallPath == "" || response.Init != "N" {
			return errors.New("invalid DM installer response")
		}
		for _, binary := range []string{"dminit", "dmserver", "disql"} {
			if err := copyExecutable(filepath.Join(response.InstallPath, "bin", binary)); err != nil {
				return err
			}
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(os.Args[0]), "bin", fileReadiness)); err == nil {
			return os.WriteFile(filepath.Join(response.InstallPath, "bin", fileReadiness), nil, 0o600)
		}
		return nil
	case "dminit":
		if valueOf(args, "SYSDBA_PWD") == "" || valueOf(args, "SYSDBA_PWD") != valueOf(args, "SYSAUDITOR_PWD") {
			return errors.New("invalid DM administrator parameters")
		}
		path := filepath.Join(valueOf(args, "PATH"), "DAMENG")
		if err := os.MkdirAll(path, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(path, "dm.ini"), []byte("PORT_NUM = 5236\n"), 0o600)
	case "initdb", "vb_initdb":
		data := valueOf(args, "-D")
		db := filepath.Base(os.Getenv("CNDBGO_APP"))
		if data == "" {
			return errors.New("missing initdb directory")
		}
		switch db {
		case tuner.Kingbase:
			if valueOf(args, "-U") != "system" || valueOf(args, "-m") != "oracle" {
				return errors.New("invalid Kingbase mode")
			}
		case tuner.Vastbase:
			if valueOf(args, "-U") != "cndbgovb" || valueOf(args, "--dbcompatibility") != "A" {
				return errors.New("invalid Vastbase mode")
			}
		case tuner.HighGo:
			if valueOf(args, "-U") != "highgo" || valueOf(args, "-A") != "scram-sha-256" {
				return errors.New("invalid HighGo arguments")
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("CNDBGO_APP"), "license", "license.dat")); err != nil {
				return err
			}
		default:
			return fmt.Errorf("invalid fixture engine %q", db)
		}
		return os.WriteFile(filepath.Join(data, tuner.Files[db]), []byte("# fixture config\n"), 0o600)
	case "licchk":
		if _, err := os.Stat(valueOf(args, "-f")); err != nil {
			return err
		}
		fmt.Println("License status: valid")
		return nil
	case "dmserver", "kingbase", "gaussdb", "postgres":
		port := map[string]int{"dmserver": 5236, "kingbase": 54321, "gaussdb": 54322, "postgres": 5866}[name]
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(signals)
		if _, err := os.Stat(filepath.Join(filepath.Dir(os.Args[0]), fileReadiness)); err == nil {
			data := valueOf(args, "-D")
			if name == "dmserver" && len(args) > 0 {
				data = filepath.Dir(args[0])
			}
			marker := filepath.Join(data, fileReadiness)
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				return err
			}
			<-signals
			return os.Remove(marker)
		}
		listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		defer listener.Close()
		go func() {
			<-signals
			listener.Close()
		}()
		for {
			conn, err := listener.Accept()
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			if err != nil {
				return err
			}
			conn.Close()
		}
	default:
		if os.Getenv("CNDBGO_FIXTURE_CLIENT_CHECK") == "1" {
			values := map[string]string{}
			for _, key := range []string{"PGPORT", "PGHOST", "PGUSER", "PGDATABASE", "PGHOSTADDR", "LD_LIBRARY_PATH", "OM_PGHOST"} {
				values[key] = os.Getenv(key)
			}
			return json.NewEncoder(os.Stdout).Encode(fixtureClientInvocation{os.Getpid(), args, values})
		}
		fmt.Println("fixture client")
		return nil
	}
}

type tarEntry struct {
	name, link string
	body       []byte
}

func fixtureTar(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var data bytes.Buffer
	compressed := gzip.NewWriter(&data)
	archive := tar.NewWriter(compressed)
	for _, entry := range entries {
		h := &tar.Header{Name: entry.name, Mode: 0o755, Size: int64(len(entry.body))}
		if entry.link != "" {
			h.Typeflag, h.Linkname = tar.TypeLink, entry.link
		}
		if err := archive.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write(entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func binaries(t *testing.T, native []byte, paths ...string) []tarEntry {
	t.Helper()
	files := []tarEntry{{name: ".vendor-fixture", body: native}}
	for _, path := range paths {
		files = append(files, tarEntry{name: path, link: ".vendor-fixture"})
	}
	return files
}

func highgoFixture(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	entries = append(entries, tarEntry{name: "lib/fixture", body: []byte("fixture")})
	var jar bytes.Buffer
	w := zip.NewWriter(&jar)
	member, err := w.Create("resources/packs/pack-Database")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write(fixtureTar(t, entries...)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return append([]byte("#!/bin/sh\nskip=\"3\"\nexit 1\n"), fixtureTar(t, tarEntry{name: "hgdb_install.jar", body: jar.Bytes()})...)
}

func fixtureMedia(t *testing.T, tcp bool) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	native, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	manifest, err := core.BundledManifest()
	if err != nil {
		t.Fatal(err)
	}
	manifest.Packages = nil
	arch := core.NormalizeArch(runtime.GOARCH)
	vendor := func(paths ...string) []tarEntry {
		entries := binaries(t, native, paths...)
		if !tcp {
			entries = append(entries, tarEntry{name: "bin/" + fileReadiness})
		}
		return entries
	}
	add := func(engine, major, version, format, edition string, data []byte) {
		t.Helper()
		name := "pkgs/" + engine + "." + format
		write(t, filepath.Join(source, filepath.FromSlash(name)), data, 0o644)
		size := int64(len(data))
		sum := fmt.Sprintf("%x", sha256.Sum256(data))
		manifest.Packages = append(manifest.Packages, core.Package{
			Engine: engine, Major: major, Version: version, Arch: arch, Format: format,
			Path: name, Edition: edition, Match: core.MatchRules{Generic: true}, SHA256: &sum, Size: &size,
		})
	}
	add(tuner.DM8, "dm8", "DM8", "tar.gz", "", fixtureTar(t, vendor("DMInstall.bin")...))
	add(tuner.Kingbase, "v9", "V9R2", "tar.gz", "", fixtureTar(t, vendor(
		"bin/initdb", "bin/kingbase", "bin/sys_ctl", "bin/ksql")...))
	vb := fixtureTar(t, vendor("bin/vb_initdb", "bin/gaussdb", "bin/vb_ctl", "bin/vsql")...)
	middle := fixtureTar(t, tarEntry{name: "payload.tar.gz", body: vb})
	add(tuner.Vastbase, "v3.0", "V3.0", "tar.gz", "",
		fixtureTar(t, tarEntry{name: "vendor/layers.tar.gz", body: middle}))
	add(tuner.HighGo, "v9.0", "V9.0.10", "bin", "enterprise", highgoFixture(t, vendor(
		"bin/initdb", "bin/postgres", "bin/psql", "bin/pg_ctl", "bin/licchk")))
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(source, "manifest.json"), encoded, 0o644)
	return source
}

func testFourDatabases(t *testing.T, executable string, tcp bool) {
	t.Helper()
	if tcp {
		for _, db := range tuner.Engines {
			listener := loopback(t, fmt.Sprintf("127.0.0.1:%d", tuner.Ports[db]))
			listener.Close()
		}
	}
	root := t.TempDir()
	fixture := fixtureMedia(t, tcp)
	prefix := filepath.Join(root, "opt", "cndbgo")
	write(t, filepath.Join(prefix, "license", "highgo", "license.dat"), []byte("fixture license\n"), 0o600)
	t.Cleanup(func() {
		cmd := exec.Command(executable, "--root", root, "uninstall", "all", "--purge")
		_ = cmd.Run()
	})
	probe := func(port int) bool {
		for _, db := range tuner.Engines {
			if tuner.Ports[db] != port {
				continue
			}
			path := filepath.Join(root, "data", "cndbgo", db)
			if db == tuner.DM8 {
				path = filepath.Join(path, "DAMENG")
			}
			_, err := os.Stat(filepath.Join(path, fileReadiness))
			return err == nil
		}
		return false
	}
	goCLI := func(args ...string) string {
		t.Helper()
		args = append([]string{"--root", root}, args...)
		if tcp {
			return run(t, map[string]string{"CNDBGO_HOME": "", "CNDBGO_MIRROR": ""}, executable, args...)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
		defer cancel()
		var output, stderr bytes.Buffer
		if code := cli.Run(instance.WithPortProbe(ctx, probe), args, &output, &stderr); code != 0 {
			t.Fatalf("cndbgo %v exited %d\n%s\n%s", args, code, output.String(), stderr.String())
		}
		return output.String()
	}
	installed := goCLI("install", "all", "--local-dir", fixture, "--mem-mb", "8192", "--cpu", "4", "--disk", "ssd")
	if strings.Count(installed, "[6/6]") != 8 {
		t.Fatalf("installation progress missing the final stage for all engines\n%s", installed)
	}
	if out := goCLI("status"); !strings.Contains(out, "4/4 运行中") {
		t.Fatal(out)
	}
	verifyFixtureClientLaunchers(t, executable, root)
	out := goCLI("list", "--json", "--local-dir", fixture, "--os", "rocky:9")
	var catalog struct {
		Engines []struct {
			Status string `json:"local_status"`
		}
	}
	if err := json.Unmarshal([]byte(out), &catalog); err != nil || len(catalog.Engines) != 4 {
		t.Fatalf("catalog: %v\n%s", err, out)
	}
	for _, row := range catalog.Engines {
		if row.Status != "已安装（运行中）" {
			t.Fatal(out)
		}
	}
	goCLI("stop", "all")
	if out := goCLI("status"); !strings.Contains(out, "0/4 运行中") {
		t.Fatal(out)
	}
	launcher := filepath.Join(prefix, "bin", "vsql")
	if err := os.Remove(launcher); err != nil {
		t.Fatal(err)
	}
	goCLI("start", "all")
	if info, err := os.Stat(launcher); err != nil || info.Mode() != 0o755 {
		t.Fatalf("start did not restore %s: %v, %v", launcher, info, err)
	}
	goCLI("restart", "all")
	marker := filepath.Join(root, "data", "cndbgo", "vastbase", "old-data")
	write(t, marker, []byte("remove on reset"), 0o600)
	goCLI("reset", "all")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("reset retained old data: %v", err)
	}
	if out := goCLI("status"); !strings.Contains(out, "4/4 运行中") {
		t.Fatal(out)
	}
	goCLI("uninstall", "all", "--purge")
	for _, name := range append([]string{".cache", "bin/disql", "bin/ksql", "bin/vsql", "bin/psql"}, tuner.Engines[:]...) {
		if _, err := os.Stat(filepath.Join(prefix, name)); !os.IsNotExist(err) {
			t.Fatalf("uninstall retained %s: %v", name, err)
		}
	}
}

func verifyFixtureClientLaunchers(t *testing.T, executable, root string) {
	t.Helper()
	layout, err := instance.NewLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(layout.Tools, "vsql")
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	write(t, old, []byte("old launcher"), 0o755)
	run(t, nil, executable, "--root", root, "welcome")
	if err := os.MkdirAll(layout.Links, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, db := range tuner.Engines {
		name := core.Clients[db]
		entry := filepath.Join(layout.Tools, name)
		link := filepath.Join(layout.Links, name)
		if err := os.Symlink(entry, link); err != nil {
			t.Fatal(err)
		}
		r, err := layout.Read(db)
		if err != nil || r == nil {
			t.Fatalf("read %s: %v, %v", db, r, err)
		}
		i := instance.New(layout, db, r)
		var args []string
		if db == tuner.DM8 {
			args = []string{"/nolog"}
		} else if db == tuner.Vastbase {
			args = []string{"-r"}
		}
		cmd := exec.Command(link, args...)
		cmd.Args[0] = name // The shell can pass a bare argv[0] when invoking a PATH entry.
		cmd.Env = bootstrap.Environment(os.Environ(), map[string]string{
			"CNDBGO_FIXTURE_CLIENT_CHECK": "1", "PGHOSTADDR": "10.0.0.1", "OM_PGHOST": "/bad",
			"PGPORT": "5432", "PGUSER": "vastbase", "LD_LIBRARY_PATH": "/foreign/lib",
		})
		data, err := cmd.Output()
		if err != nil {
			t.Fatalf("execute launcher %s: %v (%s)", link, err, data)
		}
		var client fixtureClientInvocation
		if err := json.Unmarshal(data, &client); err != nil || client.PID != cmd.Process.Pid || !slices.Equal(client.Args, args) {
			t.Fatalf("launcher %s did not exec its client: %q, %v", name, data, err)
		}
		if client.Env["LD_LIBRARY_PATH"] != i.Environment()["LD_LIBRARY_PATH"] {
			t.Fatal(client)
		}
		if db != tuner.DM8 {
			for key, want := range map[string]string{"PGHOST": "127.0.0.1", "PGPORT": fmt.Sprint(i.Port()),
				"PGUSER": i.DatabaseUser(), "PGDATABASE": i.DatabaseName(), "PGHOSTADDR": "", "OM_PGHOST": ""} {
				if client.Env[key] != want {
					t.Errorf("%s %s = %q, want %q", name, key, client.Env[key], want)
				}
			}
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	r, err := layout.Read(tuner.Vastbase)
	if err != nil || r == nil {
		t.Fatalf("read Vastbase: %v, %v", r, err)
	}
	vb := instance.New(layout, tuner.Vastbase, r)
	client := vb.ClientBinary()
	backup := client + ".fixture-backup"
	if err := os.Rename(client, backup); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Rename(backup, client); err != nil {
			t.Error(err)
		}
	}()
	data, err := exec.Command(vb.ClientEntry()).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(data), "未安装海量 Vastbase") {
		t.Fatalf("missing native client: %q, %v", data, err)
	}
}
