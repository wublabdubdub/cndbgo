package engine

import (
	"context"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

func fixture(t *testing.T, db string) *Runtime {
	t.Helper()
	root := t.TempDir()
	r := &Runtime{DB: db, App: filepath.Join(root, "app"), Data: filepath.Join(root, "data"), Work: filepath.Join(root, "work"),
		Password: "Aa1234#aBcXyc=xyz", User: "cndbgovb", Port: tuner.Ports[db]}
	for _, path := range []string{r.App, r.Data, r.Work} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mode := "oracle"
	if db == tuner.HighGo {
		mode = "pg"
	}
	var err error
	r.Tuning, err = tuner.Calculate(db, 8192, 8, "ssd", tuner.Dedicated, mode)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestDMResponseAndAdvertisedArguments(t *testing.T) {
	if value := DMResponse("/opt/示例&<DM>"); !strings.Contains(value, "示例&amp;&lt;DM&gt;") ||
		!strings.Contains(value, "<INIT_DB>N</INIT_DB>") {
		t.Fatal(value)
	}
	r := fixture(t, tuner.DM8)
	r.Tuning.Initialize["BUFFER"] = 384
	args := DMArguments(r.Data, r.Password, r.Tuning.Initialize, "LENGTH_IN_CHAR BUFFER AUTO_ADJ_MEM")
	for _, required := range []string{"DB_NAME=DAMENG", "INSTANCE_NAME=CNDBGO_DM8", "LENGTH_IN_CHAR=1", "BUFFER=384",
		"AUTO_ADJ_MEM=0", "SYSDBA_PWD=" + r.Password, "SYSAUDITOR_PWD=" + r.Password} {
		if !slices.Contains(args, required) {
			t.Errorf("%q missing in %v", required, args)
		}
	}
	if slices.Contains(args, "AUTO_ADJ_CPUS=0") {
		t.Fatal(args)
	}
}
func TestKingbaseTemplatesAndModeFlags(t *testing.T) {
	r := fixture(t, tuner.Kingbase)
	r.Tuning.Mode = "sqlserver"
	v9 := KingbaseResponse("INSTALL_PATH=/previous\nUSER_INSTALL_TYPE=1\nDATABASE_MODE_PARAM=PG\r\n", r)
	if !strings.Contains(v9, "INSTALL_PATH="+r.App) || !strings.Contains(v9, "DATABASE_MODE_PARAM=SQLServer") || strings.Contains(v9, "DB_PASS=") {
		t.Fatal(v9)
	}
	if content := KingbaseResponse("", r); !strings.Contains(content, "DB_PASS2="+r.Password) || !strings.Contains(content, "AUTHENTICATION_METHOD_PARAM=scram-sha-256") {
		t.Fatal(content)
	}
	for _, help := range []string{"  -m, --dbmode", "  --dbmode=MODE"} {
		var picked []string
		r.Runner = func(_ context.Context, _ string, args []string, _ bootstrap.CommandOptions) ([]byte, error) {
			if len(args) == 1 && args[0] == "--help" {
				return []byte(help), nil
			}
			picked = args
			return nil, nil
		}
		o := bootstrap.NewOpenSSL()
		o.Runner = func(context.Context, string, []string, bootstrap.CommandOptions) ([]byte, error) { return nil, nil }
		r.OpenSSL = &o
		if _, err := r.Initialize(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(picked, "scram-sha-256") || !(slices.Contains(picked, "sqlserver") || slices.Contains(picked, "--dbmode=SQLServer")) {
			t.Fatal(picked)
		}
	}
}

func TestVastbaseResponseAndFallback(t *testing.T) {
	r := fixture(t, tuner.Vastbase)
	var valid, stopped bool
	r.Runner = func(_ context.Context, name string, args []string, opts bootstrap.CommandOptions) ([]byte, error) {
		if strings.HasSuffix(name, "vastbase_installer") {
			response, err := os.ReadFile(args[2])
			if err != nil {
				return nil, err
			}
			valid = strings.Contains(string(response), "encryption_key="+r.Password[:15]+"\n") && strings.Contains(string(response), "isinitdb=true") &&
				slices.Contains(opts.Env, "HOME="+r.App)
			bin := filepath.Join(r.App, "server", "bin")
			if err := os.Mkdir(bin, 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(bin, "vb_ctl"), []byte("ctl"), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(r.Data, "postmaster.pid"), []byte("1"), 0o600); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(r.Data, "postgresql.conf"), []byte("parameters"), 0o600)
		}
		if slices.Contains(args, "stop") {
			stopped = true
			return nil, os.Remove(filepath.Join(r.Data, "postmaster.pid"))
		}
		return nil, fmt.Errorf("unexpected %s %v", name, args)
	}
	if _, err := r.installVastbase(context.Background(), filepath.Join(r.Work, "vastbase_installer")); err != nil || !valid || !stopped {
		t.Fatalf("%v %v %v", err, valid, stopped)
	}
	if _, err := os.Stat(filepath.Join(r.Work, "db_install.rsp")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := VastbaseKey("abcdefghijklmn0A#"); err == nil {
		t.Fatal("weak key accepted")
	}
	if err := ClearData(r.Data); err != nil {
		t.Fatal(err)
	}
	var modes []string
	r.Runner = func(_ context.Context, _ string, args []string, opts bootstrap.CommandOptions) ([]byte, error) {
		last := args[len(args)-1]
		if strings.HasPrefix(last, "--dbcompatibility=") {
			modes = append(modes, last)
			if err := os.WriteFile(filepath.Join(r.Data, ".partial"), nil, 0o600); err != nil {
				return nil, err
			}
			fmt.Fprintln(opts.Log, "dbcompatibility is not supported")
			return nil, errors.New("unsupported")
		}
		if err := Empty(r.Data); err != nil {
			return nil, err
		}
		modes = append(modes, "default")
		return nil, nil
	}
	if err := r.vastbaseInitialize(context.Background(), "vb_initdb", bootstrap.CommandOptions{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(modes, []string{"--dbcompatibility=A", "--dbcompatibility=PG", "default"}) {
		t.Fatal(modes)
	}
	r.Strict = true
	modes = nil
	if err := r.vastbaseInitialize(context.Background(), "vb_initdb", bootstrap.CommandOptions{}); err == nil || len(modes) != 1 {
		t.Fatalf("%v %v", modes, err)
	}
}

func TestVastbaseRemoveIPCIsIdempotent(t *testing.T) {
	root := t.TempDir()
	conf, unit := filepath.Join(root, "logind.conf"), filepath.Join(root, "logind.service")
	if err := os.WriteFile(unit, []byte("[Unit]\nDescription=Logind\n[Service]\n# RemoveIPC=yes\nRemoveIPC=yes\n[Other]\nRemoveIPC=yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var commands []string
	run := func(_ context.Context, _ string, args []string, _ bootstrap.CommandOptions) ([]byte, error) {
		commands = append(commands, strings.Join(args, " "))
		return nil, nil
	}
	for n := 0; n < 2; n++ {
		if err := prepareIPC(context.Background(), conf, unit, run, bootstrap.CommandOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(commands, []string{"daemon-reload", "restart systemd-logind"}) {
		t.Fatal(commands)
	}
	unitData, _ := os.ReadFile(unit)
	if !strings.Contains(string(unitData), "[Service]\nRemoveIPC=no\n[Other]\nRemoveIPC=yes") {
		t.Fatal(string(unitData))
	}
	confData, _ := os.ReadFile(conf)
	if string(confData) != "[Login]\nRemoveIPC=no\n" {
		t.Fatal(string(confData))
	}
}

func TestHighGoBINRejectsExpiredLicenseAndSEEPwfile(t *testing.T) {
	r := fixture(t, tuner.HighGo)
	r.Bin = filepath.Join(r.App, "bin")
	for _, dir := range []string{r.Bin, filepath.Join(r.App, "license")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{filepath.Join(r.Bin, "licchk"), filepath.Join(r.App, "license/license.dat")} {
		if err := os.WriteFile(name, []byte("fixture"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	o := bootstrap.NewOpenSSL()
	o.Runner = func(context.Context, string, []string, bootstrap.CommandOptions) ([]byte, error) { return nil, nil }
	r.OpenSSL = &o
	r.Format = "bin"
	r.Runner = func(_ context.Context, file string, args []string, _ bootstrap.CommandOptions) ([]byte, error) {
		if strings.HasSuffix(file, "licchk") && len(args) == 2 && args[0] == "-f" {
			return []byte("授权状态：已过期"), nil
		}
		t.Fatalf("initializer should not run with expired license %v", args)
		return nil, nil
	}
	var invalid *InvalidLicense
	if _, err := r.Initialize(context.Background()); !errors.As(err, &invalid) {
		t.Fatal(err)
	}
	r.Format, r.Tuning.Edition = "rpm", "see"
	r.Runner = func(_ context.Context, file string, args []string, _ bootstrap.CommandOptions) ([]byte, error) {
		if len(args) == 1 && args[0] == "--help" {
			return []byte("three roles"), nil
		}
		if !slices.Contains(args, "sm3") || slices.Contains(args, "-U") {
			t.Fatal(args)
		}
		name, _ := strings.CutPrefix(args[len(args)-1], "--pwfile=")
		data, err := os.ReadFile(name)
		if err != nil || string(data) != strings.Repeat(r.Password+"\n", 3) {
			t.Fatal(err)
		}
		return nil, nil
	}
	if result, err := r.Initialize(context.Background()); err != nil || result.Edition != "see" {
		t.Fatalf("%v %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(r.Work, "highgo.pwfile")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestHighGoSSLGeneratesPairAndDisablesSSLWithoutTool(t *testing.T) {
	r := fixture(t, tuner.HighGo)
	config := filepath.Join(r.Data, "postgresql.conf")
	if err := os.WriteFile(config, []byte("ssl = on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := r.PrepareSSL(context.Background(), func(string) string { return "" }); err != nil {
			t.Fatal(err)
		}
	}
	if data, _ := os.ReadFile(config); strings.Count(string(data), "ssl = off") != 1 {
		t.Fatal(string(data))
	}
	if err := os.WriteFile(config, []byte("ssl = off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.PrepareSSL(context.Background(), func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(config); err != nil || string(data) != "ssl = off\n" {
		t.Fatalf("single-line SSL setting changed: %q, %v", data, err)
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl unavailable")
	}
	if err := r.PrepareSSL(context.Background(), bootstrap.SystemTool); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(r.Data, "server.crt")
	key := filepath.Join(r.Data, "server.key")
	if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cert)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("no certificate")
	}
	crt, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := crt.PublicKey.(*rsa.PublicKey)
	if !ok || pub.N.BitLen() != 2048 {
		t.Fatal(crt.PublicKey)
	}
	info, err := os.Stat(key)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	ca := filepath.Join(r.Data, "root.crt")
	if err := os.Remove(ca); err != nil {
		t.Fatal(err)
	}
	if err := r.PrepareSSL(context.Background(), func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(ca); err != nil || string(after) != string(data) {
		t.Fatal(err)
	}
}
