package tuner

import (
	"reflect"
	"strings"
	"testing"
)

func TestEngineDefaultsAndModes(t *testing.T) {
	for _, tc := range []struct {
		db, name, user, mode string
		port                 int
	}{
		{DM8, "达梦 DM8", "cndbgo-dm", "oracle", 5236},
		{Kingbase, "电科金仓 KingbaseES", "cndbgo-kb", "oracle", 54321},
		{Vastbase, "海量 Vastbase G100", "cndbgovb", "oracle", 54322},
		{HighGo, "瀚高 HighGo DB", "cndbgo-hg", "pg", 5866},
	} {
		t.Run(tc.db, func(t *testing.T) {
			mode, err := CompatibilityMode(tc.db, "")
			if err != nil || mode != tc.mode || Ports[tc.db] != tc.port || Users[tc.db] != tc.user || Names[tc.db] != tc.name {
				t.Fatalf("defaults %q %d %q %q, %v", mode, Ports[tc.db], Users[tc.db], Names[tc.db], err)
			}
		})
	}
	if MinInstallMemory[Coexist] != 4096 || MinInstallMemory[Dedicated] != 2048 {
		t.Fatal(MinInstallMemory)
	}
}

func TestCalculateDMAndPostgresBoundaries(t *testing.T) {
	dm, err := Calculate(DM8, 16384, 1, "ssd", Dedicated, "MySQL", Options{Count: 1, CaseSensitive: "Y"})
	if err != nil {
		t.Fatal(err)
	}
	if dm.BudgetRAM != 12288 || dm.Initialize["LOG_SIZE"] != 2048 || dm.Initialize["BUFFER"] != nil ||
		dm.Initialize["CASE_SENSITIVE"] != "Y" || dm.Settings["COMPATIBLE_MODE"] != 4 || dm.Settings["DIRECT_IO"] != 1 {
		t.Fatalf("DM8 %#v", dm)
	}
	if got := DMAutoAdjust(32768, 1024, true); !reflect.DeepEqual(got, Settings{
		"AUTO_ADJ_PARA": 1, "AUTO_ADJ_CPUS": 64, "AUTO_ADJ_MEM": 32768, "BUFFER": 4096,
	}) {
		t.Fatal(got)
	}
	if got := DMAutoAdjust(0, 1, true); got["AUTO_ADJ_MEM"] != 1 || got["BUFFER"] != 256 || got["AUTO_ADJ_CPUS"] != 2 {
		t.Fatal(got)
	}
	kb, err := Calculate(Kingbase, 16383, 2, "hdd", Dedicated, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range (Settings{
		"shared_buffers": "3071MB", "wal_buffers": "32MB", "checkpoint_timeout": "'15min'", "max_connections": 511,
		"random_page_cost": "4.0", "effective_io_concurrency": 2, "work_mem": "6MB",
		"shared_preload_libraries": "'plsql,sys_stat_statements'",
	}) {
		if kb.Settings[name] != want {
			t.Errorf("%s = %v, want %v", name, kb.Settings[name], want)
		}
	}
	kb, err = Calculate(Kingbase, 1024*1024, 128, "ssd", Dedicated, "")
	if err != nil || kb.Settings["shared_buffers"] != "32768MB" || kb.Settings["max_wal_size"] != "16GB" ||
		kb.Settings["effective_cache_size"] != "98304MB" || kb.Settings["max_parallel_workers_per_gather"] != 4 ||
		kb.Settings["checkpoint_timeout"] != "'30min'" || kb.Settings["work_mem"] != "64MB" {
		t.Fatalf("large Kingbase %#v, %v", kb.Settings, err)
	}
	hg, err := Calculate(HighGo, 4096, 8, "ssd", Coexist, "", Options{Count: 4, Edition: "see"})
	if err != nil || hg.Roles == nil || !reflect.DeepEqual(*hg.Roles, HighGoRoles[:]) ||
		hg.RoleNote != HighGoRoleNote || hg.Settings["password_encryption"] != "'sm3'" ||
		hg.Settings["work_mem"] != "4MB" || hg.BudgetRAM != 768 {
		t.Fatalf("HighGo %#v, %v", hg, err)
	}
}

func TestVastbaseBoundsAndInstallParameters(t *testing.T) {
	for _, memory := range []int{1, 4096, 6144, 16384, 131072, 262144} {
		for count := 1; count <= 4; count++ {
			r, err := Calculate(Vastbase, memory, 32, "hdd", Coexist, "sqlserver", Options{Count: count})
			if err != nil {
				t.Fatal(err)
			}
			b := r.MemoryCheck
			if b["max_process_memory_mb"] < b["startup_required_mb"]+128 || b["margin_mb"] < 1 ||
				b["work_mem_mb"] < 4 || b["work_mem_mb"] > 32 || b["max_process_memory_mb"] > 98304 ||
				r.Initialize["dbcompatibility"] != "MSSQL" || r.Settings["random_page_cost"] != nil ||
				r.Settings["password_encryption_type"] != 2 {
				t.Fatalf("memory %d count %d result %#v", memory, count, r)
			}
		}
	}
	for _, tc := range []struct {
		memory, ram, conns, shared int
		coexist                    bool
	}{
		{1, 0, 50, 1, true}, {4096, 768, 192, 192, true}, {16384, 3072, 200, 768, true},
		{2048, 1536, 100, 512, false}, {4096, 3072, 128, 1024, false},
		{6889, 5166, 215, 1722, false}, {8192, 6144, 256, 2048, false}, {16384, 12288, 500, 4096, false},
	} {
		conns, shared := VastbaseInstallParameters(tc.memory, tc.ram, tc.coexist)
		if conns != tc.conns || shared != tc.shared {
			t.Errorf("%#v got %d %d", tc, conns, shared)
		}
	}
}

func TestLinuxBaselineAndInvalidOptions(t *testing.T) {
	baseline := LinuxBaseline(8192, 65536, nil)
	if !strings.Contains(baseline["sysctl.d/99-cndbgo.conf"], "kernel.shmmax = 6442450944\nkernel.shmall = 98304\n") ||
		baseline["systemd/logind.conf.d/99-cndbgo.conf"] != "[Login]\nRemoveIPC=no\n" {
		t.Fatal(baseline)
	}
	limits := baseline["security/limits.d/99-cndbgo.conf"]
	if strings.Count(limits, "\n") != 32 || !strings.HasPrefix(limits, "cndbgo-dm soft nofile 1048576\n") ||
		!strings.HasSuffix(limits, "cndbgo-hg hard memlock unlimited\n") || Limits(map[string]string{}) != "" {
		t.Fatal(limits)
	}
	for _, opts := range []Options{{Count: 0}, {Count: 5}, {Count: 1, CaseSensitive: "x"}, {Count: 1, Edition: "other"}} {
		if _, err := Calculate(DM8, 4096, 4, "ssd", Coexist, "", opts); err == nil {
			t.Fatalf("accepted %#v", opts)
		}
	}
	if _, err := Calculate(HighGo, 4096, 2, "hdd", Dedicated, "native"); err == nil {
		t.Fatal("accepted unsupported mode")
	}
}
