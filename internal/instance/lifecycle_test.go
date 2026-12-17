package instance

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

func TestOfflineInstallAndLifecycleWithVendorFixture(t *testing.T) {
	l := testLayout(t)
	tuning, err := tuner.Calculate(tuner.Kingbase, 4096, 4, "ssd", tuner.Dedicated, "mysql")
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(l.Data, tuner.Kingbase)
	archive := filepath.Join(l.Work, "kingbase.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(f)
	scripts := map[string]string{
		"bin/initdb": "#!/bin/sh\ncase \"$1\" in --help) echo '  -m, --dbmode=MODE'; exit 0;; --version) exit 0;; esac\n" +
			"[ \"$1\" = -D ] || exit 1\nprintf \"shared_preload_libraries = 'vendor_example'\\n\" > \"$2/kingbase.conf\"\n",
		"bin/kingbase": "#!/bin/sh\ntrap 'rm -f \"$2/live\"; exit 0' INT TERM\nprintf 'ready\\n' > \"$2/live\"\nwhile :; do sleep .05; done\n",
		"bin/sys_ctl":  "#!/bin/sh\n[ \"$3\" = reload_license ]\n",
		"bin/ksql":     "#!/bin/sh\nexit 0\n",
	}
	for path, script := range scripts {
		if err := w.WriteHeader(&tar.Header{Name: path, Mode: 0o755, Size: int64(len(script))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, script); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if i := New(l, tuner.Kingbase, nil); i.CurrentPID() != 0 {
		t.Fatal("unexpected pre-existing fixture PID")
	}
	t.Cleanup(func() { _ = New(l, tuner.Kingbase, nil).Stop(context.Background()) })
	var output bytes.Buffer
	terminal := ui.NewTerminal(&output)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	live := func(int) bool { return file(filepath.Join(data, "live")) }
	ctx = WithPortProbe(ctx, live)
	i, err := Install(ctx, InstallOptions{Layout: l, DB: tuner.Kingbase, Tuning: tuning, Filename: archive, DataDir: data,
		Package:  core.Package{Engine: tuner.Kingbase, Format: "tar", Path: "pkgs/kingbase.tar", Major: "v9", Version: "V9R2"},
		Password: "GoodPassword2026#", Progress: ui.NewInstallProgress(terminal, true), Terminal: terminal})
	if err != nil {
		t.Fatalf("%v\n%s", err, output.String())
	}
	if i.State(ctx) != "运行中" || !strings.Contains(output.String(), "[6/6]") || !strings.Contains(output.String(), "已就绪") {
		t.Fatal(output.String())
	}
	serviceConfig, err := os.ReadFile(i.Config())
	if err != nil || !strings.Contains(string(serviceConfig), "'vendor_example,plsql,sys_stat_statements'") {
		t.Fatalf("%q %v", serviceConfig, err)
	}
	path := filepath.Join(l.Root, "new.lic")
	put(t, path, "test license", 0o600)
	if err := i.ApplyLicense(ctx, path); err != nil || i.Record.LicenseSHA256 == "" {
		t.Fatal(err)
	}
	put(t, filepath.Join(i.Data(), "prior-data"), "will be rebuilt", 0o600)
	if err := i.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if present(filepath.Join(i.Data(), "prior-data")) || !i.IsRunning(ctx) || !i.HasLicense() {
		t.Fatal("reset did not preserve licensed service")
	}
	if err := i.Restart(ctx); err != nil || !i.IsRunning(ctx) {
		t.Fatal(err)
	}
	if removed, err := Uninstall(ctx, l, i.DB, nil); err != nil || !removed || i.CurrentPID() != 0 || present(i.Base()) {
		t.Fatalf("uninstall %v %v", removed, err)
	}
}
