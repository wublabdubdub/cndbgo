package tuner

import (
	"fmt"
	"math/big"
	"slices"
	"strings"
)

func Render(settings Settings) string {
	keys := make([]string, 0, len(settings))
	for name := range settings {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	var out strings.Builder
	for _, name := range keys {
		fmt.Fprintf(&out, "%s = %v\n", name, settings[name])
	}
	return out.String()
}

func Sysctl(memory, pageSize int) string {
	if pageSize == 0 {
		pageSize = 4096
	}
	shmmax := new(big.Int).Mul(big.NewInt(int64(memory)), big.NewInt(3*1024*1024/4))
	shmall := new(big.Int).Quo(shmmax, big.NewInt(int64(pageSize)))
	return fmt.Sprintf("vm.swappiness = 10\nvm.dirty_background_ratio = 5\nvm.dirty_ratio = 15\n"+
		"vm.overcommit_memory = 0\nkernel.shmmax = %s\nkernel.shmall = %s\n"+
		"kernel.shmmni = 4096\nkernel.sem = 250 32000 100 128\nfs.file-max = 6815744\n"+
		"fs.aio-max-nr = 1048576\nnet.core.somaxconn = 4096\n", shmmax, shmall)
}

// Limits uses engine order for the default users. Custom users are emitted in key order.
func Limits(users map[string]string) string {
	keys := Engines[:]
	if users == nil {
		users = Users
	} else {
		keys = make([]string, 0, len(users))
		for key := range users {
			keys = append(keys, key)
		}
		slices.Sort(keys)
	}
	var out strings.Builder
	for _, key := range keys {
		for _, kind := range []string{"soft", "hard"} {
			for _, limit := range []string{"nofile 1048576", "nproc 65536", "stack 32768", "memlock unlimited"} {
				fmt.Fprintf(&out, "%s %s %s\n", users[key], kind, limit)
			}
		}
	}
	return out.String()
}

func LinuxBaseline(memory, pageSize int, users map[string]string) map[string]string {
	return map[string]string{
		"sysctl.d/99-cndbgo.conf":              Sysctl(memory, pageSize),
		"security/limits.d/99-cndbgo.conf":     Limits(users),
		"systemd/logind.conf.d/99-cndbgo.conf": "[Login]\nRemoveIPC=no\n",
	}
}
