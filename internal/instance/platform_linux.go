package instance

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/wublabdubdub/cndbgo/internal/engine"
	"golang.org/x/sys/unix"
)

func credential(cmd *exec.Cmd, owner *engine.Owner, groups []uint32) {
	if owner != nil {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(owner.UID), Gid: uint32(owner.GID), Groups: groups}
	}
}

func processToken(pid int) string {
	if pid < 2 {
		return ""
	}
	data, err := os.ReadFile(filepath.Join("/proc", fmt.Sprint(pid), "stat"))
	if err != nil {
		return ""
	}
	return linuxToken(string(data))
}

func linuxToken(data string) string {
	end := strings.LastIndexByte(data, ')')
	if end < 0 {
		return ""
	}
	fields := strings.Fields(data[end+1:])
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return ""
	}
	return fields[19]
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
