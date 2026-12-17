package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"golang.org/x/sys/unix"
)

type cleanupGroup struct {
	title     string
	paths     []string
	recursive bool
}

func (i *Instance) cleanupPaths(preserveLog bool) ([]cleanupGroup, error) {
	l := i.Layout
	unit := filepath.Join(l.Etc, "systemd/system", i.Unit())
	enabled := filepath.Join(filepath.Dir(unit), "multi-user.target.wants", i.Unit())
	for _, prerequisite := range []string{filepath.Dir(enabled), l.Links, l.Tools, l.Work, l.State} {
		if err := engine.RejectSymlinkDirs(prerequisite); err != nil {
			return nil, err
		}
	}
	clients := []string{core.Clients[i.DB], core.LegacyClients[i.DB]}
	if i.DB == tuner.DM8 {
		clients = append(clients, "dm_service")
	}
	paths := []string{}
	for _, name := range clients {
		paths = append(paths, filepath.Join(l.Tools, name))
		link := filepath.Join(l.Links, name)
		if i.ownedLink(link) {
			paths = append(paths, link)
		}
	}
	var backup []string
	if i.Base() == filepath.Join(l.Data, i.DB) || i.Record.ResetBackup {
		backup = []string{i.ResetBackup()}
	}
	work, _ := filepath.Glob(filepath.Join(l.Work, i.DB+"-*"))
	status, _ := filepath.Glob(filepath.Join(l.State, i.DB+".*"))
	if preserveLog {
		status = slices.DeleteFunc(status, func(value string) bool { return value == i.Log() })
	}
	return []cleanupGroup{
		{"已停止并移除服务", []string{enabled, unit}, false}, {"已移除客户端命令", paths, false},
		{"已删除程序目录", []string{i.App()}, true}, {"已删除重建备份目录", backup, true},
		{"已清理工作目录", work, true}, {"已清理实例状态目录中的文件", status, false},
	}, nil
}
func usersFor(db string) []string {
	if db == tuner.Vastbase {
		return []string{tuner.Users[db], "cndbgo-vb"}
	}
	return []string{tuner.Users[db]}
}
func (i *Instance) leftovers(ctx context.Context) (bool, error) {
	groups, err := i.cleanupPaths(false)
	if err != nil {
		return false, err
	}
	for _, group := range groups {
		for _, path := range group.paths {
			if present(path) {
				return true, nil
			}
		}
	}
	if present(i.Base()) {
		if !mounted(i.Base()) || engine.Empty(i.Base()) != nil {
			return true, nil
		}
	}
	if i.Layout.Production() {
		for _, name := range usersFor(i.DB) {
			a, err := lookupAccount(ctx, name)
			if err != nil {
				return false, err
			}
			gid, _, err := groupInfo(ctx, name)
			if err != nil {
				return false, err
			}
			if a != nil || gid >= 0 {
				return true, nil
			}
		}
		if i.DB == tuner.HighGo {
			if content, err := readRegular(i.Layout.PGPass); err == nil && pgpassBlock.Match(content) {
				return true, nil
			}
		}
		return len(i.ownedTemp(nil)) > 0, nil
	}
	return false, nil
}

func Uninstall(ctx context.Context, l Layout, db string, report func(string)) (bool, error) {
	r, err := l.Read(db)
	if err != nil {
		state := filepath.Join(l.State, db+".json")
		if info, statErr := os.Lstat(state); statErr != nil || info.Mode().IsRegular() {
			// An invalid record cannot reliably identify a custom data directory.
			return false, err
		}
		r = nil
	}
	i := New(l, db, r)
	found, err := i.leftovers(ctx)
	if err != nil || !found {
		return false, err
	}
	return true, i.remove(ctx, false, report)
}

func (i *Instance) remove(ctx context.Context, preserveLog bool, report func(string)) error {
	l := i.Layout
	if err := i.checkManagedData(); err != nil {
		return err
	}
	groups, err := i.cleanupPaths(preserveLog)
	if err != nil {
		return err
	}
	emit := func(title string, paths ...string) {
		if report != nil && len(paths) > 0 {
			report(title + " " + strings.Join(paths, "、"))
		}
	}
	accounts := map[string]*account{}
	uids := map[int]bool{}
	if l.Production() {
		for _, name := range usersFor(i.DB) {
			a, err := lookupAccount(ctx, name)
			if err != nil {
				return err
			}
			if a != nil {
				if err := i.checkAccount(a); err != nil {
					return err
				}
				accounts[name], uids[a.uid] = a, true
			}
		}
	}
	if err := i.Stop(ctx); err != nil {
		var timeout *StopTimeout
		if len(accounts) == 0 || !errors.As(err, &timeout) {
			return err
		}
	}
	if !l.Production() && i.DB == tuner.Vastbase && (i.Record.Phase == "" || i.Record.Phase == "installing") {
		if payload, err := readRegular(filepath.Join(i.Data(), "postmaster.pid")); err == nil {
			head, _, _ := strings.Cut(string(payload), "\n")
			pid, _ := strconv.Atoi(strings.TrimSpace(head))
			if processToken(pid) != "" {
				return fmt.Errorf("Vastbase 安装器启动的进程 %d 仍在运行，已保留实例目录，详见 %s", pid, i.Log())
			}
		}
	}
	if Systemd(l) {
		_ = systemctl(ctx, "disable", i.Unit())
	}
	deleteGroup := func(group cleanupGroup) error {
		var deleted []string
		for _, path := range group.paths {
			if !present(path) {
				continue
			}
			remove := removeFile
			if group.recursive {
				if mounted(path) {
					return fmt.Errorf("拒绝删除挂载点 %s", path)
				}
				remove = os.RemoveAll
			}
			if err := remove(path); err != nil {
				return err
			}
			if present(path) {
				return fmt.Errorf("卸载后仍有残留 %s", path)
			}
			deleted = append(deleted, path)
		}
		emit(group.title, deleted...)
		return nil
	}
	if err := deleteGroup(groups[0]); err != nil {
		return err
	}
	if Systemd(l) {
		if err := systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
		_ = systemctl(ctx, "reset-failed", i.Unit())
	}
	if killed, err := terminateUIDs(ctx, uids); err != nil {
		return err
	} else if killed {
		names := usersFor(i.DB)
		emit("已清理系统账号进程", names...)
	}
	if i.CurrentPID() != 0 {
		return fmt.Errorf("%s 仍有进程运行，无法卸载", i.DB)
	}
	for _, group := range groups[1 : len(groups)-1] {
		if err := deleteGroup(group); err != nil {
			return err
		}
	}
	if present(i.Base()) {
		if err := i.checkManagedData(); err != nil {
			return err
		}
		if mounted(i.Base()) {
			if err := engine.ClearData(i.Base()); err != nil {
				return err
			}
			if err := engine.Empty(i.Base()); err != nil {
				return err
			}
			emit("已清空数据挂载点", i.Base())
		} else {
			if err := os.RemoveAll(i.Base()); err != nil {
				return err
			}
			emit("已删除数据目录", i.Base())
		}
	}
	if l.Production() {
		if i.DB == tuner.DM8 {
			if err := i.cleanupDM8Group(ctx, emit); err != nil {
				return err
			}
		}
		if i.DB == tuner.HighGo {
			if err := i.updatePGPass(true); err != nil {
				return err
			}
		}
		for _, path := range i.ownedTemp(accounts) {
			if mounted(path) {
				continue
			}
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			emit("已清理临时残留", path)
		}
		if !preserveLog {
			for _, name := range usersFor(i.DB) {
				gid, members, err := groupInfo(ctx, name)
				if err != nil {
					return err
				}
				if a := accounts[name]; a != nil {
					if len(processesByUID(map[int]bool{a.uid: true})) != 0 {
						return fmt.Errorf("系统账号 %s 仍有进程运行", name)
					}
					if err := hostCommand(ctx, "userdel", name); err != nil {
						return err
					}
					emit("已删除系统账号", name)
				}
				if gid >= 0 && len(members) == 0 {
					if current, _, _ := groupInfo(ctx, name); current >= 0 {
						if err := hostCommand(ctx, "groupdel", name); err != nil {
							return err
						}
					}
					emit("已删除用户组", name)
				}
			}
		}
	}
	return deleteGroup(groups[len(groups)-1])
}
func (i *Instance) cleanupDM8Group(ctx context.Context, emit func(string, ...string)) error {
	gid, members, err := groupInfo(ctx, "dmdba")
	if err != nil || gid < 0 {
		return err
	}
	for _, name := range []string{"root", i.User()} {
		member, saved := i.Record.DM8OriginalMembers[name]
		if saved && !member && contains(members, name) {
			if err := hostCommand(ctx, "gpasswd", "-d", name, "dmdba"); err != nil {
				return err
			}
			emit("已移出系统组 dmdba", name)
		}
	}
	if i.Record.DM8CreatedGroup {
		_, members, err = groupInfo(ctx, "dmdba")
		if err != nil {
			return err
		}
		if len(members) == 0 {
			groups, _ := os.ReadFile("/etc/passwd")
			for _, line := range strings.Split(string(groups), "\n") {
				fields := strings.Split(line, ":")
				if len(fields) > 3 && fields[3] == strconv.Itoa(gid) {
					return nil
				}
			}
			if err := hostCommand(ctx, "groupdel", "dmdba"); err != nil {
				return err
			}
			emit("已删除系统组", "dmdba")
		}
	}
	return nil
}
func (i *Instance) ownedTemp(accounts map[string]*account) []string {
	root := "/tmp"
	paths := map[string]map[int]bool{}
	uids := map[int]bool{}
	for _, name := range usersFor(i.DB) {
		owners := map[int]bool{0: true}
		if a := accounts[name]; a != nil {
			owners[a.uid], uids[a.uid] = true, true
		}
		paths[filepath.Join(root, "hsperfdata_"+name)] = owners
	}
	if i.DB == tuner.Vastbase && len(uids) > 0 {
		matches, _ := filepath.Glob(filepath.Join(root, ".vastbase_tmp_*"))
		for _, path := range matches {
			paths[path] = uids
		}
	}
	var result []string
	for path, owners := range paths {
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && owners[int(st.Uid)] {
				result = append(result, path)
			}
		}
	}
	slices.Sort(result)
	return result
}
func processesByUID(uids map[int]bool) map[int]string {
	out := map[int]string{}
	if len(uids) == 0 {
		return out
	}
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid < 2 {
			continue
		}
		token := processToken(pid)
		if token == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "status"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(line, "Uid:") {
				continue
			}
			for _, field := range strings.Fields(strings.TrimPrefix(line, "Uid:")) {
				if uid, err := strconv.Atoi(field); err == nil && uids[uid] && uid != 0 {
					out[pid] = token
					break
				}
			}
			break
		}
	}
	return out
}
func terminateUIDs(ctx context.Context, uids map[int]bool) (bool, error) {
	processes := processesByUID(uids)
	found := len(processes) > 0
	for _, signal := range []unix.Signal{unix.SIGTERM, unix.SIGKILL} {
		sent := map[int]string{}
		deadline := time.Now().Add(5 * time.Second)
		for len(processes) > 0 {
			for pid, token := range processes {
				if sent[pid] == token || processToken(pid) != token {
					continue
				}
				if err := unix.Kill(pid, signal); err != nil && err != unix.ESRCH {
					return found, err
				}
				sent[pid] = token
			}
			if time.Now().After(deadline) {
				break
			}
			if err := sleep(ctx, 100*time.Millisecond); err != nil {
				return found, err
			}
			processes = processesByUID(uids)
		}
	}
	if len(processes) > 0 {
		return found, fmt.Errorf("数据库系统账号仍有进程运行 %v", processes)
	}
	return found, nil
}

func CleanupShared(ctx context.Context, l Layout, report func(string)) (bool, error) {
	for _, db := range tuner.Engines {
		r, err := l.Read(db)
		if err != nil {
			return false, err
		}
		remaining, err := New(l, db, r).leftovers(ctx)
		if err != nil {
			return false, err
		}
		if r != nil || remaining {
			return false, nil
		}
	}
	for relative := range tuner.LinuxBaseline(1, 4096, nil) {
		path := filepath.Join(l.Etc, relative)
		if err := engine.RejectSymlinkDirs(filepath.Dir(path)); err != nil {
			return false, err
		}
		if !present(path) {
			continue
		}
		if err := removeFile(path); err != nil {
			return false, err
		}
		if report != nil {
			report("已清理系统级基线配置 " + path)
		}
		if l.Production() && strings.HasPrefix(relative, "sysctl") {
			_ = hostCommand(ctx, "sysctl", "--system")
		}
		if Systemd(l) && strings.HasPrefix(relative, "systemd") {
			_ = systemctl(ctx, "daemon-reload")
		}
	}
	for _, path := range []string{l.Data, l.Work} {
		if !mounted(path) && present(path) && engine.Empty(path) == nil {
			if err := os.Remove(path); err != nil {
				return false, err
			}
			if report != nil {
				report("已删除空目录 " + path)
			}
		}
	}
	path := filepath.Join(l.State, "bootstrap.log")
	if present(path) {
		if err := removeFile(path); err != nil {
			return false, err
		}
		if report != nil {
			report("已清理安装依赖日志 " + path)
		}
	}
	return true, nil
}

func PurgeCache(l Layout, db string, packages []core.Package, records map[string]*Record, report func(string)) error {
	if err := engine.RejectSymlinkDirs(l.Cache); err != nil {
		return err
	}
	if !present(l.Cache) {
		return nil
	}
	if db == "" {
		if mounted(l.Cache) {
			return fmt.Errorf("拒绝删除缓存挂载点 %s", l.Cache)
		}
		if err := os.RemoveAll(l.Cache); err != nil {
			return err
		}
		if report != nil {
			report("已清理安装包缓存目录 " + l.Cache)
		}
		return nil
	}
	const ownersFile = ".cndbgo:media.json"
	byName, exact := map[string]map[string]bool{}, map[string]map[string]bool{}
	add := func(target, name, media, digest string) {
		if media == "" {
			return
		}
		name = filepath.Base(media)
		if byName[name] == nil {
			byName[name] = map[string]bool{}
		}
		byName[name][target] = true
		if cacheDigest.MatchString(digest) {
			key := digest + "/" + name
			if exact[key] == nil {
				exact[key] = map[string]bool{}
			}
			exact[key][target] = true
		}
	}
	for _, p := range packages {
		digest := ""
		if p.SHA256 != nil {
			digest = *p.SHA256
		}
		add(p.Engine, "", p.Path, digest)
	}
	for engine, r := range records {
		if r != nil {
			add(engine, "", r.Media, r.MediaSHA256)
		}
	}
	dirs, err := os.ReadDir(l.Cache)
	if err != nil {
		return err
	}
	for _, entry := range dirs {
		if !entry.IsDir() || !cacheDigest.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(l.Cache, entry.Name())
		children, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		path := filepath.Join(dir, ownersFile)
		owners := map[string][]string{}
		if data, err := readRegular(path); err == nil {
			if err := json.Unmarshal(data, &owners); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		for _, child := range children {
			id := child.Name()
			if id == ownersFile || child.IsDir() {
				continue
			}
			name := id
			if owners[name] == nil && byName[name] == nil {
				for _, suffix := range []string{".part" + core.DownloadStateSuffix, ".part"} {
					if strings.HasSuffix(name, suffix) {
						name = strings.TrimSuffix(name, suffix)
						break
					}
				}
			}
			matches := map[string]bool{}
			for _, db := range owners[name] {
				matches[db] = true
			}
			for db := range exact[entry.Name()+"/"+name] {
				matches[db] = true
			}
			if len(matches) == 0 {
				matches = byName[name]
			}
			if len(matches) == 1 && matches[db] {
				childPath := filepath.Join(dir, id)
				if err := removeFile(childPath); err != nil {
					return err
				}
				if report != nil {
					report("已清理 " + db + " 安装包缓存 " + childPath)
				}
			}
		}
		dirty := false
		for name, list := range owners {
			if !contains(list, db) {
				continue
			}
			dirty = true
			owners[name] = slices.DeleteFunc(list, func(name string) bool { return name == db })
			if len(owners[name]) == 0 {
				delete(owners, name)
			}
		}
		if dirty {
			if len(owners) == 0 {
				if err := removeFile(path); err != nil {
					return err
				}
			} else if err := writeJSON(path, owners, 0o600); err != nil {
				return err
			}
		}
		if engine.Empty(dir) == nil && !mounted(dir) {
			if err := os.Remove(dir); err != nil {
				return err
			}
		}
	}
	return nil
}
