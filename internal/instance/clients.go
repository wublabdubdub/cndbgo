package instance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

func writeInstanceFile(path string, data []byte, mode os.FileMode) error {
	return engine.WriteOwned(path, data, mode, nil)
}
func removeFile(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
func (i *Instance) ClientBinary() string {
	name := core.Clients[i.DB]
	if native := filepath.Join(i.Bin(), name); file(native) {
		return native
	}
	if i.Record.Client != "" {
		name = i.Record.Client
	}
	return filepath.Join(i.Bin(), name)
}
func (i *Instance) ClientEntry() string {
	return filepath.Join(i.Layout.Tools, core.Clients[i.DB])
}
func (i *Instance) ownedLink(path string) bool {
	target, err := os.Readlink(path)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	target = filepath.Clean(target)
	return target == filepath.Join(i.Layout.Tools, filepath.Base(path)) || Within(i.App(), target)
}
func (i *Instance) ClientCommand() string {
	entry := i.ClientEntry()
	link := filepath.Join(i.Layout.Links, core.Clients[i.DB])
	if i.Layout.Production() && i.ownedLink(link) {
		if actual, err := filepath.EvalSymlinks(link); err == nil {
			if expected, err := filepath.EvalSymlinks(entry); err == nil && actual == expected {
				return filepath.Base(link)
			}
		}
	}
	return entry
}

func (i *Instance) publishLauncher(name string) error {
	if err := engine.RejectSymlinkDirs(i.Layout.Tools); err != nil {
		return err
	}
	if err := os.MkdirAll(i.Layout.Tools, 0o755); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	src, err := os.Open(executable)
	if err != nil {
		return err
	}
	defer src.Close()
	source, err := src.Stat()
	if err != nil {
		return err
	}
	dest := filepath.Join(i.Layout.Tools, name)
	if source.Mode() == 0o755 {
		if current, err := os.Lstat(dest); err == nil && os.SameFile(current, source) {
			return nil
		}
	}
	stage, err := os.MkdirTemp(i.Layout.Tools, ".client-")
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	pending := filepath.Join(stage, name)
	defer os.Remove(pending)
	if source.Mode() == 0o755 && os.Link(executable, pending) == nil {
		if linked, err := os.Lstat(pending); err == nil && os.SameFile(linked, source) {
			return os.Rename(pending, dest)
		}
		if err := os.Remove(pending); err != nil {
			return err
		}
	}
	tmp, err := os.OpenFile(pending, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(tmp, src)
	if err := errors.Join(copyErr, tmp.Chmod(0o755), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(pending, dest)
}
func (i *Instance) PublishClient(t *ui.Terminal) error {
	if err := engine.RejectSymlinkDirs(i.Layout.Links); err != nil {
		return err
	}
	name := core.Clients[i.DB]
	if err := i.publishLauncher(name); err != nil {
		return err
	}
	legacy := core.LegacyClients[i.DB]
	if link := filepath.Join(i.Layout.Links, legacy); i.ownedLink(link) {
		if err := removeFile(link); err != nil {
			return err
		}
	}
	if err := removeFile(filepath.Join(i.Layout.Tools, legacy)); err != nil {
		return err
	}
	if !i.Layout.Production() {
		return nil
	}
	link := filepath.Join(i.Layout.Links, name)
	if err := os.MkdirAll(i.Layout.Links, 0o755); err != nil {
		return err
	}
	if i.ownedLink(link) {
		if current, err := os.Readlink(link); err == nil && current == i.ClientEntry() {
			return nil
		}
		stage, err := os.MkdirTemp(i.Layout.Links, ".cndbgo-client-")
		if err != nil {
			return err
		}
		defer os.Remove(stage)
		pending := filepath.Join(stage, name)
		if err := os.Symlink(i.ClientEntry(), pending); err != nil {
			return err
		}
		defer os.Remove(pending)
		return os.Rename(pending, link)
	}
	if err := os.Symlink(i.ClientEntry(), link); err != nil {
		if !os.IsExist(err) {
			return err
		}
		if t != nil {
			t.Write(t.Notice("warn", "客户端命令已被宿主机占用",
				[]ui.Field{{Label: "宿主命令", Value: link}, {Label: "本实例", Value: i.ClientEntry()}}, i.DB, nil))
		}
	}
	return nil
}

// RefreshClients upgrades the launchers of installed instances in place.
func RefreshClients(l Layout) {
	for _, db := range tuner.Engines {
		r, err := l.Read(db)
		if err != nil || r == nil || (r.Phase != Ready && r.Phase != NeedLicense) {
			continue
		}
		i := New(l, db, r)
		if !file(i.ClientBinary()) {
			continue
		}
		_ = i.PublishClient(nil)
		if db == tuner.Vastbase && l.Production() {
			_ = i.configureVastbaseLogin()
		}
	}
}

// Launcher resolves a managed launcher to its layout and engine or dm_service.
func Launcher(argv0 string) (Layout, string, bool) {
	name := filepath.Base(argv0)
	target := name
	if name != "dm_service" {
		target = ""
		for _, db := range tuner.Engines {
			if core.Clients[db] == name {
				target = db
				break
			}
		}
		if target == "" {
			return Layout{}, "", false
		}
	}
	path := argv0
	if !strings.ContainsRune(path, os.PathSeparator) {
		var err error
		path, err = os.Executable()
		if err != nil {
			return Layout{}, "", false
		}
	}
	resolved, err := filepath.Abs(path)
	if err != nil {
		return Layout{}, "", false
	}
	resolved, err = filepath.EvalSymlinks(resolved)
	if err != nil {
		return Layout{}, "", false
	}
	suffix := filepath.Join("opt", "cndbgo", "bin", name)
	if !strings.HasSuffix(resolved, "/"+suffix) {
		return Layout{}, "", false
	}
	root := strings.TrimSuffix(resolved, "/"+suffix)
	layout, err := NewLayout(root)
	return layout, target, err == nil
}

var conflictingClientVars = []string{"PGHOSTADDR", "OM_PGHOST", "OM_GAUSSLOG", "OM_GPHOME"}

func (i *Instance) clientDefaults() map[string]string {
	instEnv := i.Environment()
	env := map[string]string{"PATH": i.Bin(), "LD_LIBRARY_PATH": instEnv["LD_LIBRARY_PATH"]}
	for _, name := range []string{"DM_HOME", "KINGBASE_HOME", "GAUSSHOME", "HGDB_HOME", "LD_PRELOAD"} {
		if value := instEnv[name]; value != "" {
			env[name] = value
		}
	}
	if i.DB == tuner.DM8 {
		return env
	}
	env["PGDATA"], env["PGPORT"], env["PGDATABASE"] = i.Data(), strconv.Itoa(i.Port()), i.DatabaseName()
	env["PGHOST"], env["PGUSER"] = "127.0.0.1", i.DatabaseUser()
	if i.DB == tuner.Vastbase {
		if i.Record.LocalAuth == "socket" && len(i.SocketDir()) < 88 {
			env["PGHOST"] = i.SocketDir()
		} else if i.Record.VastbaseRemoteUser != "" {
			env["PGUSER"] = i.Record.VastbaseRemoteUser
		}
	}
	return env
}

func (i *Instance) ClientEnvironment(baseEnv []string) []string {
	overrides := i.clientDefaults()
	base := make([]string, 0, len(baseEnv))
	var path string
	hasPassfile := false
	for _, field := range baseEnv {
		key, value, _ := strings.Cut(field, "=")
		if i.DB != tuner.DM8 && slices.Contains(conflictingClientVars, key) {
			continue
		}
		if key == "PATH" {
			path = value
		}
		if key == "PGPASSFILE" {
			hasPassfile = true
		}
		base = append(base, field)
	}
	if path != "" {
		overrides["PATH"] += string(os.PathListSeparator) + path
	}
	if i.DB == tuner.HighGo && !hasPassfile && file(i.Layout.PGPass) {
		if f, err := os.Open(i.Layout.PGPass); err == nil {
			f.Close()
			overrides["PGPASSFILE"] = i.Layout.PGPass
		}
	}
	return bootstrap.Environment(base, overrides)
}

var vastbaseConninfoField = regexp.MustCompile(`^[[:space:]]*([a-z_]+)[[:space:]]*=[[:space:]]*(?:'(?:\\.|[^'\\])*'|(?:\\.|[^[:space:]\\])*)`)

func vastbaseExplicitTarget(value string) bool {
	value = strings.TrimSpace(value)
	for _, scheme := range []string{"postgres://", "postgresql://", "vastbase://"} {
		if strings.HasPrefix(value, scheme) {
			return true
		}
	}
	for field := vastbaseConninfoField.FindStringSubmatch(value); field != nil; field = vastbaseConninfoField.FindStringSubmatch(value) {
		switch field[1] {
		case "host", "hostaddr", "user", "service":
			return true
		}
		value = value[len(field[0]):]
	}
	return false
}

func (i *Instance) vastbaseLocalSocketDrop(args []string, goos string, euid int) bool {
	if i.DB != tuner.Vastbase || i.Record.LocalAuth != "socket" || len(i.SocketDir()) >= 88 ||
		!i.Layout.Production() || goos != "linux" || euid != 0 {
		return false
	}
	var positionalDB, namedDB, endOptions bool
	for len(args) != 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case !endOptions && arg == "--":
			endOptions = true
		case !endOptions && strings.HasPrefix(arg, "--"):
			option, value, attached := strings.Cut(arg, "=")
			if strings.HasPrefix("--host", option) || strings.HasPrefix("--username", option) {
				return false
			}
			if strings.HasPrefix("--dbname", option) {
				option = "--dbname"
			}
			switch option {
			case "--dbname", "--command", "--file", "--field-separator", "--log-file", "--output", "--port",
				"--pset", "--record-separator", "--set", "--table-attr", "--variable":
				if !attached && len(args) != 0 {
					value, args = args[0], args[1:]
				}
				if option == "--dbname" {
					if vastbaseExplicitTarget(value) {
						return false
					}
					namedDB = true
				}
			}
		case !endOptions && len(arg) > 1 && arg[0] == '-':
			// Short options can be grouped. An option that takes a value ends the group.
			for offset, option := range arg[1:] {
				if option == 'h' || option == 'U' {
					return false
				}
				if !strings.ContainsRune("cdfFLoPpRTv", option) {
					continue
				}
				if option == 'd' {
					namedDB = true
				}
				value := arg[offset+2:]
				if value == "" && len(args) != 0 {
					value, args = args[0], args[1:]
				}
				if option == 'd' && vastbaseExplicitTarget(value) {
					return false
				}
				break
			}
		default:
			if positionalDB || vastbaseExplicitTarget(arg) {
				return false
			}
			positionalDB = true
		}
	}
	// With -d, the first positional argument is a username.
	return !namedDB || !positionalDB
}

func (i *Instance) clientLaunchEnvironment(baseEnv, args []string, goos string, euid int) ([]string, bool) {
	env := i.ClientEnvironment(baseEnv)
	drop := i.vastbaseLocalSocketDrop(args, goos, euid)
	if drop {
		env = bootstrap.Environment(env, map[string]string{"HOME": i.App(), "USER": i.User(), "LOGNAME": i.User()})
	}
	return env, drop
}

func (i *Instance) vastbaseSocketOwner() (*engine.Owner, error) {
	if i.User() != tuner.Users[tuner.Vastbase] && i.User() != "cndbgo-vb" {
		return nil, fmt.Errorf("海量本机免密连接需要 cndbgo 专用账号")
	}
	owner, err := i.Owner()
	if err != nil {
		return nil, fmt.Errorf("无法读取海量专用账号 %s：%w", i.User(), err)
	}
	return owner, nil
}

func (i *Instance) clientArgs(args []string, canUseOSAuth bool) []string {
	if i.DB == tuner.DM8 && i.Record.LocalAuth == "os" && len(args) == 0 && canUseOSAuth {
		return []string{"/", "as", "sysdba"}
	}
	return args
}

// clientAuth returns the final arguments and the supplementary group list only when it needs changing.
func (i *Instance) clientAuth(ctx context.Context, args []string) ([]string, []int, error) {
	if i.DB != tuner.DM8 || i.Record.LocalAuth != "os" {
		return args, nil, nil
	}
	root := os.Geteuid() == 0
	addGroup := root && i.Layout.Production() && runtime.GOOS == "linux"
	if !addGroup && (root || len(args) != 0) {
		return i.clientArgs(args, root), nil, nil
	}
	gid, _, err := groupInfo(ctx, "dmdba")
	if err != nil {
		return nil, nil, fmt.Errorf("无法查询 dmdba 组：%w", err)
	}
	if gid < 0 {
		return i.clientArgs(args, root), nil, nil
	}
	groups, err := os.Getgroups()
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取当前进程的附加组：%w", err)
	}
	inGroup := slices.Contains(groups, gid)
	args = i.clientArgs(args, root || inGroup || os.Getegid() == gid)
	if addGroup && !inGroup {
		return args, append(groups, gid), nil
	}
	return args, nil, nil
}

func (i *Instance) ExecClient(ctx context.Context, args []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	binary := i.executableClient()
	if binary == "" {
		return fmt.Errorf("未安装%s客户端", tuner.Names[i.DB])
	}
	args, groups, err := i.clientAuth(ctx, args)
	if err != nil {
		return err
	}
	env, drop := i.clientLaunchEnvironment(os.Environ(), args, runtime.GOOS, os.Geteuid())
	argv := append([]string{binary}, args...)
	// The syscall credential setters update every Linux thread before exec.
	if drop {
		owner, err := i.vastbaseSocketOwner()
		if err != nil {
			return err
		}
		if err := syscall.Setgroups([]int{owner.GID}); err != nil {
			return fmt.Errorf("无法设置海量客户端附加组：%w", err)
		}
		if err := syscall.Setgid(owner.GID); err != nil {
			return fmt.Errorf("无法设置海量客户端 GID：%w", err)
		}
		if err := syscall.Setuid(owner.UID); err != nil {
			return fmt.Errorf("无法设置海量客户端 UID：%w", err)
		}
	}
	if len(groups) == 0 {
		return syscall.Exec(binary, argv, env)
	}
	if err := syscall.Setgroups(groups); err != nil {
		return fmt.Errorf("无法加入 dmdba 附加组：%w", err)
	}
	err = syscall.Exec(binary, argv, env)
	return errors.Join(err, syscall.Setgroups(groups[:len(groups)-1]))
}

func (i *Instance) RunClient(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) error {
	args, groups, err := i.clientAuth(ctx, args)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, i.ClientBinary(), args...)
	env, drop := i.clientLaunchEnvironment(os.Environ(), args, runtime.GOOS, os.Geteuid())
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, errOut
	if drop {
		owner, err := i.vastbaseSocketOwner()
		if err != nil {
			return err
		}
		credential(cmd, owner, nil)
	} else if len(groups) != 0 {
		extra := make([]uint32, len(groups))
		for index, gid := range groups {
			extra[index] = uint32(gid)
		}
		credential(cmd, &engine.Owner{UID: os.Geteuid(), GID: os.Getegid()}, extra)
	}
	return cmd.Run()
}

var vbProfile = regexp.MustCompile(`(?ms)^# cndbgo Vastbase begin\n.*?^# cndbgo Vastbase end\n`)

func (i *Instance) configureVastbaseLogin() error {
	if i.Layout.Production() && i.User() != tuner.Users[tuner.Vastbase] && i.User() != "cndbgo-vb" {
		return fmt.Errorf("海量登录配置仅支持 cndbgo 专用账号")
	}
	env := i.clientDefaults()
	var block strings.Builder
	block.WriteString("# cndbgo Vastbase begin\n")
	for _, name := range []string{"PGHOST", "PGPORT", "GAUSSHOME", "LD_LIBRARY_PATH", "PGDATABASE", "PGUSER"} {
		fmt.Fprintf(&block, "export %s=%s\n", name, ShellQuote(env[name]))
	}
	fmt.Fprintf(&block, "export PATH=%s:%s:\"$PATH\"\n# cndbgo Vastbase end\n", ShellQuote(i.Layout.Tools), ShellQuote(i.Bin()))
	profile := filepath.Join(i.App(), ".bash_profile")
	for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
		if path := filepath.Join(i.App(), name); present(path) {
			profile = path
			break
		}
	}
	for _, file := range []string{filepath.Join(i.App(), ".bashrc"), profile} {
		data, err := readRegular(file)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		content := vbProfile.ReplaceAllString(string(data), "")
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if content+block.String() != string(data) {
			if err := i.write(file, []byte(content+block.String()), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

var pgpassBlock = regexp.MustCompile(`(?ms)^# cndbgo highgo begin\r?\n(.*?)^# cndbgo highgo end(?:\r?\n|$)`)
var pgpassEntry = regexp.MustCompile(`^(127\.0\.0\.1|localhost):5866:\*:(highgo|sysdba|syssso|syssao):`)

func removePGPass(original string) string {
	return pgpassBlock.ReplaceAllStringFunc(original, func(block string) string {
		match := pgpassBlock.FindStringSubmatch(block)
		var result strings.Builder
		for _, line := range strings.SplitAfter(match[1], "\n") {
			if !pgpassEntry.MatchString(line) {
				result.WriteString(line)
			}
		}
		return result.String()
	})
}
func (i *Instance) updatePGPass(remove bool) error {
	path := i.Layout.PGPass
	if remove {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			return nil
		}
	}
	data, err := readRegular(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	output := removePGPass(string(data))
	if !remove {
		roles, err := i.RoleCredentials()
		if err != nil {
			return err
		}
		pw := strings.NewReplacer("\\", "\\\\", ":", "\\:").Replace(roles[i.DatabaseUser()])
		output = fmt.Sprintf("# cndbgo highgo begin\n127.0.0.1:%d:*:%s:%s\nlocalhost:%d:*:%s:%s\n# cndbgo highgo end\n",
			i.Port(), i.DatabaseUser(), pw, i.Port(), i.DatabaseUser(), pw) + output
	}
	if remove && output == string(data) {
		return nil
	}
	if remove && output == "" {
		return removeFile(path)
	}
	return writeInstanceFile(path, []byte(output), 0o600)
}

func (i *Instance) LoginFields(showPassword bool) []ui.Field {
	return i.loginFields(showPassword, os.Geteuid(), os.Getenv("SUDO_USER"))
}

func (i *Instance) loginFields(showPassword bool, euid int, sudoUser string) []ui.Field {
	client := i.ClientCommand()
	cmd := ShellQuote(client)
	executor := "root"
	if !i.Layout.Production() {
		executor = "当前用户"
	}
	sudo := i.Layout.Production() && (euid != 0 || sudoUser != "" && sudoUser != "root")
	var sudoCmd string
	if sudo {
		entry := i.ClientEntry()
		if client == core.Clients[i.DB] {
			entry = filepath.Join(i.Layout.Links, client)
		}
		sudoCmd = ShellQuote(entry)
	}
	switch i.DB {
	case tuner.DM8:
		if i.Record.LocalAuth == "os" {
			note := executor + " 免密直连（直接执行 " + cmd + " 亦可）"
			if sudo {
				cmd = "sudo " + sudoCmd
				note = "root / sudo 免密直连（直接执行 " + cmd + " 亦可）"
			}
			return []ui.Field{{Label: "登录", Value: cmd + " / as sysdba", Note: note, Command: true}}
		}
		if showPassword {
			if roles, err := i.RoleCredentials(); err == nil && roles["SYSDBA"] != "" {
				return []ui.Field{{Label: "登录", Value: cmd + " " + ShellQuote(DMConnectString("SYSDBA", roles["SYSDBA"], i.Port())), Note: executor, Command: true}}
			}
		}
		return []ui.Field{{Label: "登录", Value: cmd + " /nolog", Note: executor, Command: true}, {Value: "在 DIsql 中执行 login，输入连接地址、账号和密码"}}
	default:
		user := i.DatabaseUser()
		if i.Record.VastbaseRemoteUser != "" {
			user = i.Record.VastbaseRemoteUser
		}
		tcp := fmt.Sprintf("%s -h 127.0.0.1 -p %d -U %s -d %s", cmd, i.Port(), ShellQuote(user), i.DatabaseName())
		if i.DB == tuner.Vastbase && i.Record.LocalAuth == "socket" {
			note := ""
			if i.Record.VastbaseRemoteUser != "" {
				note = "远端/JDBC 请使用 " + i.Record.VastbaseRemoteUser
			}
			loginNote := executor + " 免密直连 · 亦可 su - " + ShellQuote(i.User())
			if sudo {
				cmd = "sudo " + sudoCmd
				loginNote = "root / sudo 免密直连 · 亦可 sudo su - " + ShellQuote(i.User())
			}
			return []ui.Field{{Label: "登录", Value: cmd + " -r", Note: loginNote, Command: true},
				{Label: "TCP", Value: tcp, Note: note, Command: true}}
		}
		auth := i.Record.LocalAuth
		if i.DB == tuner.HighGo && auth == "" && i.Layout.Production() && file(i.Layout.PGPass) {
			auth = "pgpass"
		}
		if (i.DB == tuner.Kingbase || i.DB == tuner.HighGo) && auth != "" {
			note := executor + " 免密直连"
			if sudo {
				switch {
				case auth == "trust":
					note = "本机免密直连"
				case i.DB == tuner.HighGo && auth == "pgpass":
					cmd = "sudo " + sudoCmd
					note = "root / sudo 免密直连"
				}
			}
			return []ui.Field{{Label: "登录", Value: cmd, Note: note, Command: true},
				{Label: "TCP", Value: tcp, Note: "显式 TCP 连接参数", Command: true}}
		}
		note := executor + "，按提示输入密码"
		if i.Record.LocalAuth != "" {
			note = executor + " 免密"
		}
		return []ui.Field{{Label: "登录", Value: tcp, Note: note, Command: true}}
	}
}
func (i *Instance) AccessFields(state, url string, showPassword bool) []ui.Field {
	user, db := i.DatabaseUser(), i.DatabaseName()
	if i.DB == tuner.HighGo && user == "sysdba" {
		user += " (三权: " + strings.Join(tuner.HighGoRoles[:], "/") + ")"
	}
	if i.DB == tuner.DM8 {
		db = "DAMENG (CNDBGO_DM8)"
	}
	fields := []ui.Field{{Label: "连接", Value: fmt.Sprintf("127.0.0.1:%d / %s", i.Port(), db)}, {Label: "数据目录", Value: i.Data()}}
	mode := i.Record.Tuning.Mode
	if i.DB == tuner.HighGo {
		mode = "pg"
	}
	if mode == "" {
		mode = "-"
	}
	if i.Record.PackageVersion != "" || i.Record.Major != "" || mode != "-" {
		version := i.Record.PackageVersion
		if version == "" {
			version = strings.ToUpper(i.Major())
		}
		fields = append(fields, ui.Field{Label: "版本 / 模式", Value: version + " · " + mode})
	}
	if showPassword {
		roles, _ := i.RoleCredentials()
		pw := roles[i.DatabaseUser()]
		note := "0600 已存档"
		if pw == "" {
			pw, note = "记录不可用", ""
		}
		fields = append(fields, ui.Field{Label: "账号", Value: user}, ui.Field{Label: "密码", Value: pw, Note: note}, ui.Field{Label: "凭据", Value: i.Credentials()})
	} else {
		fields = append(fields, ui.Field{Label: "账号", Value: user + "  ·  凭据 " + i.Credentials()})
	}
	label := "未配置"
	switch {
	case state == "待授权":
		label = "待启用"
	case i.HasLicense() && i.Record.LicenseSHA256 != "":
		label = "已替换"
	case i.DB == tuner.DM8 || i.DB == tuner.Kingbase || i.DB == tuner.HighGo && i.DatabaseUser() == "sysdba":
		label = "内置试用授权"
	case i.HasLicense():
		label = "已放置"
	}
	if !showPassword || state == "待授权" || i.DB == tuner.Kingbase && i.Record.LicenseSHA256 == "" || url != "" && !i.HasLicense() {
		if showPassword && i.DB == tuner.Kingbase && state != "待授权" && i.Record.LicenseSHA256 == "" {
			label = "内置 180 天试用授权"
		}
		if url != "" {
			label += "  ·  " + url
		}
		fields = append(fields, ui.Field{Label: "授权", Value: label})
	}
	if state == "待授权" {
		fields = append(fields, ui.Field{Label: "启用", Value: CommandFor(i.Layout, "license "+i.DB+" '<授权文件>'"), Command: true},
			ui.Field{Value: "授权启用并启动实例后再登录"})
	}
	return append(fields, i.LoginFields(showPassword)...)
}
