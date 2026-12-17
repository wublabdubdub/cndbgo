package core

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	memTotal   = regexp.MustCompile(`(?m)^MemTotal:\s+([0-9]+)\s+kB`)
	sslLibrary = regexp.MustCompile(`libssl\.so\.(1\.0\.0|1\.0\.2|1\.1|10|3)(?:\s|$)`)
)

func probePlatform(h *Host, diskPath string, ssl []string) {
	for size := 1024; size <= 65536; size *= 2 {
		cpus := unix.NewCPUSet(size)
		err := unix.SchedGetaffinityDynamic(0, cpus)
		if err == nil && cpus.Count() > 0 {
			h.CPU = cpus.Count()
		}
		if err != unix.EINVAL {
			break
		}
	}
	if release, err := OSRelease("/etc/os-release"); err == nil {
		if id, ok := release["ID"]; ok {
			h.OS = strings.ToLower(id)
		}
		h.Version = release["VERSION_ID"]
		h.Family = FamilyFor(h.OS, h.Version, release["ID_LIKE"])
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		if fields := memTotal.FindSubmatch(data); len(fields) > 1 {
			h.MemoryMiB = memoryMiB(string(fields[1]), 1024)
		}
	}
	if fields := strings.Fields(commandOutput("getconf", "GNU_LIBC_VERSION")); len(fields) >= 2 && fields[0] == "glibc" {
		h.Glibc = fields[len(fields)-1]
	}
	libraries := commandOutput("ldconfig", "-p")
	if libraries == "" {
		libraries = commandOutput("/sbin/ldconfig", "-p")
	}
	for _, match := range sslLibrary.FindAllStringSubmatch(libraries, -1) {
		h.SSLAbis = append(h.SSLAbis, match[1])
	}
	if len(ssl) >= 2 && ssl[0] == "OpenSSL" {
		if strings.HasPrefix(ssl[1], "3.") {
			h.SSLAbis = append(h.SSLAbis, "3")
		} else if strings.HasPrefix(ssl[1], "1.1.") {
			h.SSLAbis = append(h.SSLAbis, "1.1")
		}
	}
	slices.Sort(h.SSLAbis)
	h.SSLAbis = slices.Compact(h.SSLAbis)
	if diskPath != "" {
		h.Disk = linuxDiskType(diskPath, "/sys/dev/block")
	}
}

func linuxDiskType(filename, sysBlock string) string {
	filename, err := filepath.Abs(filename)
	if err != nil {
		return "hdd"
	}
	var stat *syscall.Stat_t
	for {
		if info, err := os.Stat(filename); err == nil {
			stat, _ = info.Sys().(*syscall.Stat_t)
			break
		}
		parent := filepath.Dir(filename)
		if parent == filename {
			break
		}
		filename = parent
	}
	if stat == nil {
		return "hdd"
	}
	device := uint64(stat.Dev)
	block := filepath.Join(sysBlock, fmt.Sprintf("%d:%d", unix.Major(device), unix.Minor(device)))
	if allSolidState(block) {
		return "ssd"
	}
	return "hdd"
}

func allSolidState(block string) bool {
	stack := []string{block}
	seen := make(map[string]bool)
	found := false
	for len(stack) > 0 {
		device, err := filepath.EvalSymlinks(stack[len(stack)-1])
		stack = stack[:len(stack)-1]
		if err != nil || seen[device] {
			continue
		}
		seen[device] = true
		slaves := filepath.Join(device, "slaves")
		children, _ := os.ReadDir(slaves)
		if len(children) > 0 {
			for _, child := range children {
				stack = append(stack, filepath.Join(slaves, child.Name()))
			}
		} else if _, err := os.Stat(filepath.Join(device, "partition")); err == nil {
			stack = append(stack, filepath.Dir(device))
		} else if setting, err := os.ReadFile(filepath.Join(device, "queue/rotational")); err == nil {
			if strings.TrimSpace(string(setting)) != "0" {
				return false
			}
			found = true
		}
	}
	return found
}
