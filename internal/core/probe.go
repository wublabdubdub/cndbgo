package core

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var architectures = map[string]string{
	"amd64": "amd64", "x86_64": "amd64", "arm64": "arm64", "aarch64": "arm64",
	"loongarch64": "loongarch64", "loong64": "loongarch64", "sw64": "sw64", "sw_64": "sw64",
}

var families = map[string]string{
	"kylin": "kylin", "openeuler": "euler", "rocky": "rhel", "centos": "rhel",
	"rhel": "rhel", "almalinux": "rhel", "ol": "rhel", "ubuntu": "debian",
	"debian": "debian", "uos": "debian", "anolis": "rhel", "suse": "suse", "sles": "suse",
	"sle_hpc": "suse", "opensuse": "suse", "opensuse-leap": "suse", "opensuse-tumbleweed": "suse",
}

var (
	versionNumbers = regexp.MustCompile(`[0-9]+`)
	releaseKey     = regexp.MustCompile(`^[A-Z_]+$`)
)

type Host struct {
	System     string   `json:"system"`
	OS         string   `json:"os"`
	Version    string   `json:"version"`
	Family     string   `json:"family"`
	Arch       string   `json:"arch"`
	Glibc      string   `json:"glibc"`
	OpenSSL    string   `json:"openssl"`
	SSLAbis    []string `json:"ssl_abis"`
	CPU        int      `json:"cpu"`
	MemoryMiB  int      `json:"memory_mb"`
	Disk       string   `json:"disk,omitempty"`
	PageSize   int      `json:"page_size"`
	ABIUnknown bool     `json:"abi_unknown,omitempty"`
	Fixture    bool     `json:"fixture,omitempty"`
}

func NormalizeArch(arch string) string {
	if normalized, ok := architectures[arch]; ok {
		return normalized
	}
	return arch
}

func FamilyFor(id, release, like string) string {
	family := families[id]
	if family == "" {
		for _, related := range strings.Fields(like) {
			if family = families[related]; family != "" {
				break
			}
		}
	}
	if family == "rhel" {
		major := versionNumbers.FindString(release)
		if major == "" {
			return ""
		}
		major = strings.TrimLeft(major, "0")
		if major == "" {
			major = "0"
		}
		return "rhel" + major
	}
	return family
}

func AtLeast(have, required string) bool {
	current, minimum := versionNumbers.FindAllString(have, -1), versionNumbers.FindAllString(required, -1)
	if len(current) == 0 {
		return false
	}
	for i := 0; i < max(len(current), len(minimum)); i++ {
		var a, b string
		if i < len(current) {
			a = strings.TrimLeft(current[i], "0")
		}
		if i < len(minimum) {
			b = strings.TrimLeft(minimum[i], "0")
		}
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		if a != b {
			return a > b
		}
	}
	return true
}

// OSRelease reads assignment values as data, including shell-style quoting.
func OSRelease(filename string) (map[string]string, error) {
	fields := make(map[string]string)
	f, err := os.Open(filename)
	if os.IsNotExist(err) {
		return fields, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok || !releaseKey.MatchString(key) {
			continue
		}
		parsed, err := releaseValue(strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		fields[key] = parsed
	}
	return fields, scanner.Err()
}

func releaseValue(value string) (string, error) {
	var parsed strings.Builder
	var quote byte
	for i := 0; i < len(value); i++ {
		ch := value[i]
		switch {
		case ch == '\\' && quote != '\'':
			if i+1 == len(value) {
				return "", Error("os-release 转义字符不完整")
			}
			next := value[i+1]
			if quote == 0 || next == '\\' || next == '"' {
				i++
				ch = next
			}
		case quote != 0 && ch == quote:
			quote = 0
			continue
		case quote == 0 && (ch == '\'' || ch == '"'):
			quote = ch
			continue
		case quote == 0 && (ch == ' ' || ch == '\t' || ch == '\r'):
			return parsed.String(), nil
		}
		parsed.WriteByte(ch)
	}
	if quote != 0 {
		return "", Error("os-release 引号不完整")
	}
	return parsed.String(), nil
}

func commandOutput(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func Probe(diskPath string) Host {
	host := Host{System: runtime.GOOS, OS: runtime.GOOS, Arch: NormalizeArch(runtime.GOARCH),
		CPU: max(1, runtime.NumCPU()), PageSize: os.Getpagesize(), SSLAbis: []string{}}
	ssl := strings.Fields(commandOutput("openssl", "version"))
	if len(ssl) >= 2 {
		host.OpenSSL = ssl[1]
	}
	probePlatform(&host, diskPath, ssl)
	return host
}

func memoryMiB(value string, divisor int) int {
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0
	}
	return int(n / uint64(divisor))
}
