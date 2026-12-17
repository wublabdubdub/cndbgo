package instance

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/ui"
	"golang.org/x/term"
)

const ElevationEnv = "CNDBGO_ELEVATED"

const productionPrivilegeError = core.Error("裸机安装需在 Linux 上以 root 运行，隔离测试请使用 --root")

var elevationEnvironment = []string{
	"CNDBGO_MIRROR", "CNDBGO_DOWNLOAD_THREADS", "NO_COLOR", "TERM", "LANG", "LC_ALL", "LC_CTYPE",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
}

type elevation struct {
	goos       string
	euid       func() int
	lookupEnv  func(string) (string, bool)
	lookPath   func(string) string
	executable func() (string, error)
	canNoPass  func(string, []string) bool
	isTTY      func() bool
	exec       func(string, []string, []string) error
}

// Elevate runs a production write command through sudo when needed.
func Elevate(l Layout, argv []string, stderr io.Writer) error {
	return (elevation{
		goos: runtime.GOOS, euid: os.Geteuid, lookupEnv: os.LookupEnv, lookPath: bootstrap.SystemTool,
		executable: os.Executable,
		canNoPass: func(sudo string, env []string) bool {
			cmd := exec.Command(sudo, "-n", "true")
			cmd.Env = env
			return cmd.Run() == nil
		},
		isTTY: func() bool { return term.IsTerminal(int(os.Stdin.Fd())) },
		exec:  syscall.Exec,
	}).run(l, argv, stderr)
}

func (e elevation) run(l Layout, argv []string, stderr io.Writer) error {
	if !l.Production() {
		return nil
	}
	if e.goos != "linux" {
		return productionPrivilegeError
	}
	if e.euid() == 0 {
		return nil
	}
	if value, _ := e.lookupEnv(ElevationEnv); value == "1" {
		return fmt.Errorf("sudo 提权后进程仍未以 root 运行，请检查 sudo 配置")
	}
	sudo := e.lookPath("sudo")
	if sudo == "" {
		return elevationNotice("未找到 sudo，当前命令需要管理员权限", "安装 sudo 并配置当前用户的权限")
	}
	executable, err := e.executable()
	if err == nil {
		executable, err = filepath.Abs(executable)
	}
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		return fmt.Errorf("无法解析 cndbgo 可执行文件路径：%w", err)
	}
	env := make([]string, 0, len(elevationEnvironment))
	for _, key := range elevationEnvironment {
		if value, ok := e.lookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	noPass := e.canNoPass(sudo, env)
	tty := e.isTTY()
	if !noPass {
		if !tty {
			return elevationNotice("当前普通用户缺少免密 sudo 权限，且标准输入不是交互终端", "配置当前用户的免密 sudo 权限")
		}
		fmt.Fprintln(stderr, "  → 需要管理员权限，正在通过 sudo 提权执行")
	}
	args := []string{sudo}
	if !tty {
		// A sudo policy may allow the probe but still require a password for this command.
		args = append(args, "-n")
	}
	args = append(args, "--", "/usr/bin/env", "--", ElevationEnv+"=1")
	args = append(args, env...)
	args = append(args, executable)
	args = append(args, argv...)
	if err := e.exec(sudo, args, env); err != nil {
		return fmt.Errorf("无法执行 sudo：%w", err)
	}
	return nil
}

func elevationNotice(title, sudoAdvice string) error {
	return &core.Notice{Kind: "error", Title: title, Fields: []ui.Field{
		{Label: "管理员", Value: "切换到 root 后重新执行"},
		{Label: "sudo", Value: sudoAdvice},
		{Label: "隔离模式", Value: "cndbgo --root ~/cndbgo <子命令>", Command: true},
	}}
}
