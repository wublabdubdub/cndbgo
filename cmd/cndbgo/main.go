package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/wublabdubdub/cndbgo/internal/cli"
	"github.com/wublabdubdub/cndbgo/internal/instance"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, stop)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, stop context.CancelFunc) int {
	if layout, target, ok := instance.Launcher(os.Args[0]); ok {
		if target != "dm_service" {
			stop()
			r, err := layout.Read(target)
			if err == nil && r == nil {
				err = fmt.Errorf("未安装%s客户端", tuner.Names[target])
			}
			if err == nil {
				err = instance.New(layout, target, r).ExecClient(context.WithoutCancel(ctx), os.Args[1:])
			}
			if err == nil {
				return 0
			}
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "  ✕ 参数错误\n  ╵  用法   $ dm_service {start|stop|restart|status}")
			return 2
		}
		var args []string
		if !layout.Production() {
			args = append(args, "--root", layout.Root)
		}
		switch os.Args[1] {
		case "status":
			args = append(args, "status")
		case "start", "stop", "restart":
			args = append(args, os.Args[1], "dm8")
		default:
			fmt.Fprintln(os.Stderr, "  ✕ 参数错误\n  ╵  用法   $ dm_service {start|stop|restart|status}")
			return 2
		}
		return cli.Run(ctx, args, os.Stdout, os.Stderr)
	}
	return cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
}
