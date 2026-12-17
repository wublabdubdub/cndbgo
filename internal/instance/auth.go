package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"golang.org/x/text/encoding/simplifiedchinese"
)

func DecodeDMOutput(data []byte) string {
	if !utf8.Valid(data) {
		decoded, err := simplifiedchinese.GB18030.NewDecoder().Bytes(data)
		if err == nil {
			data = decoded
		}
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}
func DMConnectString(user, password string, port int) string {
	return fmt.Sprintf("%s/\"%s\"@127.0.0.1:%d", user, strings.ReplaceAll(password, "\"", "\"\""), port)
}

var (
	dmNoise    = regexp.MustCompile(`(?i)^\s*(?:SQL>\s*)*(?:CONNECT\s+|登录失败次数|(?:number of )?failed log(?:in|on) (?:attempts|times))`)
	dmError    = regexp.MustCompile(`(?i)\[-\d+\]|\bDISQL-\d+\b|\b(?:ERROR|failed)\b|失败`)
	dmSuccess  = regexp.MustCompile(`(?im)^[ \t]*(?:SQL>[ \t]*)*(?:(?:DM)?SQL[ \t]+)?(?:executed[ \t]+successfully\b|过程已成功完成)`)
	dmStarting = regexp.MustCompile(`(?i)\[-(?:6001|70019|70028)\]|connection (?:refused|reset)|socket connection fail(?:ed|ure)|(?:server|database) (?:is )?(?:starting|not ready)|网络通信异常|创建\s*SOCKET\s*连接失败|(?:数据库|服务器)(?:正在启动|尚未就绪)`)
)

func dmMessages(data []byte) string {
	var lines []string
	for _, line := range strings.Split(DecodeDMOutput(data), "\n") {
		if !dmNoise.MatchString(line) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
func (i *Instance) runSQL(ctx context.Context, client string, args []string, sql string, extra map[string]string) ([]byte, error) {
	setup, err := i.asUser()
	if err != nil {
		return nil, err
	}
	env := i.Environment()
	for key, value := range extra {
		env[key] = value
	}
	return bootstrap.Run(ctx, client, args, bootstrap.CommandOptions{Dir: i.Data(), Env: envList(env), Configure: setup, Stdin: strings.NewReader(sql)})
}
func (i *Instance) dmSQL(ctx context.Context, statement string) ([]byte, error) {
	roles, err := i.RoleCredentials()
	if err != nil {
		return nil, err
	}
	password := roles["SYSDBA"]
	if password == "" {
		return nil, fmt.Errorf("缺少 SYSDBA 凭据")
	}
	return i.runSQL(ctx, i.ClientBinary(), []string{"/nolog"}, "CONNECT "+DMConnectString("SYSDBA", password, i.Port())+"\n"+statement+"\nEXIT;\n", nil)
}
func retryDMAuth(ctx context.Context, interval time.Duration, run func(context.Context) ([]byte, error)) error {
	for attempt := 0; attempt < 30; attempt++ {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := run(probe)
		timedOut := errors.Is(probe.Err(), context.DeadlineExceeded)
		cancel()
		message := dmMessages(out)
		if err == nil && !dmError.MatchString(message) && dmSuccess.MatchString(message) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt == 29 || !timedOut && (!dmStarting.MatchString(message) || strings.Contains(message, "[-2501]")) {
			break
		}
		if err := sleep(ctx, interval); err != nil {
			return err
		}
	}
	return fmt.Errorf("达梦启用 ENABLE_LOCAL_OSAUTH 失败，请检查 SYSDBA 凭据及服务状态")
}
func (i *Instance) EnableDM8OSAuth(ctx context.Context) error {
	if !i.Layout.Production() || i.DB != tuner.DM8 {
		return nil
	}
	if err := retryDMAuth(ctx, i.RetryInterval, func(ctx context.Context) ([]byte, error) {
		return i.dmSQL(ctx, "CALL SP_SET_PARA_VALUE(2, 'ENABLE_LOCAL_OSAUTH', 1);")
	}); err != nil {
		return err
	}
	if Systemd(i.Layout) {
		if err := systemctl(ctx, "restart", i.Unit()); err != nil {
			return err
		}
	} else if err := i.Stop(ctx); err != nil {
		return err
	}
	if err := i.Start(ctx); err != nil {
		return err
	}
	i.Record.LocalAuth = "os"
	return i.Save()
}

func (i *Instance) vastbaseSocketClient() string {
	if i.DB == tuner.Vastbase && i.Layout.Production() && i.Record.Bin != "" {
		return i.executableClient()
	}
	return ""
}
func (i *Instance) executableClient() string {
	binary := i.ClientBinary()
	if info, err := os.Stat(binary); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
		return binary
	}
	return ""
}
func (i *Instance) pgClientArgs(host string, noPrompt bool) []string {
	args := []string{"-X"}
	if noPrompt {
		args = append(args, "-w")
	}
	return append(args, "-v", "ON_ERROR_STOP=1", "-At", "-h", host, "-p", strconv.Itoa(i.Port()),
		"-U", i.DatabaseUser(), "-d", i.DatabaseName())
}
func (i *Instance) pgSQL(ctx context.Context, client string, args []string, sql string, withPassword bool) ([]byte, error) {
	env := i.Environment()
	if withPassword {
		if roles, err := i.RoleCredentials(); err == nil && roles[i.DatabaseUser()] != "" {
			env["PGPASSWORD"] = roles[i.DatabaseUser()]
		}
	}
	setup, err := i.asUser()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, client, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = i.Data(), envList(env), strings.NewReader(sql)
	setup(cmd)
	return cmd.Output()
}
func (i *Instance) socketSQL(ctx context.Context, client, sql string) ([]byte, error) {
	return i.pgSQL(ctx, client, i.pgClientArgs(i.SocketDir(), false), sql, i.Record.LocalAuth != "socket")
}
func (i *Instance) socketReady(ctx context.Context, client string) bool {
	socket := filepath.Join(i.SocketDir(), fmt.Sprintf(".s.PGSQL.%d", i.Port()))
	if info, err := os.Lstat(socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	return probeSQL(ctx, func(ctx context.Context, sql string) ([]byte, error) {
		return i.socketSQL(ctx, client, sql)
	})
}

func (i *Instance) tcpSQLReady(ctx context.Context, client string) bool {
	highgo := i.DB == tuner.HighGo
	args := i.pgClientArgs("127.0.0.1", highgo)
	return probeSQL(ctx, func(ctx context.Context, sql string) ([]byte, error) {
		return i.pgSQL(ctx, client, args, sql, highgo)
	})
}

func probeSQL(ctx context.Context, run func(context.Context, string) ([]byte, error)) bool {
	if ctx.Err() != nil {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := run(probe, "SELECT 1;\n")
	return err == nil && probe.Err() == nil && strings.TrimSpace(string(out)) == "1"
}
func syncVBRole(run func(string) ([]byte, error), password string) error {
	out, err := run("SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'vbadmin';\n")
	found := strings.TrimSpace(string(out))
	if err != nil || found != "" && found != "1" {
		return fmt.Errorf("无法检查 vbadmin 远端账号")
	}
	command := "CREATE USER vbadmin SYSADMIN"
	if found == "1" {
		command = "ALTER USER vbadmin"
	}
	if _, err := run("SET standard_conforming_strings = on;\n" + command + " IDENTIFIED BY " + PGQuote(password) + ";\n"); err != nil {
		return fmt.Errorf("无法同步 vbadmin 远端账号")
	}
	return nil
}
func (i *Instance) SyncVastbaseRemoteLogin(ctx context.Context) error {
	client := i.vastbaseSocketClient()
	if client == "" || i.User() != i.DatabaseUser() {
		return nil
	}
	roles, err := i.RoleCredentials()
	if err != nil {
		return err
	}
	password := roles[i.DatabaseUser()]
	if password == "" {
		return fmt.Errorf("缺少 Vastbase 实例凭据")
	}
	run := func(sql string) ([]byte, error) {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return i.socketSQL(probe, client, sql)
	}
	if err := syncVBRole(run, password); err != nil {
		return fmt.Errorf("Vastbase 同步 vbadmin 远端账号失败，请检查服务状态与日志 %s", i.Log())
	}
	roles["vbadmin"] = password
	if err := writeJSON(i.Credentials(), roles, 0o600); err != nil {
		return err
	}
	i.Record.VastbaseRemoteUser = "vbadmin"
	return i.Save()
}
