// Package tuner computes single-host database and Linux configuration in MiB.
package tuner

import (
	"fmt"
	"slices"
	"strings"
)

const (
	DM8            = "dm8"
	Kingbase       = "kingbase"
	Vastbase       = "vastbase"
	HighGo         = "highgo"
	Coexist        = "coexist"
	Dedicated      = "dedicated"
	HighGoRoleNote = "hg_sepofpowers 默认启用，由安全保密管理员通过厂商管理函数维护。"
)

var (
	Engines             = [...]string{DM8, Kingbase, Vastbase, HighGo}
	Names               = map[string]string{DM8: "达梦 DM8", Kingbase: "电科金仓 KingbaseES", Vastbase: "海量 Vastbase G100", HighGo: "瀚高 HighGo DB"}
	Ports               = map[string]int{DM8: 5236, Kingbase: 54321, Vastbase: 54322, HighGo: 5866}
	Users               = map[string]string{DM8: "cndbgo-dm", Kingbase: "cndbgo-kb", Vastbase: "cndbgovb", HighGo: "cndbgo-hg"}
	Files               = map[string]string{DM8: "dm.ini", Kingbase: "kingbase.conf", Vastbase: "postgresql.conf", HighGo: "postgresql.conf"}
	MinInstallMemory    = map[string]int{Coexist: 4096, Dedicated: 2048}
	KingbasePreload     = [...]string{"plsql", "sys_stat_statements"}
	DMCompatModes       = map[string]int{"oracle": 2, "mysql": 4, "pg": 7, "sqlserver": 3, "native": 0}
	VastbaseCompatModes = map[string]string{"oracle": "A", "mysql": "B", "pg": "PG", "sqlserver": "MSSQL"}
	Modes               = map[string][]string{
		DM8:      {"oracle", "mysql", "pg", "sqlserver", "native"},
		Kingbase: {"oracle", "mysql", "pg", "sqlserver"},
		Vastbase: {"oracle", "mysql", "pg", "sqlserver"},
		HighGo:   {"pg"},
	}
	HighGoRoles = [...]string{"sysdba", "syssso", "syssao"}
)

type Settings map[string]any

type Options struct {
	// Count must be between one and four when options are supplied.
	Count         int
	CaseSensitive string
	Edition       string
}

type Result struct {
	Engine      string         `json:"engine"`
	Profile     string         `json:"profile"`
	TotalRAM    int            `json:"total_ram_mb"`
	BudgetRAM   int            `json:"budget_ram_mb"`
	CPU         int            `json:"cpu"`
	Disk        string         `json:"disk"`
	Mode        string         `json:"mode"`
	ConfigFile  string         `json:"config_file"`
	Initialize  Settings       `json:"initialize"`
	Settings    Settings       `json:"settings"`
	MemoryCheck map[string]int `json:"memory_check,omitempty"`
	Edition     string         `json:"edition,omitempty"`
	Roles       *[]string      `json:"roles,omitempty"`
	RoleNote    string         `json:"role_note,omitempty"`
}

func CompatibilityMode(db, mode string) (string, error) {
	supported := Modes[db]
	if len(supported) == 0 {
		return "", fmt.Errorf("未知数据库 %s", db)
	}
	mode = strings.ToLower(mode)
	if mode == "" {
		return supported[0], nil
	}
	if !slices.Contains(supported, mode) {
		return "", fmt.Errorf("%s 不支持兼容模式 %s，支持 %s", db, mode, strings.Join(supported, " / "))
	}
	return mode, nil
}

func clamp(value, low, high int) int { return max(low, min(value, high)) }
func mb(value int) string            { return fmt.Sprintf("%dMB", value) }

func percent(value, rate, rounding int) int {
	return value/100*rate + (value%100*rate+rounding)/100
}

func Budget(memory int, profile string, count int) int {
	// Compute floor(memory * 3 / 4) without overflowing int.
	ram := memory/4*3 + memory%4*3/4
	if profile == Coexist {
		return ram / count
	}
	return ram
}

func DMAutoAdjust(ram, cpu int, coexist bool) Settings {
	settings := Settings{"AUTO_ADJ_PARA": 1, "AUTO_ADJ_CPUS": 0, "AUTO_ADJ_MEM": 0}
	if coexist {
		settings["AUTO_ADJ_CPUS"] = clamp(cpu/2, 2, 64)
		settings["AUTO_ADJ_MEM"] = max(1, ram)
		settings["BUFFER"] = clamp(ram/2, 256, 4096)
	}
	return settings
}

func DMSettings(disk, mode string) Settings {
	settings := Settings{"COMPATIBLE_MODE": DMCompatModes[mode], "PK_WITH_CLUSTER": 0, "ENABLE_MONITOR": 1, "MONITOR_SQL_EXEC": 0}
	if disk == "ssd" {
		settings["DIRECT_IO"] = 1
	}
	return settings
}

func DMParameters(memory, ram, cpu int, disk string, coexist bool, mode, caseSensitive string) (Settings, Settings) {
	logSize := 512
	if coexist {
		logSize = 256
	} else if memory >= 16384 {
		logSize = 2048
	}
	initialize := DMAutoAdjust(ram, cpu, coexist)
	initialize["PAGE_SIZE"] = 32
	initialize["EXTENT_SIZE"] = 32
	initialize["LOG_SIZE"] = logSize
	initialize["CHARSET"] = 1
	initialize["CASE_SENSITIVE"] = caseSensitive
	initialize["BLANK_PAD_MODE"] = 1
	initialize["PORT_NUM"] = Ports[DM8]
	return initialize, DMSettings(disk, mode)
}

func walBuffers(shared int) int {
	switch {
	case shared >= 4096:
		return 64
	case shared >= 1024:
		return 32
	default:
		return 16
	}
}

func VastbaseMemory(ram, cpu int, coexist bool, connections int) map[string]int {
	target := min(percent(ram, 72, 50), 98304)
	shared := clamp(ram/4, 128, target*40/100)
	const cstore = 16
	maintenance := clamp(percent(ram, 5, 0), 64, 1024)
	wal := walBuffers(shared)
	preserved := max(1536, 1024+connections*2+wal*4+maintenance*2)
	startup := 2048 + shared + cstore + preserved
	maximum := max(target, (startup+128+255)/256*256)
	reserve := 1024
	if coexist {
		reserve = clamp(ram/4, 192, 384)
	}
	reserve = max(reserve, maximum/12)
	work := clamp(min(ram, 16000)*2/1000, 4, 32)
	active := clamp(min(cpu, 32)*2, 16, 64)
	available := maximum - shared - cstore - reserve - maintenance - wal - 1
	active = min(active, available/4)
	work = min(work, available/active)
	peak := active * work
	return map[string]int{
		"max_process_memory_mb": maximum, "shared_buffers_mb": shared,
		"cstore_buffers_mb": cstore, "os_reserve_mb": reserve,
		"maintenance_work_mem_mb": maintenance, "wal_buffers_mb": wal,
		"preserved_floor_mb": preserved, "startup_required_mb": startup,
		"work_mem_mb": work, "peak_work_mem_mb": peak, "active_work_slots": active,
		"margin_mb": available - peak + 1,
	}
}

func PasswordAuthMethod(db, edition string) string {
	switch {
	case db == Vastbase:
		return "sha256"
	case db == HighGo && edition == "see":
		return "sm3"
	default:
		return "scram-sha-256"
	}
}

func PGConnectionSettings(db, disk, edition string) Settings {
	settings := Settings{"listen_addresses": "'*'", "port": Ports[db], "logging_collector": "on", "log_min_duration_statement": 1000}
	if db == Vastbase {
		settings["password_encryption_type"] = 2
	} else {
		settings["password_encryption"] = "'" + PasswordAuthMethod(db, edition) + "'"
	}
	if disk == "ssd" {
		settings["random_page_cost"], settings["effective_io_concurrency"] = 1.1, 200
	} else if db != Vastbase {
		settings["random_page_cost"], settings["effective_io_concurrency"] = "4.0", 2
	}
	return settings
}

func VastbaseInstallParameters(memory, ram int, coexist bool) (connections, sharedMiB int) {
	if coexist {
		return clamp(ram/4, 50, 200), max(1, ram/4)
	}
	return clamp(memory/32, 100, 500), max(1, memory/4)
}

func PGParameters(db string, memory, ram, cpu int, disk string, coexist bool, edition string) (Settings, map[string]int) {
	settings := PGConnectionSettings(db, disk, edition)
	connections := 200
	if !coexist {
		connections = clamp(memory/32, 500, 1000)
	}
	settings["max_connections"] = connections
	if db == Vastbase {
		bounds := VastbaseMemory(ram, cpu, coexist, connections)
		for _, name := range []string{"max_process_memory", "shared_buffers", "cstore_buffers", "work_mem", "maintenance_work_mem", "wal_buffers"} {
			settings[name] = mb(bounds[name+"_mb"])
		}
		settings["enable_audit"] = "off"
		return settings, bounds
	}
	sharedPercent, timeout := 25, "'15min'"
	if !coexist && memory >= 16384 {
		sharedPercent, timeout = 30, "'30min'"
	}
	shared := clamp(percent(ram, sharedPercent, 0), 128, 32768)
	work := clamp(ram/(connections*10), 4, 64)
	if db == Kingbase {
		work = clamp((ram-shared)/(connections*3), 4, 64)
	}
	wal := clamp(ram/4096, 1, 16)
	parallel := clamp(cpu/2, 2, 4)
	for name, value := range (Settings{
		"shared_buffers": mb(shared), "effective_cache_size": mb(clamp(percent(ram, 70, 0), 512, 98304)),
		"work_mem": mb(work), "maintenance_work_mem": mb(clamp(percent(ram, 6, 0), 64, 2048)),
		"wal_buffers": mb(walBuffers(shared)), "max_wal_size": fmt.Sprintf("%dGB", wal), "min_wal_size": mb(wal * 256),
		"wal_compression": "on", "checkpoint_completion_target": 0.9, "checkpoint_timeout": timeout,
		"max_worker_processes": max(cpu, 8), "max_parallel_workers": max(cpu, 4),
		"max_parallel_workers_per_gather": parallel, "max_parallel_maintenance_workers": parallel,
		"autovacuum": "on", "autovacuum_max_workers": clamp(cpu/2, 3, 6), "autovacuum_naptime": "'1min'",
		"autovacuum_vacuum_scale_factor": 0.1, "autovacuum_analyze_scale_factor": 0.05,
		"default_statistics_target": 200, "log_checkpoints": "on", "log_lock_waits": "on", "log_temp_files": 10240,
	}) {
		settings[name] = value
	}
	if db == Kingbase {
		settings["shared_preload_libraries"] = "'" + strings.Join(KingbasePreload[:], ",") + "'"
		settings["default_transaction_isolation"] = "'read committed'"
	}
	return settings, nil
}

func Calculate(db string, memory, cpu int, disk, profile, mode string, options ...Options) (Result, error) {
	opts := Options{Count: 4, CaseSensitive: "N", Edition: "enterprise"}
	if len(options) > 1 {
		return Result{}, fmt.Errorf("调优参数无效")
	}
	if len(options) == 1 {
		input := options[0]
		opts.Count = input.Count
		if input.CaseSensitive != "" {
			opts.CaseSensitive = input.CaseSensitive
		}
		if input.Edition != "" {
			opts.Edition = input.Edition
		}
	}
	if !slices.Contains(Engines[:], db) || memory < 1 || cpu < 1 || opts.Count < 1 || opts.Count > 4 {
		return Result{}, fmt.Errorf("数据库、内存、CPU 或共存库数量无效")
	}
	if (disk != "ssd" && disk != "hdd") || (profile != Dedicated && profile != Coexist) ||
		(opts.CaseSensitive != "Y" && opts.CaseSensitive != "N") || (opts.Edition != "see" && opts.Edition != "enterprise") {
		return Result{}, fmt.Errorf("调优参数无效")
	}
	mode, err := CompatibilityMode(db, mode)
	if err != nil {
		return Result{}, err
	}
	ram := Budget(memory, profile, opts.Count)
	coexist := profile == Coexist
	result := Result{Engine: db, Profile: profile, TotalRAM: memory, BudgetRAM: ram, CPU: cpu, Disk: disk,
		Mode: mode, ConfigFile: Files[db], Initialize: Settings{}}
	if db == DM8 {
		result.Initialize, result.Settings = DMParameters(memory, ram, cpu, disk, coexist, mode, opts.CaseSensitive)
	} else {
		result.Settings, result.MemoryCheck = PGParameters(db, memory, ram, cpu, disk, coexist, opts.Edition)
	}
	switch db {
	case Vastbase:
		result.Initialize["dbcompatibility"] = VastbaseCompatModes[mode]
	case HighGo:
		roles := []string{}
		if opts.Edition == "see" {
			roles = slices.Clone(HighGoRoles[:])
			result.RoleNote = HighGoRoleNote
		}
		result.Edition, result.Roles = opts.Edition, &roles
	}
	return result, nil
}
