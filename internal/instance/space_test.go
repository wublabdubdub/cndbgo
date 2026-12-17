package instance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

func TestInstallPayloadSpaceEstimates(t *testing.T) {
	for _, tc := range []struct {
		db, format          string
		workFloor, appFloor int64
		largeWork, largeApp int64
	}{
		{tuner.DM8, "iso", 900, 1600, 1100, 2000},
		{tuner.Kingbase, "rpm", 750, 768, 3000, 3000},
		{tuner.Kingbase, "deb", 750, 768, 3000, 3000},
		{tuner.Kingbase, "iso", 1200, 1800, 1200, 1800},
		{tuner.Vastbase, "tar.gz", 1100, 1280, 4500, 5000},
		{tuner.HighGo, "bin", 1200, 1300, 2000, 2000},
		{tuner.HighGo, "rpm", 450, 512, 3000, 3000},
		{tuner.HighGo, "deb", 450, 512, 3000, 3000},
	} {
		t.Run(tc.db+"/"+tc.format, func(t *testing.T) {
			work, app := installPayloadBytes(tc.db, tc.format, vendorMediaMin, true)
			if work != tc.workFloor*core.MiB || app != tc.appFloor*core.MiB {
				t.Fatalf("minimum work=%d app=%d", work, app)
			}
			work, app = installPayloadBytes(tc.db, tc.format, 1000*core.MiB, true)
			if work != tc.largeWork*core.MiB || app != tc.largeApp*core.MiB {
				t.Fatalf("large work=%d app=%d", work, app)
			}
		})
	}
	work, app := installPayloadBytes(tuner.DM8, "iso", 1024, false)
	if work != 1126 || app != 2048 {
		t.Fatalf("small archive work=%d app=%d", work, app)
	}
	if data, err := initDataBytes(tuner.DM8, 1024, false, tuner.Result{Initialize: tuner.Settings{"LOG_SIZE": 256}}); err != nil || data != 1024*core.MiB {
		t.Fatalf("DM8 data bytes %d, error %v", data, err)
	}
}

func TestInstallSpaceDeviceBoundaries(t *testing.T) {
	l, err := NewLayout("")
	if err != nil {
		t.Fatal(err)
	}
	const mediaSize = 512 * core.MiB
	request := InstallSpaceRequest{DB: tuner.DM8, Format: "iso", Size: mediaSize, CacheBytes: mediaSize,
		MediaPath: filepath.Join(l.Cache, "media.iso"), Tuning: tuner.Result{Initialize: tuner.Settings{"LOG_SIZE": 256}}}
	for _, tc := range []struct {
		name, dataDir, workDir string
		dataDevice, workDevice uint64
		capacity, failureDev   uint64
		want, hint             string
	}{
		{"shared", "/data/cndbgo/dm8", l.Work, 1, 1, 4292 * core.MiB, 1, "/opt/cndbgo 所在分区", "-d <其他大分区目录>"},
		{"program", "/bigdisk/dm8", l.Work, 2, 1, 3268 * core.MiB, 1, "/opt/cndbgo 所在分区", "uninstall <引擎|all> --purge"},
		{"data", "/smalldisk/dm8", l.Work, 2, 1, 1280 * core.MiB, 2, "数据目录 /smalldisk/dm8/DAMENG 所在分区", "-d <其他大分区目录>"},
		{"cross-device media copy", "/bigdisk/dm8", "/work", 2, 3, 1668 * core.MiB, 3, "/work 所在分区", "临时解包"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := l
			layout.Work = tc.workDir
			req := request
			req.DataDir = tc.dataDir
			available := int64(tc.capacity) - 1
			ctx := WithDiskSpaceProbe(context.Background(), func(path string) (uint64, int64, error) {
				dev := uint64(1)
				switch path {
				case tc.workDir:
					dev = tc.workDevice
				case filepath.Join(tc.dataDir, "DAMENG"):
					dev = tc.dataDevice
				}
				if dev == tc.failureDev {
					return dev, available, nil
				}
				return dev, 12 * 1024 * core.MiB, nil
			})
			err := CheckInstallSpace(ctx, layout, []InstallSpaceRequest{req})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.hint) ||
				!strings.Contains(err.Error(), "预计峰值至少需要") || !strings.Contains(err.Error(), "还差 1 字节") {
				t.Fatalf("unexpected shortage: %v", err)
			}
			if tc.name == "program" && strings.Contains(err.Error(), "-d ") {
				t.Fatalf("program-only shortage suggested moving data: %v", err)
			}
			available++
			if err := CheckInstallSpace(ctx, layout, []InstallSpaceRequest{req}); err != nil {
				t.Fatalf("exact peak rejected: %v", err)
			}
		})
	}
}

func TestInstallSpaceUsesSequentialWorkPeak(t *testing.T) {
	l, err := NewLayout("")
	if err != nil {
		t.Fatal(err)
	}
	vb := InstallSpaceRequest{DB: tuner.Vastbase, Format: "tar.gz", MediaPath: filepath.Join(l.Cache, "vb.tar.gz"),
		Size: 512 * core.MiB, CacheBytes: 512 * core.MiB}
	hg := InstallSpaceRequest{DB: tuner.HighGo, Format: "rpm", MediaPath: filepath.Join(l.Cache, "hg.rpm"),
		Size: 64 * core.MiB, CacheBytes: 64 * core.MiB}
	for _, tc := range []struct {
		requests []InstallSpaceRequest
		peakMiB  int64
	}{{[]InstallSpaceRequest{vb, hg}, 6464}, {[]InstallSpaceRequest{hg, vb}, 7488}} {
		available := tc.peakMiB*core.MiB - 1
		ctx := WithDiskSpaceProbe(context.Background(), func(string) (uint64, int64, error) { return 1, available, nil })
		if err := CheckInstallSpace(ctx, l, tc.requests); err == nil || !strings.Contains(err.Error(), "还差 1 字节") {
			t.Fatalf("peak %d MiB, shortage: %v", tc.peakMiB, err)
		}
		available++
		if err := CheckInstallSpace(ctx, l, tc.requests); err != nil {
			t.Fatalf("sequential peak %d MiB rejected: %v", tc.peakMiB, err)
		}
	}
}

func TestDirectInstallChecksSpaceBeforeCreatingInstance(t *testing.T) {
	l := testLayout(t)
	filename := filepath.Join(l.Work, "media.rpm")
	put(t, filename, "fixture archive", 0o644)
	ctx := WithDiskSpaceProbe(context.Background(), func(string) (uint64, int64, error) { return 1, 1, nil })
	_, err := Install(ctx, InstallOptions{Layout: l, DB: tuner.Kingbase, Filename: filename, Package: core.Package{Format: "rpm"}})
	if err == nil || !strings.Contains(err.Error(), "预计峰值至少需要") {
		t.Fatalf("expected disk shortage before installation: %v", err)
	}
	i := New(l, tuner.Kingbase, nil)
	if present(i.App()) || present(i.Base()) || present(i.Credentials()) || present(i.Log()) {
		t.Fatal("installation mutated instance before checking space")
	}
	if record, err := l.Read(i.DB); err != nil || record != nil {
		t.Fatalf("unexpected installed state: %v, %v", record, err)
	}
}

func TestResetChecksSpaceBeforeChangingState(t *testing.T) {
	i := fixtureInstance(t, tuner.HighGo)
	i.Record.MediaSize = 8 * core.MiB
	put(t, i.Config(), "keep configuration", 0o600)
	ctx := WithDiskSpaceProbe(context.Background(), func(string) (uint64, int64, error) { return 1, i.Record.MediaSize - 1, nil })
	if err := i.Reset(ctx); err == nil || !strings.Contains(err.Error(), "数据目录 "+i.Data()) || !strings.Contains(err.Error(), "还差 1 字节") {
		t.Fatalf("expected reset shortage: %v", err)
	}
	if data, err := os.ReadFile(i.Config()); err != nil || string(data) != "keep configuration" {
		t.Fatalf("configuration changed: %q, %v", data, err)
	}
	if record, err := i.Layout.Read(i.DB); err != nil || record == nil || record.Phase != Ready || present(i.ResetBackup()) {
		t.Fatalf("reset changed instance: %v, %v", record, err)
	}
}

func TestMountedResetReservesBackupOnItsOwnDevice(t *testing.T) {
	i := fixtureInstance(t, tuner.Kingbase)
	i.Record.MediaSize = 8 * core.MiB
	const backup = 6 * core.MiB
	filename := filepath.Join(i.Data(), "sparse-data")
	put(t, filename, "", 0o600)
	if err := os.Truncate(filename, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filename, filename+"-link"); err != nil {
		t.Fatal(err)
	}
	for _, same := range []bool{false, true} {
		t.Run(fmt.Sprintf("same-device=%t", same), func(t *testing.T) {
			available := int64(backup - 1)
			if same {
				available += i.Record.MediaSize
			}
			ctx := WithDiskSpaceProbe(context.Background(), func(path string) (uint64, int64, error) {
				if same {
					return 1, available, nil
				}
				if path == i.ResetBackup() {
					return 2, available, nil
				}
				return 1, i.Record.MediaSize, nil
			})
			if err := i.checkResetSpace(ctx, true); err == nil || !strings.Contains(err.Error(), "挂载点数据备份") ||
				!strings.Contains(err.Error(), "还差 1 字节") {
				t.Fatalf("expected backup shortage: %v", err)
			}
			available++
			if err := i.checkResetSpace(ctx, true); err != nil {
				t.Fatalf("exact backup space rejected: %v", err)
			}
		})
	}
}
