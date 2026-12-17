package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"golang.org/x/sys/unix"
)

func logFile(path string) (*os.File, error) {
	f, err := openRegular(path, unix.O_WRONLY|unix.O_CREAT|unix.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func envList(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}

func Systemd(l Layout) bool {
	if !l.Production() || bootstrap.SystemTool("systemctl") == "" {
		return false
	}
	info, err := os.Stat("/run/systemd/system")
	return err == nil && info.IsDir()
}
func systemctl(ctx context.Context, args ...string) error {
	return hostCommand(ctx, "systemctl", args...)
}

func UnitArg(value string) string {
	return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%").Replace(value) + "\""
}
func (i *Instance) UnitText() string {
	signal := "SIGINT"
	if i.DB == tuner.DM8 {
		signal = "SIGTERM"
	}
	var env lines
	for _, item := range envList(i.Environment()) {
		env = append(env, "Environment="+UnitArg(item))
	}
	command := i.Command()
	for n, value := range command {
		if strings.ContainsAny(value, " \t\r\n\\\"'$") {
			command[n] = UnitArg(strings.ReplaceAll(value, "$", "$$"))
		} else {
			command[n] = strings.ReplaceAll(value, "%", "%%")
		}
	}
	work := strings.ReplaceAll(i.Data(), "%", "%%")
	if strings.HasSuffix(work, " ") || strings.HasSuffix(work, "\\") {
		work += "/."
	}
	return fmt.Sprintf("[Unit]\nDescription=cndbgo %s 数据库服务\nAfter=network.target\n\n[Service]\nType=simple\nUser=%s\nGroup=%s\n"+
		"WorkingDirectory=%s\n%s\nExecStart=%s\nKillSignal=%s\nKillMode=mixed\nTimeoutStopSec=90\nRestart=on-failure\nRestartSec=3\n"+
		"LimitNOFILE=1048576\nLimitNPROC=65536\nLimitSTACK=32M\nLimitMEMLOCK=infinity\nUMask=0077\n\n[Install]\nWantedBy=multi-user.target\n",
		i.DB, i.User(), i.User(), work, strings.Join(env, "\n"), strings.Join(command, " "), signal)
}

type lines []string

var selinuxDisabled = regexp.MustCompile(`(?im)^[ \t]*SELINUX[ \t]*=[ \t]*disabled[ \t]*(?:#.*)?$`)

func (i *Instance) RestoreSELinux(ctx context.Context, unit string) {
	if !i.Layout.Production() || runtime.GOOS != "linux" {
		return
	}
	out, _ := bootstrap.Run(ctx, "getenforce", nil, bootstrap.CommandOptions{})
	value := strings.ToLower(strings.TrimSpace(string(out)))
	configuration, _ := os.ReadFile("/etc/selinux/config")
	if value == "disabled" || value == "" && selinuxDisabled.Match(configuration) {
		return
	}
	if tool := bootstrap.SystemTool("restorecon"); tool != "" {
		args := []string{"-RF", i.Base()}
		if unit != "" {
			args = append(args, i.App(), i.SocketDir(), i.ClientEntry(), unit)
		}
		_, _ = bootstrap.Run(ctx, tool, args, bootstrap.CommandOptions{})
	} else if value == "enforcing" || value == "permissive" || file("/sys/fs/selinux/enforce") {
		if tool := bootstrap.SystemTool("chcon"); tool != "" {
			_, _ = bootstrap.Run(ctx, tool, []string{"-R", "-h", "-t", "var_lib_t", i.Base()}, bootstrap.CommandOptions{})
			if unit != "" {
				_, _ = bootstrap.Run(ctx, tool, []string{"-R", "-h", "-t", "usr_t", i.App(), i.ClientEntry()}, bootstrap.CommandOptions{})
			}
		}
	}
}

func (i *Instance) Register(ctx context.Context) error {
	unit := filepath.Join(i.Layout.Etc, "systemd/system", i.Unit())
	if i.Layout.Production() {
		if err := writeInstanceFile(unit, []byte(i.UnitText()), 0o644); err != nil {
			return err
		}
		i.RestoreSELinux(ctx, unit)
	}
	if Systemd(i.Layout) {
		if err := systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
		return systemctl(ctx, "enable", i.Unit())
	}
	if i.DB == tuner.DM8 {
		return i.publishLauncher("dm_service")
	}
	return nil
}

type pidRecord struct {
	PID   int    `json:"pid"`
	Token string `json:"token"`
}

func (i *Instance) CurrentPID() int {
	var saved pidRecord
	data, err := readRegular(i.PIDFile())
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Token == "" || processToken(saved.PID) != saved.Token {
		return 0
	}
	return saved.PID
}
func (i *Instance) IsRunning(ctx context.Context) bool {
	if Systemd(i.Layout) {
		return systemctl(ctx, "is-active", "--quiet", i.Unit()) == nil
	}
	return i.CurrentPID() > 0
}
func Listening(port int) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 250*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

type portProbeKey struct{}

// WithPortProbe supplies a port readiness check for instance operations on ctx.
// Command-line invocations use Listening.
func WithPortProbe(ctx context.Context, probe func(int) bool) context.Context {
	return context.WithValue(ctx, portProbeKey{}, probe)
}

func portProbe(ctx context.Context) func(int) bool {
	probe, _ := ctx.Value(portProbeKey{}).(func(int) bool)
	return probe
}

func (i *Instance) portOpen(ctx context.Context) bool {
	if probe := portProbe(ctx); probe != nil {
		return probe(i.Port())
	}
	return Listening(i.Port())
}

func (i *Instance) startupSQLClient(ctx context.Context) string {
	if !i.Layout.Production() || portProbe(ctx) != nil {
		return ""
	}
	switch i.DB {
	case tuner.Kingbase, tuner.HighGo:
		return i.executableClient()
	case tuner.Vastbase:
		return i.vastbaseSocketClient()
	default:
		return ""
	}
}

func (i *Instance) startupSQLReady(ctx context.Context, client string) bool {
	if client == "" {
		return true
	}
	if i.DB == tuner.Vastbase {
		return i.socketReady(ctx, client)
	}
	return i.tcpSQLReady(ctx, client)
}

func (i *Instance) waitStarted(ctx context.Context, client string) (ready, tcpReady bool) {
	ctx, cancel := context.WithTimeout(ctx, i.StartTimeout)
	defer cancel()
	for ctx.Err() == nil && i.IsRunning(ctx) {
		if i.portOpen(ctx) {
			tcpReady = true
			if ctx.Err() == nil && i.startupSQLReady(ctx, client) {
				return true, true
			}
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			break
		}
	}
	return false, tcpReady
}

func (i *Instance) launch(ctx context.Context) error {
	if Systemd(i.Layout) {
		return systemctl(ctx, "start", i.Unit())
	}
	var groups []uint32
	if i.Layout.Production() && i.DB == tuner.DM8 && i.Record.DM8OriginalMembers != nil {
		if gid, _, err := groupInfo(ctx, "dmdba"); err == nil && gid >= 0 {
			groups = []uint32{uint32(gid)}
		}
	}
	setup, err := i.asUser(groups...)
	if err != nil {
		return err
	}
	log, err := logFile(i.Log())
	if err != nil {
		return err
	}
	defer log.Close()
	args := i.Command()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = i.Data(), envList(i.Environment()), log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	setup(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	token := processToken(cmd.Process.Pid)
	if token == "" {
		_ = cmd.Process.Kill()
		return fmt.Errorf("无法读取 %s 的进程标识，请检查 %s", i.DB, i.Log())
	}
	if err := writeJSON(i.PIDFile(), pidRecord{cmd.Process.Pid, token}, 0o644); err != nil {
		if processToken(cmd.Process.Pid) == token {
			_ = cmd.Process.Kill()
		}
		return err
	}
	return nil
}
func (i *Instance) acceptStarted(update bool) error {
	if update || i.Record.Installed != nil && !*i.Record.Installed || i.Record.Phase == NeedLicense {
		i.Record.Phase, i.Record.Installed = Ready, boolPtr(true)
		return i.Save()
	}
	return nil
}

func (i *Instance) Start(ctx context.Context) error {
	if i.Record.Bin == "" || i.Record.Server == "" {
		return fmt.Errorf("%s 的安装或重建未完成", i.DB)
	}
	if err := i.checkManagedData(); err != nil {
		return err
	}
	RefreshClients(i.Layout)
	running, portOpen := i.IsRunning(ctx), i.portOpen(ctx)
	client := i.startupSQLClient(ctx)
	if running && portOpen && client == "" {
		return i.acceptStarted(false)
	}
	if portOpen && !running {
		return fmt.Errorf("端口 %d 已被占用", i.Port())
	}
	if !running && i.DB == tuner.HighGo && file(i.Config()) {
		log, err := logFile(i.Log())
		if err != nil {
			return err
		}
		r, err := i.engineRuntime("", log)
		if err == nil {
			err = r.PrepareSSL(ctx, bootstrap.SystemTool)
		}
		log.Close()
		if err != nil {
			return err
		}
	}
	update := false
	var refreshed = i.Record.Tuning
	if !running && i.DB == tuner.Vastbase && !i.Record.VastbaseSilent && i.Record.Tuning.CPU > 0 {
		refreshed, update = refreshVastbase(i.Record.Tuning)
		if update {
			if err := i.Configure(refreshed); err != nil {
				return err
			}
		}
	}
	checkLicense := i.DB != tuner.DM8
	offsets := map[string]logOffset{}
	var journal []string
	if checkLicense {
		offsets = i.startupOffsets()
		if Systemd(i.Layout) {
			journal = []string{"-u", i.Unit(), "--no-pager", "-o", "cat"}
			since := time.Now()
			out, _ := bootstrap.Run(ctx, "journalctl", append(slices.Clone(journal), "-n", "1", "--show-cursor"), bootstrap.CommandOptions{})
			if _, cursor, found := strings.Cut(string(out), "-- cursor: "); found {
				journal = append(journal, "--after-cursor="+strings.TrimSpace(cursor))
			} else {
				journal = append(journal, fmt.Sprintf("--since=@%.6f", float64(since.UnixMicro())/1e6))
			}
		}
	}
	err := error(nil)
	if !running {
		err = i.launch(ctx)
	}
	if err == nil {
		ready, tcpReady := i.waitStarted(ctx, client)
		if ready {
			if update {
				i.Record.Tuning = refreshed
			}
			return i.acceptStarted(update)
		}
		state := fmt.Sprintf("未监听 %d", i.Port())
		if client != "" && (portOpen || tcpReady) {
			state = "本机 TCP SQL 未就绪"
			if i.DB == tuner.Vastbase {
				state = "本机 Unix Socket SQL 未就绪"
			}
		}
		diagnostics := i.Log()
		if Systemd(i.Layout) {
			diagnostics = "journalctl -u " + i.Unit()
		}
		err = fmt.Errorf("%s %s，请检查启动日志 %s", i.DB, state, diagnostics)
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}
	if running && portOpen {
		return err
	}
	clean := context.WithoutCancel(ctx)
	if stopErr := i.Stop(clean); stopErr != nil {
		return errors.Join(err, stopErr)
	}
	if checkLicense && ctx.Err() == nil && i.startupLicenseError(clean, offsets, journal) {
		i.Record.Phase, i.Record.Installed = NeedLicense, boolPtr(true)
		if saveErr := i.Save(); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		return i.licenseRequired()
	}
	if i.Record.Phase == NeedLicense && ctx.Err() == nil {
		i.Record.Phase = Ready
		if saveErr := i.Save(); saveErr != nil {
			return errors.Join(err, saveErr)
		}
	}
	return err
}

type StopTimeout struct {
	DB  string
	PID int
}

func (e *StopTimeout) Error() string {
	return fmt.Sprintf("%s 未正常停止，当前进程号 %d", e.DB, e.PID)
}
func (i *Instance) Stop(ctx context.Context) error {
	if Systemd(i.Layout) {
		err := systemctl(ctx, "stop", i.Unit())
		if err != nil {
			out, _ := bootstrap.Run(ctx, "systemctl", []string{"show", "-p", "LoadState", i.Unit()}, bootstrap.CommandOptions{})
			if strings.TrimSpace(string(out)) != "LoadState=not-found" {
				return err
			}
		}
		return nil
	}
	if pid := i.CurrentPID(); pid > 0 {
		signal := unix.SIGINT
		if i.DB == tuner.DM8 {
			signal = unix.SIGTERM
		}
		if err := unix.Kill(pid, signal); err != nil && err != unix.ESRCH {
			return err
		}
		deadline := time.Now().Add(i.StopTimeout)
		for i.CurrentPID() != 0 {
			if time.Now().After(deadline) {
				return &StopTimeout{i.DB, pid}
			}
			if err := sleep(ctx, 100*time.Millisecond); err != nil {
				return err
			}
		}
	}
	return removeFile(i.PIDFile())
}
func (i *Instance) Restart(ctx context.Context) error {
	if err := i.Stop(ctx); err != nil {
		return err
	}
	return i.Start(ctx)
}
func (i *Instance) State(ctx context.Context) string {
	if i.Record.Phase == NeedLicense {
		return "待授权"
	}
	if i.Record.Phase == "resetting" || i.Record.ResetBackup {
		return "重建未完成"
	}
	if i.Record.Phase != Ready || i.Record.Bin == "" {
		return "安装未完成"
	}
	if i.IsRunning(ctx) {
		return "运行中"
	}
	if RetryableInstall(i.Record) {
		return "安装未完成"
	}
	if i.Record.LicenseRequired && !i.HasLicense() {
		return "待授权"
	}
	return "已停止"
}

type logOffset struct {
	file os.FileInfo
	size int64
}

func (i *Instance) startupLogPaths() []string {
	result := []string{i.Log()}
	for _, name := range []string{"log", "pg_log", "sys_log", "logs"} {
		dir := filepath.Join(i.Data(), name)
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			continue
		}
		paths, _ := filepath.Glob(filepath.Join(dir, "*.log"))
		result = append(result, paths...)
	}
	return result
}
func (i *Instance) startupOffsets() map[string]logOffset {
	out := map[string]logOffset{}
	for _, path := range i.startupLogPaths() {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			out[path] = logOffset{info, info.Size()}
		}
	}
	return out
}
func logDelta(path string, offsets map[string]logOffset) string {
	f, err := openRegular(path, unix.O_RDONLY, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := max(int64(0), info.Size()-64*1024)
	for _, old := range offsets {
		if os.SameFile(old.file, info) && old.size <= info.Size() {
			start = max(start, old.size)
			break
		}
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	data, _ := io.ReadAll(io.LimitReader(f, 64*1024))
	return DecodeDMOutput(data)
}
