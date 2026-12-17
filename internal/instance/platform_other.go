//go:build !linux && !darwin

package instance

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/wublabdubdub/cndbgo/internal/engine"
)

func credential(_ *exec.Cmd, _ *engine.Owner, _ []uint32) {}
func processToken(_ int) string                           { return "" }
func availableBytes(path string) (int64, error) {
	return 0, fmt.Errorf("无法读取分区剩余空间 %s", path)
}

func diskIdentity(os.FileInfo) (uint64, uint64, bool) { return 0, 0, false }
