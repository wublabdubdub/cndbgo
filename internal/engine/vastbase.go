package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

func VastbaseKey(password string) (string, error) {
	key := password[:min(15, len(password))]
	if key == password {
		return key, nil
	}
	var lower, upper, digit, symbol bool
	for _, r := range key {
		switch {
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= '0' && r <= '9':
			digit = true
		default:
			symbol = true
		}
	}
	n := 0
	for _, p := range []bool{lower, upper, digit, symbol} {
		if p {
			n++
		}
	}
	if n < 3 {
		return "", fmt.Errorf("Vastbase 加密密钥取登录口令的前 15 字节，其中至少须含大写字母、小写字母、数字、符号中的三类")
	}
	return key, nil
}

func (r *Runtime) installVastbase(ctx context.Context, installer string) (string, error) {
	if err := Empty(r.App); err != nil {
		return "", err
	}
	if err := Empty(r.Data); err != nil {
		return "", err
	}
	key, err := VastbaseKey(r.Password)
	if err != nil {
		return "", err
	}
	home := filepath.Join(r.App, "server")
	if err := os.Mkdir(home, 0o755); err != nil {
		return "", err
	}
	if r.Owner != nil {
		if err := os.Chown(home, r.Owner.UID, r.Owner.GID); err != nil {
			return "", err
		}
	}
	for _, home := range []string{r.App, r.Work} {
		file := filepath.Join(home, ".bashrc")
		if _, err := os.Lstat(file); os.IsNotExist(err) {
			if err := r.write(file, nil, 0o600); err != nil {
				return "", err
			}
		}
	}
	conns, shared := tuner.VastbaseInstallParameters(r.Tuning.TotalRAM, r.Tuning.BudgetRAM, r.Tuning.Profile == tuner.Coexist)
	response := fmt.Sprintf("vastbase_password=%s\nencryption_key=%s\nvastbase_home=%s\nvastbase_data=%s\nport=%d\n"+
		"max_connections=%d\nshared_buffers=%d\ndb_compatibility=%s\nisinitdb=true\n",
		r.Password, key, home, r.Data, r.Port, conns, shared, tuner.VastbaseCompatModes[r.Tuning.Mode])
	rsp := filepath.Join(r.Work, "db_install.rsp")
	if err := r.write(rsp, []byte(response), 0o600); err != nil {
		return "", err
	}
	defer os.Remove(rsp)
	options := r.options()
	options.Dir = filepath.Dir(installer)
	options.Env = bootstrap.Environment(options.Env, map[string]string{"HOME": r.App, "USER": r.User, "LOGNAME": r.User})
	_, runErr := r.run(ctx, installer, []string{"--silent", "-responseFile", rsp}, options)
	rspErr := os.Remove(rsp)
	if rspErr != nil {
		return "", errors.Join(runErr, rspErr)
	}
	pid := nonempty(filepath.Join(r.Data, "postmaster.pid"))
	if runErr != nil && !pid {
		return "", runErr
	}
	payload, err := searchPayload(r.App, r.Work, "vb_ctl")
	if err != nil {
		return "", errors.Join(runErr, err)
	}
	bin := filepath.Join(payload, "bin")
	ctl := filepath.Join(bin, "vb_ctl")
	options.Dir = r.Work
	options.Env = bootstrap.Environment(options.Env, VendorEnvironment(bin))
	probe := options
	probe.Log = nil
	if !pid {
		_, err = r.run(ctx, ctl, []string{"status", "-D", r.Data}, probe)
		pid = err == nil
	}
	if pid {
		_, err = r.run(context.WithoutCancel(ctx), ctl, []string{"stop", "-D", r.Data, "-m", "fast"}, options)
		if err != nil {
			return "", errors.Join(runErr, err)
		}
	}
	if runErr != nil {
		return "", runErr
	}
	if !regular(filepath.Join(r.Data, "postgresql.conf")) {
		return "", fmt.Errorf("Vastbase 静默安装器未生成 postgresql.conf")
	}
	return bin, nil
}

var invalidVBMode = regexp.MustCompile(`(?i)dbcompatibility is not supported|is invalid`)

func (r *Runtime) vastbaseInitialize(ctx context.Context, name string, options bootstrap.CommandOptions) error {
	if err := Empty(r.Data); err != nil {
		return err
	}
	mode := tuner.VastbaseCompatModes[r.Tuning.Mode]
	if mode == "" {
		return fmt.Errorf("未知的 Vastbase 兼容模式 %s", r.Tuning.Mode)
	}
	modes := []string{mode}
	if !r.Strict && mode != "MSSQL" {
		if mode != "PG" {
			modes = append(modes, "PG")
		}
		modes = append(modes, "")
	}
	base := []string{"-D", r.Data, "--nodename", "cndbgo_vastbase", "-U", r.User, "-E", "UTF8", "-w", r.Password}
	for i, mode := range modes {
		var output bytes.Buffer
		probe := options
		probe.Log = &output
		args := slices.Clone(base)
		if mode != "" {
			args = append(args, "--dbcompatibility="+mode)
		}
		out, err := r.run(ctx, name, args, probe)
		if r.Log != nil {
			_, _ = r.Log.Write(output.Bytes())
			_, _ = r.Log.Write(out)
		}
		if err == nil {
			return nil
		}
		if i+1 == len(modes) || !invalidVBMode.Match(append(out, output.Bytes()...)) {
			return err
		}
		if r.Log != nil {
			fmt.Fprintf(r.Log, "[cndbgo] Vastbase 不接受兼容模式 %s，尝试下一种初始化方式。\n", mode)
		}
		if err := ClearData(r.Data); err != nil {
			return err
		}
	}
	return nil
}

// RewriteRemoveIPC updates only the requested systemd section.
func RewriteRemoveIPC(content, section string) string {
	header := "[" + section + "]"
	seen, active, written := false, false, false
	var result []string
	for _, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") {
			if active && !written {
				result = append(result, "RemoveIPC=no")
				written = true
			}
			active = trim == header
			seen = seen || active
		}
		key, _, assign := strings.Cut(strings.TrimSpace(strings.TrimLeft(trim, "#;")), "=")
		if active && assign && strings.TrimSpace(key) == "RemoveIPC" {
			if !written {
				result = append(result, "RemoveIPC=no")
				written = true
			}
			continue
		}
		if content != "" {
			result = append(result, line)
		}
	}
	if !seen {
		result = append(result, header)
	}
	if !written {
		result = append(result, "RemoveIPC=no")
	}
	return strings.Join(result, "\n") + "\n"
}

func updateRemoveIPC(path, section string) (bool, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		path = resolved
	} else if !os.IsNotExist(err) {
		return false, err
	}
	content, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("RemoveIPC 目标不是普通文件 %s", path)
		}
		mode = info.Mode().Perm()
	}
	updated := RewriteRemoveIPC(string(content), section)
	if updated == string(content) {
		return false, nil
	}
	return true, WriteOwned(path, []byte(updated), mode, nil)
}

func PrepareHost(ctx context.Context, production bool, media Media, log bootstrap.CommandOptions) error {
	if !production || runtime.GOOS != "linux" || os.Geteuid() != 0 || media.Installer == "" {
		return nil
	}
	return prepareIPC(ctx, "/etc/systemd/logind.conf", "/usr/lib/systemd/system/systemd-logind.service", bootstrap.Run, log)
}

func prepareIPC(ctx context.Context, config, unit string, run bootstrap.Runner, options bootstrap.CommandOptions) error {
	changed, err := updateRemoveIPC(config, "Login")
	if err != nil {
		return err
	}
	if regular(unit) {
		update, err := updateRemoveIPC(unit, "Service")
		if err != nil {
			return err
		}
		changed = changed || update
	}
	if changed {
		if _, err := run(ctx, "systemctl", []string{"daemon-reload"}, options); err == nil {
			_, _ = run(ctx, "systemctl", []string{"restart", "systemd-logind"}, options)
		}
	}
	return nil
}
