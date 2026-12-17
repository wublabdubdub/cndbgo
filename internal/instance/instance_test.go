package instance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
	"golang.org/x/text/encoding/simplifiedchinese"
)

func testLayout(t *testing.T) Layout {
	t.Helper()
	l, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{l.State, l.Work, l.Data, l.Cache} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return l
}
func fixtureInstance(t *testing.T, db string) *Instance {
	t.Helper()
	l := testLayout(t)
	p, err := tuner.Calculate(db, 4096, 4, "ssd", tuner.Coexist, "")
	if err != nil {
		t.Fatal(err)
	}
	r := &Record{Tuning: p, Phase: Ready, Installed: boolPtr(true), Bin: "bin", Server: "server", Client: core.Clients[db]}
	if db == tuner.Vastbase {
		r.OSUser, r.DatabaseUser = tuner.Users[db], core.Roles[db]
	}
	i := New(l, db, r)
	for _, dir := range []string{i.Bin(), i.Data(), i.SocketDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := i.Save(); err != nil {
		t.Fatal(err)
	}
	return i
}
func put(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func TestHBAAuthenticationMatrix(t *testing.T) {
	for _, tc := range []struct {
		db, edition, local, remote string
		socket                     bool
	}{
		{"kingbase", "", "trust", "scram-sha-256", false}, {"highgo", "enterprise", "trust", "scram-sha-256", false},
		{"highgo", "see", "sm3", "sm3", false}, {"vastbase", "", "trust", "sha256", true}, {"vastbase", "", "sha256", "sha256", false},
	} {
		text := HBA(tc.db, tc.edition, tc.socket)
		for _, line := range []string{"local all all " + tc.local, "host all all 0.0.0.0/0 " + tc.remote, "host all all ::/0 " + tc.remote} {
			if !strings.Contains(text, line+"\n") {
				t.Fatalf("%s missing %q\n%s", tc.db, line, text)
			}
		}
	}
}

func TestDM8SpaceUsesExistingAncestorAndBothLogs(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "new", "DAMENG")
	expected := int64(2*256+512) * core.MiB
	err := checkDataSpace(data, expected, func(path string) (int64, error) {
		if path != dir {
			t.Fatalf("filesystem %s", path)
		}
		return expected - 1, nil
	})
	if err == nil || !strings.Contains(err.Error(), "-d <其他大分区目录>") || !strings.Contains(err.Error(), "1.0 GiB") {
		t.Fatal(err)
	}
	if err := checkDataSpace(data, expected, func(string) (int64, error) { return expected, nil }); err != nil {
		t.Fatal(err)
	}
}
func TestDM8GB18030AndOSAuthRetries(t *testing.T) {
	sample := "登录失败次数: 0\r\nSQL> 过程已成功完成\r\n"
	wire, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if got := DecodeDMOutput(wire); got != strings.ReplaceAll(sample, "\r\n", "\n") {
		t.Fatal(got)
	}
	attempts := 0
	err = retryDMAuth(context.Background(), 0, func(context.Context) ([]byte, error) {
		attempts++
		if attempts < 30 {
			return []byte("[-6001] connection refused"), errors.New("loading")
		}
		return wire, nil
	})
	if err != nil || attempts != 30 {
		t.Fatalf("%v %d", err, attempts)
	}
	attempts = 0
	err = retryDMAuth(context.Background(), 0, func(context.Context) ([]byte, error) {
		attempts++
		return []byte("[-2501] connection refused"), errors.New("credentials")
	})
	if err == nil || attempts != 1 {
		t.Fatalf("%v %d", err, attempts)
	}
	if got := DMConnectString("SYSDBA", `a"b`, 5236); got != `SYSDBA/"a""b"@127.0.0.1:5236` {
		t.Fatal(got)
	}
}
func TestVastbaseSocketProbeAndRemoteRoleSQL(t *testing.T) {
	i := fixtureInstance(t, tuner.Vastbase)
	args := i.pgClientArgs(i.SocketDir(), false)
	if slices.Contains(args, "-w") || !slices.Contains(args, i.SocketDir()) || !slices.Contains(args, "-At") {
		t.Fatal(args)
	}
	file := filepath.Join(i.Bin(), "vsql")
	put(t, file, "#!/bin/sh\nread line\n[ \"$line\" = 'SELECT 1;' ] || exit 1\nprintf '1\\n'\nprintf 'NOTICE: progress\\n' >&2\n", 0o755)
	ctx := context.Background()
	if i.socketReady(ctx, file) {
		t.Fatal("socket was missing")
	}
	if probeSQL(ctx, func(context.Context, string) ([]byte, error) {
		return []byte("0\n"), nil
	}) {
		t.Fatal("socket SQL accepted an unexpected result")
	}
	result, err := i.socketSQL(ctx, file, "SELECT 1;\n")
	if err != nil || strings.TrimSpace(string(result)) != "1" {
		t.Fatalf("%q %v", result, err)
	}
	secret := "S3cret'#value"
	for _, found := range []string{"", "1\n"} {
		var statements []string
		err := syncVBRole(func(sql string) ([]byte, error) {
			statements = append(statements, sql)
			if len(statements) == 1 {
				return []byte(found), nil
			}
			return nil, nil
		}, secret)
		if err != nil || len(statements) != 2 {
			t.Fatal(err, statements)
		}
		want := "CREATE USER vbadmin SYSADMIN"
		if found != "" {
			want = "ALTER USER vbadmin"
		}
		if !strings.Contains(statements[1], want+" IDENTIFIED BY 'S3cret''#value'") {
			t.Fatal(statements)
		}
	}
	if err := syncVBRole(func(sql string) ([]byte, error) {
		if strings.Contains(sql, "IDENTIFIED BY") {
			return []byte(secret), errors.New(secret)
		}
		return nil, nil
	}, secret); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal(err)
	}
}

func TestTCPStartupSQLReadiness(t *testing.T) {
	for _, tc := range []struct {
		db, edition, role, database string
		credentials                 bool
	}{
		{tuner.Kingbase, "", "system", "test", true},
		{tuner.HighGo, "see", "sysdba", "highgo", true},
		{tuner.HighGo, "enterprise", "highgo", "highgo", true},
		{tuner.HighGo, "", "highgo", "highgo", false},
	} {
		t.Run(tc.db+"/"+tc.edition, func(t *testing.T) {
			i := fixtureInstance(t, tc.db)
			i.Record.Tuning.Edition = tc.edition
			const password = "GoodPassword2026#"
			if tc.credentials {
				if err := i.CreateCredentials(password); err != nil {
					t.Fatal(err)
				}
			}
			i.Record.LDPreload = "compat.so"
			env := i.Environment()
			args, expectedPassword := "-X", ""
			if tc.db == tuner.HighGo {
				args += " -w"
				if tc.credentials {
					expectedPassword = password
				}
			}
			args += " -v ON_ERROR_STOP=1 -At -h 127.0.0.1 -p " + strconv.Itoa(i.Port()) + " -U " + tc.role + " -d " + tc.database
			client := i.ClientBinary()
			script := fmt.Sprintf(`#!/bin/sh
[ "$*" = %s ] && [ "$LD_PRELOAD" = %s ] && [ "$LD_LIBRARY_PATH" = %s ] && [ "${PGPASSWORD-}" = %s ] || exit 2
read -r sql
[ "$sql" = 'SELECT 1;' ] || exit 2
printf 'probe\n' >> attempts
case $(wc -l < attempts | tr -d ' ') in
  1) printf 'FATAL: the database system is starting up\n' >&2; exit 1;;
  2) printf '0\n';;
  3) printf 'NOTICE: database ready\n' >&2; printf '1\n';;
  *) exit 2;;
esac
`, ShellQuote(args), ShellQuote(env["LD_PRELOAD"]), ShellQuote(env["LD_LIBRARY_PATH"]), ShellQuote(expectedPassword))
			ctx := context.Background()
			put(t, client, script, 0o644)
			isolated := i.Layout.Root
			i.Layout.Root = ""
			if got := i.startupSQLClient(ctx); got != "" {
				t.Fatalf("accepted non-executable client %q", got)
			}
			if err := os.Chmod(client, 0o755); err != nil {
				t.Fatal(err)
			}
			if got := i.startupSQLClient(ctx); got != client {
				t.Fatalf("production client %q, want %q", got, client)
			}
			portChecks := 0
			injected := WithPortProbe(ctx, func(port int) bool {
				portChecks++
				return port == i.Port() && portChecks > 1
			})
			if got := i.startupSQLClient(injected); got != "" {
				t.Fatalf("enabled SQL with injected port probe: %q", got)
			}
			i.Layout.Root = isolated
			if got := i.startupSQLClient(ctx); got != "" {
				t.Fatalf("enabled SQL for isolated root: %q", got)
			}
			pid := os.Getpid()
			if err := writeJSON(i.PIDFile(), pidRecord{pid, processToken(pid)}, 0o644); err != nil {
				t.Fatal(err)
			}
			i.StartTimeout = 3 * time.Second
			ready, tcp := i.waitStarted(injected, client)
			attempts, err := os.ReadFile(filepath.Join(i.Data(), "attempts"))
			if !ready || !tcp || portChecks != 4 || string(attempts) != strings.Repeat("probe\n", 3) || err != nil {
				t.Fatalf("SQL ready=%t TCP ready=%t port checks=%d attempts=%q error=%v", ready, tcp, portChecks, attempts, err)
			}
		})
	}
}

func TestSQLProbeCapsAttemptDeadline(t *testing.T) {
	for _, limit := range []time.Duration{500 * time.Millisecond, time.Minute} {
		t.Run(limit.String(), func(t *testing.T) {
			startup, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			startupDeadline, _ := startup.Deadline()
			if !probeSQL(startup, func(ctx context.Context, sql string) ([]byte, error) {
				deadline, ok := ctx.Deadline()
				if sql != "SELECT 1;\n" || !ok || deadline.After(startupDeadline) || deadline.After(time.Now().Add(2*time.Second)) {
					t.Fatalf("SQL %q, attempt deadline %v", sql, deadline)
				}
				return []byte("1\n"), nil
			}) {
				t.Fatal("successful SQL probe rejected")
			}
			cancel()
			if probeSQL(startup, func(context.Context, string) ([]byte, error) {
				t.Fatal("called SQL client after cancellation")
				return nil, nil
			}) {
				t.Fatal("canceled SQL probe succeeded")
			}
		})
	}
}

func TestStartupLicenseClassificationUsesOnlyNewLogs(t *testing.T) {
	i := fixtureInstance(t, tuner.Vastbase)
	put(t, i.Log(), "ERROR: License file invalid\n", 0o600)
	offsets := i.startupOffsets()
	f, err := os.OpenFile(i.Log(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("License expiration date: 2000-01-01\nFATAL: out of memory\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	i.Record.LicenseRequired = true
	if i.startupLicenseError(context.Background(), offsets, nil) {
		t.Fatal("stale license line or license information became a failure")
	}
	if !classifyStartup("ERROR: License file invalid\n", false, false, true) ||
		!classifyStartup("授权状态：异常\n", true, false, true) || !classifyStartup("", true, true, false) {
		t.Fatal("missed license failure")
	}
}
func TestDataPathsRejectSymlinksOverlapAndSystemDirectories(t *testing.T) {
	l := testLayout(t)
	panel := filepath.Join(l.Root, "media")
	if err := os.MkdirAll(panel, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(l.Root, "link")
	if err := os.Symlink(panel, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"relative", "/etc", "/tmp", l.Opt, link, link + "/../data"} {
		if _, err := CheckedDataPath(l, path); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
	target := filepath.Join(panel, "data")
	dirs, err := InstallDataDirs(l, []string{tuner.DM8, tuner.HighGo}, target, map[string]*Record{})
	if err != nil || dirs[tuner.DM8] != filepath.Join(target, tuner.DM8) || dirs[tuner.HighGo] != filepath.Join(target, tuner.HighGo) {
		t.Fatalf("%v %v", dirs, err)
	}
	if _, err := InstallDataDirs(l, []string{tuner.HighGo}, filepath.Join(target, "inner"),
		map[string]*Record{tuner.DM8: {DataDir: target}}); err == nil {
		t.Fatal("allowed overlap")
	}
}
func TestNativeProfileAndVastbaseTuning(t *testing.T) {
	i := fixtureInstance(t, tuner.Vastbase)
	i.Record.VastbaseSilent = true
	i.Record.VastbaseRemoteUser = "vbadmin"
	put(t, i.Config(), "max_process_memory = '4GB'\nshared_buffers = '1440MB'\n# vendor\n", 0o600)
	if err := i.Configure(i.Record.Tuning); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(i.Config())
	if err != nil || !strings.Contains(string(data), "# vendor") || !strings.Contains(string(data), "wal_buffers = 32MB") ||
		!strings.Contains(string(data), "max_process_memory = 6912MB") ||
		!strings.Contains(string(data), "unix_socket_directory = ") {
		t.Fatalf("%s %v", data, err)
	}
	i.Record.LocalAuth = "socket"
	fields := i.LoginFields(false)
	if len(fields) != 2 || fields[0].Value != ShellQuote(i.ClientEntry())+" -r" ||
		fields[0].Note != "当前用户 免密直连 · 亦可 su - cndbgovb" ||
		!strings.Contains(fields[1].Value.(string), "-U vbadmin") || !strings.Contains(fields[1].Note, "JDBC") {
		t.Fatal(fields)
	}
	if err := i.configureVastbaseLogin(); err != nil {
		t.Fatal(err)
	}
	if err := i.configureVastbaseLogin(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(i.App(), ".bash_profile"))
	if strings.Count(string(data), "# cndbgo Vastbase begin") != 1 ||
		!strings.Contains(string(data), "PGUSER="+i.clientDefaults()["PGUSER"]) ||
		!strings.Contains(string(data), "export PATH="+ShellQuote(i.Layout.Tools)+":"+ShellQuote(i.Bin())+`:"$PATH"`) {
		t.Fatal(string(data))
	}
	if got := KingbasePreload("shared_preload_libraries = 'old'\nshared_preload_libraries = 'vendor,\"x,y\",plsql'"); got != `'vendor,"x,y",plsql,sys_stat_statements'` {
		t.Fatal(got)
	}
}

func TestRefreshClientsPublishesFourLaunchersAndPreservesForeignCommands(t *testing.T) {
	l := testLayout(t)
	l.Root = "" // Exercise production publication with every path redirected into the fixture.
	if err := os.MkdirAll(l.Links, 0o755); err != nil {
		t.Fatal(err)
	}
	vb := New(l, tuner.Vastbase, &Record{Bin: "bin"})
	vbLink := filepath.Join(l.Links, "vsql")
	if err := os.Symlink(vb.ClientBinary(), vbLink); err != nil {
		t.Fatal(err)
	}
	put(t, vb.ClientEntry(), "old launcher", 0o755)
	old, err := os.Stat(vb.ClientEntry())
	if err != nil {
		t.Fatal(err)
	}
	ksql := filepath.Join(l.Links, "ksql")
	put(t, ksql, "foreign command", 0o755)
	psql := filepath.Join(l.Links, "psql")
	foreign := filepath.Join(l.Links, "other-psql")
	put(t, foreign, "foreign psql", 0o755)
	if err := os.Symlink(foreign, psql); err != nil {
		t.Fatal(err)
	}
	for _, db := range tuner.Engines {
		i := New(l, db, &Record{Phase: Ready, Bin: "bin"})
		if db == tuner.HighGo {
			i.Record.Phase = NeedLicense
		}
		put(t, i.ClientBinary(), "vendor client", 0o755)
		if err := i.Save(); err != nil {
			t.Fatal(err)
		}
	}
	RefreshClients(l)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Stat(self)
	if err != nil {
		t.Fatal(err)
	}
	for _, db := range tuner.Engines {
		entry := filepath.Join(l.Tools, core.Clients[db])
		info, err := os.Lstat(entry)
		if err != nil || info.Mode() != 0o755 || info.Size() != source.Size() {
			t.Fatalf("launcher %s: %v, %v", entry, info, err)
		}
		if db == tuner.Vastbase && os.SameFile(old, info) {
			t.Fatal("old launcher inode was retained")
		}
	}
	for link, want := range map[string]string{vbLink: vb.ClientEntry(), psql: foreign,
		filepath.Join(l.Links, "disql"): filepath.Join(l.Tools, "disql")} {
		if got, err := os.Readlink(link); err != nil || got != want {
			t.Errorf("link %s -> %q, want %q: %v", link, got, want, err)
		}
	}
	if contents, err := os.ReadFile(ksql); err != nil || string(contents) != "foreign command" {
		t.Fatalf("foreign ksql: %q, %v", contents, err)
	}
	kb := New(l, tuner.Kingbase, &Record{Bin: "bin", LocalAuth: "trust"})
	var warning bytes.Buffer
	if err := kb.PublishClient(ui.NewTerminal(&warning)); err != nil || !strings.Contains(warning.String(), "客户端命令已被宿主机占用") {
		t.Fatalf("publish ksql: %v, %q", err, &warning)
	}
	fields := kb.loginFields(false, 0, "")
	if len(fields) != 2 || fields[0].Value != ShellQuote(kb.ClientEntry()) || fields[0].Note != "root 免密直连" ||
		!strings.Contains(fields[1].Value.(string), "-p 54321 -U system -d test") || fields[1].Note != "显式 TCP 连接参数" {
		t.Fatal(fields)
	}
	login := kb.loginFields(false, 1000, "")[0]
	if login.Value != ShellQuote(kb.ClientEntry()) || login.Note != "本机免密直连" {
		t.Fatal(login)
	}
}

func TestClientEnvironmentOverridesHostSettings(t *testing.T) {
	l := testLayout(t)
	l.Opt = "/opt/cndbgo" // Keep the socket address short. This test only computes environment values.
	put(t, l.PGPass, "fixture", 0o600)
	base := []string{"PATH=/usr/bin", "LD_LIBRARY_PATH=/foreign/lib", "LD_PRELOAD=/foreign/preload", "PGDATA=/foreign/data",
		"PGHOST=/wrong", "PGPORT=5432", "PGUSER=vastbase", "PGDATABASE=postgres", "PGHOSTADDR=10.0.0.1",
		"OM_PGHOST=/bad", "OM_GAUSSLOG=/badlog", "OM_GPHOME=/badhome", "KEEP=1"}
	for _, tc := range []struct {
		db, vendor, host, user, dbname, port, preload string
	}{
		{tuner.Vastbase, "GAUSSHOME", filepath.Join(l.Opt, tuner.Vastbase, ".cndbgo-run"), "cndbgovb", "vastbase", "54322", "/foreign/preload"},
		{tuner.Kingbase, "KINGBASE_HOME", "127.0.0.1", "system", "test", "54321", filepath.Join(l.Opt, tuner.Kingbase, "compat/shim.so")},
		{tuner.HighGo, "HGDB_HOME", "127.0.0.1", "sysdba", "highgo", "5866", "/foreign/preload"},
		{tuner.DM8, "DM_HOME", "/wrong", "vastbase", "postgres", "5432", "/foreign/preload"},
	} {
		t.Run(tc.db, func(t *testing.T) {
			r := &Record{Bin: "vendor/bin"}
			switch tc.db {
			case tuner.Vastbase:
				r.LocalAuth, r.DatabaseUser, r.VastbaseRemoteUser = "socket", "cndbgovb", "vbadmin"
			case tuner.Kingbase:
				r.LDPreload = "compat/shim.so"
			case tuner.HighGo:
				r.Tuning.Edition = "see"
			}
			i := New(l, tc.db, r)
			env := clientEnvValues(i.ClientEnvironment(base))
			for key, want := range map[string]string{"PGHOST": tc.host, "PGPORT": tc.port, "PGUSER": tc.user, "PGDATABASE": tc.dbname,
				"LD_LIBRARY_PATH": i.Environment()["LD_LIBRARY_PATH"], "LD_PRELOAD": tc.preload,
				"PATH": i.Bin() + ":/usr/bin", tc.vendor: filepath.Dir(i.Bin()), "KEEP": "1"} {
				if got := env[key]; got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			if tc.db != tuner.DM8 {
				if env["PGDATA"] != i.Data() {
					t.Fatal(env)
				}
				for _, key := range []string{"PGHOSTADDR", "OM_PGHOST", "OM_GAUSSLOG", "OM_GPHOME"} {
					if _, ok := env[key]; ok {
						t.Errorf("foreign %s was retained", key)
					}
				}
			}
			if tc.db == tuner.HighGo {
				if env["PGPASSFILE"] != l.PGPass {
					t.Fatal(env)
				}
				for _, override := range []string{"", "/custom/pass"} {
					if got := clientEnvValues(i.ClientEnvironment(append(slices.Clone(base), "PGPASSFILE="+override))); got["PGPASSFILE"] != override {
						t.Fatal(got)
					}
				}
			}
			if tc.db == tuner.Vastbase {
				i.Layout.Opt = filepath.Join(l.Opt, strings.Repeat("long", 25))
				if got := clientEnvValues(i.ClientEnvironment(base)); got["PGHOST"] != "127.0.0.1" || got["PGUSER"] != "vbadmin" {
					t.Fatal(got)
				}
				i.Layout.Opt, r.LocalAuth, r.VastbaseRemoteUser = l.Opt, "", ""
				if got := clientEnvValues(i.ClientEnvironment(base)); got["PGHOST"] != "127.0.0.1" || got["PGUSER"] != "cndbgovb" {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestVastbaseLocalSocketDrop(t *testing.T) {
	l := Layout{Opt: "/opt/cndbgo"}
	i := New(l, tuner.Vastbase, &Record{LocalAuth: "socket"})
	for _, tc := range []struct {
		name string
		args []string
		drop bool
	}{
		{"default", nil, true},
		{"readline", []string{"-r"}, true},
		{"sql", []string{"-r", "-At", "-c", "SELECT 1;"}, true},
		{"database", []string{"-d", "vastbase"}, true},
		{"variable", []string{"-X", "-v", "ON_ERROR_STOP=1"}, true},
		{"quiet", []string{"-q"}, true},
		{"version", []string{"--version"}, true},
		{"sql with connection text", []string{"-c", "SELECT 'host=other user=other';"}, true},
		{"variable with connection text", []string{"-vuser=local"}, true},
		{"database conninfo without target", []string{"-d", "dbname='example host=other' application_name=cli"}, true},
		{"explicit TCP", []string{"-h", "127.0.0.1", "-p", "54322", "-U", "vbadmin"}, false},
		{"long host", []string{"--host=10.0.0.2"}, false},
		{"attached host", []string{"-h127.0.0.1"}, false},
		{"attached user", []string{"-Uvbadmin"}, false},
		{"grouped user", []string{"-AtUvbadmin"}, false},
		{"long username", []string{"--username", "vbadmin"}, false},
		{"long attached username", []string{"--username=vbadmin"}, false},
		{"positional user", []string{"vastbase", "vbadmin"}, false},
		{"positional user with database flag", []string{"-d", "vastbase", "vbadmin"}, false},
		{"postgres URI", []string{"postgres://vbadmin@127.0.0.1:54322/vastbase"}, false},
		{"postgresql URI", []string{"-d", "postgresql://other/vastbase"}, false},
		{"Vastbase URI", []string{"--dbname=vastbase://other/vastbase"}, false},
		{"conninfo host", []string{"host=127.0.0.1 port=54322"}, false},
		{"conninfo user", []string{"-d", "dbname='my database' user = vbadmin"}, false},
		{"conninfo hostaddr", []string{"-dhostaddr=10.0.0.2"}, false},
		{"conninfo service", []string{"-d", "service=remote"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := i.vastbaseLocalSocketDrop(tc.args, "linux", 0); got != tc.drop {
				t.Errorf("args %q: drop = %t, want %t", tc.args, got, tc.drop)
			}
		})
	}
	for _, tc := range []struct {
		name, db, auth, opt, root, goos string
		euid                            int
	}{
		{"other engine", tuner.Kingbase, "socket", l.Opt, "", "linux", 0},
		{"TCP auth", tuner.Vastbase, "", l.Opt, "", "linux", 0},
		{"isolated layout", tuner.Vastbase, "socket", l.Opt, "/isolated", "linux", 0},
		{"non-Linux", tuner.Vastbase, "socket", l.Opt, "", "darwin", 0},
		{"non-root", tuner.Vastbase, "socket", l.Opt, "", "linux", 1000},
		{"long socket path", tuner.Vastbase, "socket", l.Opt + "/" + strings.Repeat("x", 88), "", "linux", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := New(Layout{Opt: tc.opt, Root: tc.root}, tc.db, &Record{LocalAuth: tc.auth})
			if i.vastbaseLocalSocketDrop(nil, tc.goos, tc.euid) {
				t.Fatal("unexpected identity switch")
			}
		})
	}
}

func TestVastbaseSocketClientEnvironmentUsesManagedHome(t *testing.T) {
	i := New(Layout{Opt: "/opt/cndbgo"}, tuner.Vastbase,
		&Record{Bin: "bin", LocalAuth: "socket", OSUser: "cndbgovb", DatabaseUser: "cndbgovb"})
	base := []string{"HOME=/root", "USER=root", "LOGNAME=root", "PGHOSTADDR=10.0.0.1", "OM_PGHOST=/foreign"}
	values, drop := i.clientLaunchEnvironment(base, []string{"-r"}, "linux", 0)
	if !drop {
		t.Fatal("expected identity switch")
	}
	env := clientEnvValues(values)
	for key, want := range map[string]string{
		"HOME": i.App(), "USER": "cndbgovb", "LOGNAME": "cndbgovb", "PGHOST": i.SocketDir(),
		"PGUSER": "cndbgovb", "PGDATABASE": "vastbase",
	} {
		if env[key] != want {
			t.Errorf("%s = %q, want %q", key, env[key], want)
		}
	}
	for _, key := range []string{"PGHOSTADDR", "OM_PGHOST"} {
		if _, ok := env[key]; ok {
			t.Errorf("foreign %s was retained", key)
		}
	}
	values, drop = i.clientLaunchEnvironment(base, []string{"-h", "127.0.0.1", "-U", "vbadmin"}, "linux", 0)
	env = clientEnvValues(values)
	if drop || env["HOME"] != "/root" || env["USER"] != "root" || env["LOGNAME"] != "root" {
		t.Fatalf("explicit connection: drop=%t, env=%v", drop, env)
	}
}

func clientEnvValues(values []string) map[string]string {
	env := make(map[string]string, len(values))
	for _, field := range values {
		name, value, _ := strings.Cut(field, "=")
		env[name] = value
	}
	return env
}

func TestRunClientPreservesArgsAndUsesInstanceEnvironment(t *testing.T) {
	i := fixtureInstance(t, tuner.HighGo)
	put(t, i.Layout.PGPass, "fixture", 0o600)
	put(t, i.ClientBinary(), `#!/bin/sh
read -r statement
printf '%s\n' "$*" "$statement" "$PGPORT" "$PGHOST" "$PGUSER" "$PGDATABASE" "$LD_LIBRARY_PATH" "$PGPASSFILE"
printf '%s\n' "${OM_PGHOST-unset}" "${PGHOSTADDR-unset}" >&2
`, 0o755)
	for key, value := range map[string]string{"PGPORT": "5432", "PGUSER": "vastbase", "OM_PGHOST": "/bad",
		"PGHOSTADDR": "10.0.0.1", "LD_LIBRARY_PATH": "/foreign/lib"} {
		t.Setenv(key, value)
	}
	if value, ok := os.LookupEnv("PGPASSFILE"); ok {
		t.Setenv("PGPASSFILE", value)
		if err := os.Unsetenv("PGPASSFILE"); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	args := []string{"-h", "override.local", "-p", "15432", "-U", "explicit", "-d", "other"}
	if err := i.RunClient(context.Background(), args, strings.NewReader("SELECT 1;\n"), &stdout, &stderr); err != nil {
		t.Fatalf("%v: %s", err, &stderr)
	}
	want := []string{strings.Join(args, " "), "SELECT 1;", "5866", "127.0.0.1", "highgo", "highgo",
		i.Environment()["LD_LIBRARY_PATH"], i.Layout.PGPass}
	if stdout.String() != strings.Join(want, "\n")+"\n" || stderr.String() != "unset\nunset\n" {
		t.Fatalf("stdout=%q stderr=%q", &stdout, &stderr)
	}
}

func TestDM8ClientDefaultsAndLogin(t *testing.T) {
	i := fixtureInstance(t, tuner.DM8)
	i.Record.LocalAuth = "os"
	if got := i.clientArgs(nil, true); !slices.Equal(got, []string{"/", "as", "sysdba"}) {
		t.Fatal(got)
	}
	if got := i.clientArgs(nil, false); len(got) != 0 {
		t.Fatal(got)
	}
	put(t, i.ClientBinary(), "#!/bin/sh\nprintf '%s\\n' \"$@\"\n", 0o755)
	var out bytes.Buffer
	if err := i.RunClient(context.Background(), []string{"/nolog"}, nil, &out, &out); err != nil || out.String() != "/nolog\n" {
		t.Fatalf("client args: %q, %v", &out, err)
	}
	cmd := ShellQuote(i.ClientEntry())
	fields := i.LoginFields(false)
	if len(fields) != 1 || fields[0].Value != cmd+" / as sysdba" || fields[0].Note != "当前用户 免密直连（直接执行 "+cmd+" 亦可）" {
		t.Fatal(fields)
	}
	i.Layout.Root = ""
	i.Layout.Tools = filepath.Join(i.Layout.Opt, "bin with space")
	login := i.loginFields(false, 1000, "")[0]
	cmd = "sudo '" + i.ClientEntry() + "'"
	if login.Value != cmd+" / as sysdba" || login.Note != "root / sudo 免密直连（直接执行 "+cmd+" 亦可）" {
		t.Fatal(login)
	}
}

func TestVastbaseSilentMemoryOverrides(t *testing.T) {
	for _, tc := range []struct {
		memory, connections, shared int
		maximum, wal                string
		want                        tuner.Settings
	}{
		{2048, 100, 512, "1536MB", "-1", tuner.Settings{"max_process_memory": "5120MB", "cstore_buffers": "16MB", "wal_buffers": "16MB"}},
		{4096, 128, 1024, "2730MB", "-1", tuner.Settings{"max_process_memory": "5632MB", "cstore_buffers": "16MB", "wal_buffers": "32MB"}},
		{6889, 215, 1722, "4581MB", "4096", tuner.Settings{"max_process_memory": "6400MB", "cstore_buffers": "16MB", "wal_buffers": "32MB"}},
		{8192, 256, 2048, "5461MB", "16MB", tuner.Settings{"max_process_memory": "6912MB", "cstore_buffers": "16MB", "wal_buffers": "32MB"}},
		{12288, 384, 3072, "8128MB", "32MB", tuner.Settings{"cstore_buffers": "16MB", "wal_buffers": "32MB"}},
		{16384, 500, 4096, "10GB", "64MB", nil},
		{24576, 500, 6144, "8GB", "128MB", tuner.Settings{"max_process_memory": "12032MB", "cstore_buffers": "16MB", "wal_buffers": "32MB"}},
	} {
		t.Run(strconv.Itoa(tc.memory), func(t *testing.T) {
			i := fixtureInstance(t, tuner.Vastbase)
			i.Record.VastbaseSilent = true
			vendor := fmt.Sprintf("max_process_memory = '%s'\nshared_buffers = '%dMB'\ncstore_buffers = 16MB\nwal_buffers = %s\nmax_connections = %d # vendor\n",
				tc.maximum, tc.shared, tc.wal, tc.connections)
			put(t, i.Config(), vendor, 0o600)
			if err := i.Configure(i.Record.Tuning); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(i.Config())
			base, overrides, found := strings.Cut(string(data), configStart+"\n")
			if err != nil || !found || !strings.HasPrefix(base, vendor) {
				t.Fatalf("configuration %q: %v", data, err)
			}
			for _, key := range []string{"max_process_memory", "cstore_buffers", "wal_buffers"} {
				if want, ok := tc.want[key]; ok {
					if !strings.Contains(overrides, fmt.Sprintf("%s = %s\n", key, want)) {
						t.Errorf("override %s want %s, config:\n%s", key, want, overrides)
					}
				} else if strings.Contains(overrides, key+" = ") {
					t.Errorf("unexpected override %s, config:\n%s", key, overrides)
				}
			}
		})
	}
}
func TestResetRollsBackDataAndCredentialsWhenInitializerFails(t *testing.T) {
	i := fixtureInstance(t, tuner.Kingbase)
	if err := i.CreateCredentials("Goodpass2026#"); err != nil {
		t.Fatal(err)
	}
	put(t, i.Config(), "# original configuration\n", 0o600)
	put(t, filepath.Join(i.Data(), "user-data"), "preserved", 0o600)
	put(t, filepath.Join(i.Bin(), "initdb"), "#!/bin/sh\ncase \"$1\" in --version) exit 0;; --help) echo ' -m mode'; exit 0;; esac\nexit 1\n", 0o755)
	err := i.Reset(context.Background())
	if err == nil {
		t.Fatal("expected failed reset")
	}
	if data, err := os.ReadFile(filepath.Join(i.Data(), "user-data")); err != nil || string(data) != "preserved" {
		t.Fatalf("%q %v", data, err)
	}
	r, err := i.Layout.Read(i.DB)
	if err != nil || r == nil || r.Phase != Ready || r.ResetBackup || present(i.ResetBackup()) {
		t.Fatalf("%#v %v", r, err)
	}
	if creds, err := i.RoleCredentials(); err != nil || creds["system"] != "Goodpass2026#" {
		t.Fatal(creds, err)
	}
}
func TestUninstallAndPurgeKeepOtherEngineMedia(t *testing.T) {
	ctx := context.Background()
	i := fixtureInstance(t, tuner.Kingbase)
	l := i.Layout
	digest := strings.Repeat("a", 64)
	cache := filepath.Join(l.Cache, digest)
	put(t, filepath.Join(cache, "shared.rpm"), "keep", 0o644)
	put(t, filepath.Join(cache, "specific.rpm.part.chunks"), "delete", 0o600)
	put(t, filepath.Join(cache, ".cndbgo:media.json"), `{"shared.rpm":["kingbase","highgo"],"specific.rpm":["kingbase"]}`, 0o600)
	removed, err := Uninstall(ctx, l, i.DB, nil)
	if err != nil || !removed || present(i.App()) || present(i.Base()) {
		t.Fatalf("%v %v", removed, err)
	}
	if err := PurgeCache(l, i.DB, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !present(filepath.Join(cache, "shared.rpm")) || present(filepath.Join(cache, "specific.rpm.part.chunks")) {
		t.Fatal(cache)
	}
	if data, _ := os.ReadFile(filepath.Join(cache, ".cndbgo:media.json")); strings.Contains(string(data), "kingbase") || !strings.Contains(string(data), "highgo") {
		t.Fatal(string(data))
	}
}
func TestPIDTokenAndStrongPassword(t *testing.T) {
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		token := processToken(os.Getpid())
		if token == "" || processToken(1) != "" {
			t.Fatalf("token %q", token)
		}
	}
	for n := 0; n < 12; n++ {
		pw := StrongPassword()
		if !GoodPassword(pw) || len(pw) != 14 {
			t.Fatal(pw)
		}
		for p := 0; p < len(pw); p += 2 {
			if strings.ContainsRune("0123456789@#", rune(pw[p])) || !strings.ContainsRune("0123456789@#", rune(pw[p+1])) {
				t.Fatal(pw)
			}
		}
	}
}
