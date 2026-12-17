package instance

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/wublabdubdub/cndbgo/internal/engine"
	"golang.org/x/sys/unix"
)

func credential(_ *exec.Cmd, _ *engine.Owner, _ []uint32) {}

func processToken(pid int) string {
	if pid < 2 {
		return ""
	}
	proc, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || proc.Proc.P_pid != int32(pid) || proc.Proc.P_stat == 5 {
		return ""
	}
	start := proc.Proc.P_starttime
	return fmt.Sprintf("%d.%d", start.Sec, start.Usec)
}

func availableBytes(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}

func diskIdentity(info os.FileInfo) (device, inode uint64, ok bool) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Dev), stat.Ino, true
	}
	return 0, 0, false
}
