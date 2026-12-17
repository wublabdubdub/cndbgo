package instance

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

type account struct {
	name, home, shell string
	uid, gid          int
}

func lookupAccount(ctx context.Context, name string) (*account, error) {
	found, err := user.Lookup(name)
	if _, ok := err.(user.UnknownUserError); ok {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	uid, err := strconv.Atoi(found.Uid)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.Atoi(found.Gid)
	if err != nil {
		return nil, err
	}
	result := &account{name: name, home: found.HomeDir, uid: uid, gid: gid}
	data, _ := os.ReadFile("/etc/passwd")
	if lookup := bootstrap.SystemTool("getent"); lookup != "" {
		if out, err := bootstrap.Run(ctx, lookup, []string{"passwd", name}, bootstrap.CommandOptions{}); err == nil {
			data = out
		}
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) >= 7 && fields[0] == name {
			result.shell = fields[6]
			break
		}
	}
	return result, nil
}
func (i *Instance) checkAccount(a *account) error {
	if a.uid == 0 || a.home != i.App() || !(strings.HasSuffix(a.shell, "/nologin") || i.DB == tuner.Vastbase && a.shell == "/bin/bash") {
		return fmt.Errorf("已有同名系统用户 %s，请先确认其用途", a.name)
	}
	return nil
}
func hostCommand(ctx context.Context, name string, args ...string) error {
	binary := bootstrap.SystemTool(name)
	if binary == "" {
		return fmt.Errorf("缺少宿主命令 %s", name)
	}
	out, err := bootstrap.Run(ctx, binary, args, bootstrap.CommandOptions{Env: []string{"PATH=" + bootstrap.SystemPath, "LC_ALL=C"}})
	if err != nil {
		return fmt.Errorf("%s 执行失败：%w %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
func (i *Instance) ManagedAccount(ctx context.Context) error {
	if !i.Layout.Production() {
		return nil
	}
	shell := "/sbin/nologin"
	if i.DB == tuner.Vastbase && i.User() == i.DatabaseUser() {
		shell = "/bin/bash"
	}
	a, err := lookupAccount(ctx, i.User())
	if err != nil {
		return err
	}
	if a == nil {
		return hostCommand(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", i.App(), "--shell", shell, i.User())
	}
	if err := i.checkAccount(a); err != nil {
		return err
	}
	if shell == "/bin/bash" && a.shell != shell {
		return hostCommand(ctx, "usermod", "--shell", shell, i.User())
	}
	return nil
}
func (i *Instance) Owner() (*engine.Owner, error) {
	if !i.Layout.Production() {
		return nil, nil
	}
	u, err := user.Lookup(i.User())
	if err != nil {
		return nil, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return nil, err
	}
	if uid == 0 {
		return nil, fmt.Errorf("数据库专用账号不能使用 root")
	}
	return &engine.Owner{UID: uid, GID: gid}, nil
}
func (i *Instance) asUser(groups ...uint32) (func(*exec.Cmd), error) {
	owner, err := i.Owner()
	if err != nil {
		return nil, err
	}
	return func(cmd *exec.Cmd) { credential(cmd, owner, groups) }, nil
}
func (i *Instance) write(path string, data []byte, mode os.FileMode) error {
	owner, err := i.Owner()
	if err != nil {
		return err
	}
	return engine.WriteOwned(path, data, mode, owner)
}
func dirOwned(path string, mode os.FileMode, owner *engine.Owner) error {
	if err := engine.RejectSymlinkDirs(path); err != nil {
		return err
	}
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	if err := os.Chmod(path, mode); err != nil {
		return err
	}
	if owner != nil {
		return os.Chown(path, owner.UID, owner.GID)
	}
	return nil
}
func (i *Instance) prepareData() error {
	if err := traversable(filepath.Dir(i.Base())); err != nil {
		return err
	}
	owner, err := i.Owner()
	if err != nil {
		return err
	}
	return dirOwned(i.Base(), 0o700, owner)
}

func groupInfo(ctx context.Context, name string) (int, []string, error) {
	data, _ := os.ReadFile("/etc/group")
	if tool := bootstrap.SystemTool("getent"); tool != "" {
		if out, err := bootstrap.Run(ctx, tool, []string{"group", name}, bootstrap.CommandOptions{}); err == nil {
			data = out
		}
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 4 || fields[0] != name {
			continue
		}
		id, err := strconv.Atoi(fields[2])
		var members []string
		if fields[3] != "" {
			members = strings.Split(fields[3], ",")
		}
		return id, members, err
	}
	return -1, nil, nil
}

func (i *Instance) PrepareDM8Group(ctx context.Context) error {
	if !i.Layout.Production() || i.DB != tuner.DM8 {
		return nil
	}
	gid, members, err := groupInfo(ctx, "dmdba")
	if err != nil {
		return err
	}
	if gid < 0 {
		if err := hostCommand(ctx, "groupadd", "dmdba"); err != nil {
			return err
		}
		i.Record.DM8CreatedGroup = true
		if err := i.Save(); err != nil {
			return err
		}
		gid, members, err = groupInfo(ctx, "dmdba")
		if err != nil {
			return err
		}
	}
	if i.Record.DM8OriginalMembers == nil {
		i.Record.DM8OriginalMembers = map[string]bool{}
		for _, name := range []string{"root", i.User()} {
			a, err := lookupAccount(ctx, name)
			if err != nil {
				return err
			}
			i.Record.DM8OriginalMembers[name] = contains(members, name) || a != nil && a.gid == gid
		}
		if err := i.Save(); err != nil {
			return err
		}
	}
	for name, original := range i.Record.DM8OriginalMembers {
		if !original && !contains(members, name) {
			if err := hostCommand(ctx, "gpasswd", "-a", name, "dmdba"); err != nil {
				return err
			}
		}
	}
	return nil
}
func contains(list []string, value string) bool {
	for _, s := range list {
		if s == value {
			return true
		}
	}
	return false
}
