package core

import "golang.org/x/sys/unix"

func probePlatform(h *Host, diskPath string, _ []string) {
	h.Version, _ = unix.Sysctl("kern.osproductversion")
	if size, err := unix.SysctlUint64("hw.memsize"); err == nil {
		h.MemoryMiB = int(size / MiB)
	} else {
		h.MemoryMiB = memoryMiB(commandOutput("/usr/sbin/sysctl", "-n", "hw.memsize"), MiB)
	}
	if diskPath != "" {
		h.Disk = "ssd"
	}
}
