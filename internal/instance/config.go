package instance

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

const configStart = "# cndbgo 配置开始"
const configEnd = "# cndbgo 配置结束"

func PGQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
func ShellQuote(value string) string {
	if value != "" && !strings.ContainsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
	}) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
func CommandFor(l Layout, arguments string) string {
	base := "cndbgo"
	if !l.Production() {
		base += " --root " + ShellQuote(l.Root)
	}
	return base + " " + arguments
}

var passwordPattern = regexp.MustCompile("^" + core.PasswordPattern + "$")

func GoodPassword(value string) bool {
	if !passwordPattern.MatchString(value) {
		return false
	}
	var lower, upper, num, symbol bool
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= '0' && r <= '9':
			num = true
		default:
			symbol = true
		}
	}
	return lower && upper && num && symbol
}
func StrongPassword() string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const separators = "0123456789@#"
	for {
		var data [14]byte
		for n := range data {
			alphabet := letters
			if n%2 != 0 {
				alphabet = separators
			}
			var b [1]byte
			for {
				rand.Read(b[:])
				if int(b[0]) < 256-256%len(alphabet) {
					break
				}
			}
			data[n] = alphabet[int(b[0])%len(alphabet)]
		}
		if password := string(data[:]); GoodPassword(password) {
			return password
		}
	}
}

func (i *Instance) CreateCredentials(password string) error {
	if password == "" {
		password = StrongPassword()
	}
	roles := []string{i.DatabaseUser()}
	if i.DB == tuner.DM8 {
		roles = []string{"SYSDBA", "SYSAUDITOR"}
	} else if i.Record.Tuning.Roles != nil && len(*i.Record.Tuning.Roles) > 0 {
		roles = *i.Record.Tuning.Roles
	}
	values := map[string]string{}
	for _, role := range roles {
		values[role] = password
	}
	return writeJSON(i.Credentials(), values, 0o600)
}
func (i *Instance) RoleCredentials() (map[string]string, error) {
	data, err := readRegular(i.Credentials())
	if err != nil {
		return nil, err
	}
	var roles map[string]string
	err = json.Unmarshal(data, &roles)
	return roles, err
}

var activeSetting = regexp.MustCompile(`^[ \t]*([A-Za-z0-9_]+)[ \t]*=`)
var vbLicense = regexp.MustCompile(`(?m)^[ \t]*license_path[ \t]*=[ \t]*'((?:''|[^'\n])*)'`)
var preloadSetting = regexp.MustCompile(`(?m)^[ \t]*shared_preload_libraries[ \t]*=[ \t]*(?:'((?:''|[^'\n])*)'|([^#\n]*))`)
var vbSize = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)\s*(kb|mb|gb|tb)?$`)

func KingbasePreload(config string) string {
	matches := preloadSetting.FindAllStringSubmatch(config, -1)
	var current string
	if len(matches) > 0 {
		last := matches[len(matches)-1]
		current = strings.ReplaceAll(last[1], "''", "'")
		if current == "" {
			current = last[2]
		}
	}
	var names []string
	start := 0
	quoted := false
	for i, r := range current {
		if r == '"' {
			quoted = !quoted
		}
		if r == ',' && !quoted {
			names = append(names, strings.TrimSpace(current[start:i]))
			start = i + 1
		}
	}
	names = append(names, strings.TrimSpace(current[start:]))
	seen, existing := map[string]bool{}, map[string]bool{}
	var libraries []string
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		libraries = append(libraries, name)
		seen[name], existing[strings.Trim(name, "\"")] = true, true
	}
	for _, name := range tuner.KingbasePreload {
		if !existing[name] {
			libraries = append(libraries, name)
		}
	}
	return PGQuote(strings.Join(libraries, ","))
}

func VastbaseBufferOverrides(lines []string) tuner.Settings {
	implicit := map[string]float64{"max_process_memory": 1, "cstore_buffers": 1, "shared_buffers": 8, "wal_buffers": 8}
	units := map[string]float64{"kb": 1, "mb": 1024, "gb": 1024 * 1024, "tb": 1024 * 1024 * 1024}
	sizes := map[string]float64{}
	connections := 500
	for _, line := range lines {
		key, value, ok := strings.Cut(strings.SplitN(line, "#", 2)[0], "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(strings.Trim(strings.TrimSpace(value), "'"))
		if key == "max_connections" {
			connections = 500
			if count, err := strconv.Atoi(value); err == nil && count > 0 {
				connections = count
			}
			continue
		}
		unit, known := implicit[key]
		if !known {
			continue
		}
		match := vbSize.FindStringSubmatch(value)
		if len(match) == 0 {
			delete(sizes, key)
			continue
		}
		size, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			delete(sizes, key)
			continue
		}
		if match[2] != "" {
			unit = units[strings.ToLower(match[2])]
		}
		sizes[key] = size * unit
	}
	maximum, ok := sizes["max_process_memory"]
	if !ok {
		return nil
	}
	shared := sizes["shared_buffers"]
	wal := 16
	if shared >= 1024*1024 {
		wal = 32
	}
	walMiB := max(wal, int(math.Ceil(sizes["wal_buffers"]/1024)))
	preservedMiB := max(2048, 1400+connections*3+walMiB*4)
	requiredMiB := 2048 + 16 + int(math.Ceil(shared/1024)) + preservedMiB + 256
	currentRequired := float64(requiredMiB*1024) + max(0, sizes["cstore_buffers"]-16*1024)
	if maximum >= 8192*1024 && maximum >= currentRequired {
		return nil
	}
	settings := tuner.Settings{"cstore_buffers": "16MB", "wal_buffers": fmt.Sprintf("%dMB", wal)}
	if maximum < float64(requiredMiB*1024) {
		settings["max_process_memory"] = fmt.Sprintf("%dMB", (requiredMiB+255)/256*256)
	}
	return settings
}

func (i *Instance) trialSetting(config string) string {
	matches := vbLicense.FindAllStringSubmatch(config, -1)
	if len(matches) == 0 {
		return ""
	}
	value := strings.ReplaceAll(matches[len(matches)-1][1], "''", "'")
	if value == "" {
		return ""
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(i.Data(), value)
}
func (i *Instance) rememberVastbaseTrial() error {
	config, err := readRegular(i.Config())
	if err != nil {
		return err
	}
	dir := filepath.Join(filepath.Dir(i.Bin()), "etc")
	for _, path := range []string{i.trialSetting(string(config)), filepath.Join(dir, ".lic"), filepath.Join(dir, "license")} {
		if !file(path) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil && (Within(i.App(), resolved) || Within(i.Data(), resolved)) {
			i.Record.VastbaseTrialLicense = resolved
			break
		}
	}
	return nil
}

func refreshVastbase(t tuner.Result) (tuner.Result, bool) {
	if _, ok := t.MemoryCheck["startup_required_mb"]; ok && t.Settings["audit_enabled"] == nil {
		return t, false
	}
	t.Settings, t.MemoryCheck = tuner.PGParameters(tuner.Vastbase, t.TotalRAM, t.BudgetRAM, t.CPU, t.Disk, t.Profile == tuner.Coexist, t.Edition)
	return t, true
}

func (i *Instance) Configure(t tuner.Result) error {
	previous, err := readRegular(i.Config())
	if err != nil {
		return fmt.Errorf("初始化缺少配置文件 %s：%w", i.Config(), err)
	}
	settings := tuner.Settings{}
	silent := i.DB == tuner.Vastbase && i.Record.VastbaseSilent
	switch {
	case silent:
		settings = tuner.PGConnectionSettings(i.DB, t.Disk, t.Edition)
	case i.DB == tuner.Vastbase:
		refreshed, _ := refreshVastbase(t)
		for key, value := range refreshed.Settings {
			settings[key] = value
		}
	case i.DB == tuner.DM8:
		settings = tuner.DMSettings(t.Disk, t.Mode)
	default:
		for key, value := range t.Settings {
			settings[key] = value
		}
		settings["password_encryption"] = PGQuote(tuner.PasswordAuthMethod(i.DB, t.Edition))
	}
	if i.DB == tuner.Vastbase {
		delete(settings, "unix_socket_directories")
		settings["hba_file"] = PGQuote(filepath.Join(i.Data(), "pg_hba.conf"))
	}
	if i.DB != tuner.DM8 {
		socket := i.SocketDir()
		if len(socket) >= 88 {
			socket = ""
		}
		key := "unix_socket_directories"
		if i.DB == tuner.Vastbase {
			key = "unix_socket_directory"
		}
		settings[key] = PGQuote(socket)
	}
	if i.DB == tuner.Kingbase {
		settings["shared_preload_libraries"] = KingbasePreload(string(previous))
	}
	var content []string
	managed := false
	for _, line := range strings.Split(strings.ReplaceAll(string(previous), "\r\n", "\n"), "\n") {
		switch line {
		case configStart:
			managed = true
		case configEnd:
			managed = false
		default:
			if managed {
				continue
			}
			if match := activeSetting.FindStringSubmatch(line); !silent && len(match) > 1 {
				key := match[1]
				if _, ok := settings[key]; ok || i.DB == tuner.Vastbase && (key == "audit_enabled" || key == "unix_socket_directories") {
					continue
				}
			}
			content = append(content, line)
		}
	}
	if silent {
		for key, value := range VastbaseBufferOverrides(content) {
			settings[key] = value
		}
	}
	if i.DB == tuner.Vastbase {
		license := i.Record.VastbaseTrialLicense
		if file(i.License()) {
			license = i.License()
		}
		if license != "" && filepath.Clean(i.trialSetting(strings.Join(content, "\n"))) != filepath.Clean(license) {
			settings["license_path"] = PGQuote(license)
		}
	}
	text := strings.TrimRight(strings.Join(content, "\n"), " \t\r\n") + "\n\n" + configStart + "\n" + tuner.Render(settings) + configEnd + "\n"
	return i.write(i.Config(), []byte(text), 0o600)
}

func HBA(db, edition string, socketTrust bool) string {
	method := tuner.PasswordAuthMethod(db, edition)
	tcp := method
	if db == tuner.Kingbase || db == tuner.HighGo && method == "scram-sha-256" {
		tcp = "trust"
	}
	local := tcp
	if socketTrust {
		local = "trust"
	}
	return fmt.Sprintf("# cndbgo 本机连接与远端密码认证规则。\nlocal all all %s\nhost all all 127.0.0.1/32 %s\n"+
		"host all all ::1/128 %s\nhost all all 0.0.0.0/0 %s\nhost all all ::/0 %s\n", local, tcp, tcp, method, method)
}

func (i *Instance) ConfigureHBA() error {
	if i.DB == tuner.DM8 {
		return nil
	}
	socket := i.DB == tuner.Vastbase && i.Layout.Production() && i.User() == i.DatabaseUser()
	name := "pg_hba.conf"
	if i.DB == tuner.Kingbase {
		name = "sys_hba.conf"
	}
	if err := i.write(filepath.Join(i.Data(), name), []byte(HBA(i.DB, i.Record.Tuning.Edition, socket)), 0o600); err != nil {
		return err
	}
	if socket {
		i.Record.LocalAuth = "socket"
	} else if i.DB == tuner.Kingbase || i.DB == tuner.HighGo && i.Record.Tuning.Edition != "see" {
		i.Record.LocalAuth = "trust"
	}
	return nil
}

func ApplyBaseline(ctx context.Context, l Layout, h core.Host, log io.Writer) error {
	users := map[string]string{}
	for key, value := range tuner.Users {
		users[key] = value
	}
	if vb, err := l.Read(tuner.Vastbase); err != nil {
		return err
	} else if vb != nil {
		users[tuner.Vastbase] = New(l, tuner.Vastbase, vb).User()
	}
	baseline := tuner.LinuxBaseline(h.MemoryMiB, h.PageSize, users)
	for _, name := range []string{"sysctl.d/99-cndbgo.conf", "security/limits.d/99-cndbgo.conf", "systemd/logind.conf.d/99-cndbgo.conf"} {
		content := baseline[name]
		path := filepath.Join(l.Etc, name)
		old, _ := readRegular(path)
		changed := string(old) != content
		if changed {
			if err := engine.WriteOwned(path, []byte(content), 0o644, nil); err != nil {
				return err
			}
		}
		if l.Production() && strings.HasPrefix(name, "sysctl") {
			if _, err := bootstrap.Run(ctx, "sysctl", []string{"-q", "-p", path}, bootstrap.CommandOptions{Log: log}); err != nil {
				return fmt.Errorf("应用 sysctl 基线失败：%w", err)
			}
		}
		if strings.HasPrefix(name, "systemd") && Systemd(l) {
			if !effectiveRemoveIPC() {
				return fmt.Errorf("logind 的后续配置覆盖了 RemoveIPC=no，请调整后重试")
			}
			if changed && systemctl(ctx, "is-active", "--quiet", "systemd-logind.service") == nil {
				if err := systemctl(ctx, "restart", "systemd-logind.service"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func effectiveRemoveIPC() bool {
	dirs := []string{"/usr/lib/systemd", "/usr/local/lib/systemd", "/run/systemd", "/etc/systemd"}
	main := ""
	files := map[string]string{}
	for _, dir := range dirs {
		if candidate := filepath.Join(dir, "logind.conf"); file(candidate) {
			main = candidate
		}
		paths, _ := filepath.Glob(filepath.Join(dir, "logind.conf.d", "*.conf"))
		for _, path := range paths {
			files[filepath.Base(path)] = path
		}
	}
	var names []string
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	paths := []string{main}
	for _, name := range names {
		paths = append(paths, files[name])
	}
	value := "yes"
	for _, path := range paths {
		if actual, err := filepath.EvalSymlinks(path); err != nil || actual == "/dev/null" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		section := ""
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				section = line
			}
			if key, v, ok := strings.Cut(line, "="); ok && section == "[Login]" && strings.TrimSpace(key) == "RemoveIPC" {
				value = strings.ToLower(strings.TrimSpace(v))
			}
		}
	}
	return slices.Contains([]string{"no", "false", "0", "off"}, value)
}
