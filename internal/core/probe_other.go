//go:build !linux && !darwin

package core

func probePlatform(h *Host, diskPath string, _ []string) {
	if diskPath != "" {
		h.Disk = "ssd"
	}
}
