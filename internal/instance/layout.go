// Package instance manages installed database instances and their host resources.
package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"golang.org/x/sys/unix"
)

const (
	Ready           = "ready"
	NeedLicense     = "installed_need_license"
	NeedLicenseText = "已安装（待授权）"
	KingbaseTrial   = "金仓企业版自带 180 天试用授权，实际有效期以安装介质为准。"
)

var DatabaseNames = map[string]string{tuner.DM8: "DAMENG", tuner.Kingbase: "test", tuner.Vastbase: "vastbase", tuner.HighGo: "highgo"}

type Layout struct {
	Root, Opt, Data, Etc, Links, State, Cache, Work, Tools, PGPass, HighGoLicense string
}

// ReleaseRoot finds an isolated installation root from the installed executable.
func ReleaseRoot(executable string) string {
	path, err := filepath.EvalSymlinks(executable)
	if err != nil || !filepath.IsAbs(path) || filepath.Base(path) != "cndbgo" {
		return ""
	}
	bin := filepath.Dir(path)
	release := filepath.Dir(filepath.Dir(bin))
	if filepath.Base(bin) != "bin" || filepath.Base(release) != ".release" {
		return ""
	}
	prefix := filepath.Dir(release)
	opt := filepath.Dir(prefix)
	if filepath.Base(prefix) != "cndbgo" || filepath.Base(opt) != "opt" {
		return ""
	}
	root := filepath.Dir(opt)
	if root == string(os.PathSeparator) {
		return ""
	}
	return root
}

func NewLayout(root string) (Layout, error) {
	if root != "" {
		if strings.HasPrefix(root, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return Layout{}, err
			}
			root = filepath.Join(home, root[2:])
		}
		absolute, err := filepath.Abs(root)
		if err != nil {
			return Layout{}, err
		}
		root, err = resolveExisting(absolute)
		if err != nil {
			return Layout{}, err
		}
		if root == "/" || strings.ContainsAny(root, "\r\n\x00") {
			return Layout{}, fmt.Errorf("请为 --root 指定独立目录")
		}
	}
	prefix := root
	if prefix == "" {
		prefix = "/"
	}
	opt := filepath.Join(prefix, "opt/cndbgo")
	return Layout{Root: root, Opt: opt, Data: filepath.Join(prefix, "data/cndbgo"), Etc: filepath.Join(prefix, "etc"),
		Links: filepath.Join(prefix, "usr/local/bin"), State: filepath.Join(opt, ".state"), Cache: filepath.Join(opt, ".cache"),
		Work: filepath.Join(opt, ".work"), Tools: filepath.Join(opt, "bin"), PGPass: filepath.Join(prefix, "root/.pgpass"),
		HighGoLicense: filepath.Join(opt, "license/highgo/license.dat")}, nil
}

func resolveExisting(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	parent := filepath.Dir(path)
	if !os.IsNotExist(err) || path == parent {
		return "", err
	}
	if present(path) {
		return "", err
	}
	p, err := resolveExisting(parent)
	return filepath.Join(p, filepath.Base(path)), err
}

func (l Layout) Production() bool      { return l.Root == "" }
func (l Layout) ManifestCache() string { return filepath.Join(l.State, "manifest.json") }

func (l Layout) Preflight() error {
	if l.Production() && (runtime.GOOS != "linux" || os.Geteuid() != 0) {
		return productionPrivilegeError
	}
	if !l.Production() && os.Geteuid() == 0 {
		return fmt.Errorf("隔离根用于普通用户，请以普通用户运行 --root")
	}
	return nil
}

func (l Layout) Transaction(ctx context.Context, prepare bool, operation func() error) error {
	if err := l.Preflight(); err != nil {
		return err
	}
	if err := engine.RejectSymlinkDirs(l.State); err != nil {
		return err
	}
	if err := os.MkdirAll(l.State, 0o755); err != nil {
		return err
	}
	lock, err := openRegular(filepath.Join(l.State, "lock"), unix.O_WRONLY|unix.O_CREAT, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if err != unix.EWOULDBLOCK && err != unix.EINTR {
			return err
		}
		if err := sleep(ctx, 50*time.Millisecond); err != nil {
			return err
		}
	}
	for _, path := range []string{l.Data, l.Cache, l.Work, l.Tools} {
		if err := engine.RejectSymlinkDirs(path); err != nil {
			return err
		}
	}
	if prepare {
		if err := traversable(l.Data); err != nil {
			return err
		}
		if err := os.MkdirAll(l.Cache, 0o700); err != nil {
			return err
		}
		if err := os.MkdirAll(l.Work, 0o755); err != nil {
			return err
		}
	}
	return operation()
}

type Record struct {
	Phase                string          `json:"phase"`
	Installed            *bool           `json:"installed,omitempty"`
	Tuning               tuner.Result    `json:"tuning"`
	Media                string          `json:"media,omitempty"`
	MediaFormat          string          `json:"media_format,omitempty"`
	MediaSHA256          string          `json:"media_sha256,omitempty"`
	MediaSize            int64           `json:"media_size,omitempty"`
	PackageVersion       string          `json:"package_version,omitempty"`
	Major                string          `json:"major,omitempty"`
	DataDir              string          `json:"data_dir,omitempty"`
	Bin                  string          `json:"bin,omitempty"`
	Server               string          `json:"server,omitempty"`
	Client               string          `json:"client,omitempty"`
	OSUser               string          `json:"os_user,omitempty"`
	DatabaseUser         string          `json:"database_user,omitempty"`
	LocalAuth            string          `json:"local_auth,omitempty"`
	LDPreload            string          `json:"ld_preload,omitempty"`
	LicenseRequired      bool            `json:"license_required,omitempty"`
	LicensePresent       bool            `json:"license_present,omitempty"`
	LicenseSHA256        string          `json:"license_sha256,omitempty"`
	LicenseURL           string          `json:"license_url,omitempty"`
	VastbaseSilent       bool            `json:"vastbase_silent,omitempty"`
	VastbaseTrialLicense string          `json:"vastbase_trial_license,omitempty"`
	VastbaseRemoteUser   string          `json:"vastbase_remote_user,omitempty"`
	ResetBackup          bool            `json:"reset_backup,omitempty"`
	DM8CreatedGroup      bool            `json:"dm8_created_dmdba_group,omitempty"`
	DM8OriginalMembers   map[string]bool `json:"dm8_dmdba_original_members,omitempty"`
}

func (l Layout) Read(db string) (*Record, error) {
	if _, ok := tuner.Ports[db]; !ok {
		return nil, fmt.Errorf("未知数据库 %s", db)
	}
	data, err := readRegular(filepath.Join(l.State, db+".json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	for _, value := range []string{record.Bin, record.LDPreload} {
		if value != "" && (!filepath.IsLocal(value) || filepath.Clean(value) != value) {
			return nil, fmt.Errorf("实例状态路径无效 %s", value)
		}
	}
	for _, value := range []string{record.Server, record.Client, record.OSUser} {
		if value != "" && (!filepath.IsLocal(value) || filepath.Base(value) != value) {
			return nil, fmt.Errorf("实例状态名称无效 %s", value)
		}
	}
	return &record, nil
}
func (l Layout) Save(db string, r *Record) error {
	if _, ok := tuner.Ports[db]; !ok {
		return fmt.Errorf("未知数据库 %s", db)
	}
	return writeJSON(filepath.Join(l.State, db+".json"), r, 0o644)
}
func (l Layout) Records() (map[string]*Record, error) {
	records := map[string]*Record{}
	for _, db := range tuner.Engines {
		r, err := l.Read(db)
		if err != nil {
			return nil, err
		}
		if r != nil {
			records[db] = r
		}
	}
	return records, nil
}

type Instance struct {
	Layout Layout
	DB     string
	Record *Record
	// Shorter timeouts may be supplied by callers running a controlled installation.
	StartTimeout, StopTimeout, RetryInterval time.Duration
}

func New(l Layout, db string, r *Record) *Instance {
	if r == nil {
		r = &Record{}
	}
	return &Instance{Layout: l, DB: db, Record: r, StartTimeout: 60 * time.Second, StopTimeout: 60 * time.Second, RetryInterval: time.Second}
}

func (i *Instance) App() string { return filepath.Join(i.Layout.Opt, i.DB) }
func (i *Instance) Base() string {
	if i.Record.DataDir != "" {
		return i.Record.DataDir
	}
	return filepath.Join(i.Layout.Data, i.DB)
}
func (i *Instance) Data() string {
	if i.DB == tuner.DM8 {
		return filepath.Join(i.Base(), "DAMENG")
	}
	return i.Base()
}
func (i *Instance) Config() string { return filepath.Join(i.Data(), tuner.Files[i.DB]) }
func (i *Instance) Bin() string    { return filepath.Join(i.App(), i.Record.Bin) }
func (i *Instance) Unit() string   { return "cndbgo-" + i.DB + ".service" }
func (i *Instance) Port() int      { return tuner.Ports[i.DB] }
func (i *Instance) User() string {
	if i.DB == tuner.Vastbase {
		if i.Record.OSUser != "" {
			return i.Record.OSUser
		}
		if i.Record.Bin != "" {
			return "cndbgo-vb"
		}
	}
	return tuner.Users[i.DB]
}
func (i *Instance) DatabaseUser() string {
	switch i.DB {
	case tuner.Vastbase:
		if i.Record.DatabaseUser != "" {
			return i.Record.DatabaseUser
		}
		if i.Record.Bin != "" {
			return "vbadmin"
		}
	case tuner.HighGo:
		if i.Record.Tuning.Edition == "see" || (i.Record.Tuning.Roles != nil && len(*i.Record.Tuning.Roles) > 0) {
			return "sysdba"
		}
	}
	return core.Roles[i.DB]
}
func (i *Instance) DatabaseName() string { return DatabaseNames[i.DB] }
func (i *Instance) Credentials() string  { return filepath.Join(i.Layout.State, i.DB+".credentials") }
func (i *Instance) PIDFile() string      { return filepath.Join(i.Layout.State, i.DB+".pid") }
func (i *Instance) Log() string          { return filepath.Join(i.Layout.State, i.DB+".log") }
func (i *Instance) SocketDir() string    { return filepath.Join(i.App(), ".cndbgo-run") }
func (i *Instance) License() string {
	switch i.DB {
	case tuner.DM8:
		return filepath.Join(i.Bin(), "dm.key")
	case tuner.Kingbase:
		return filepath.Join(i.Bin(), "license.dat")
	case tuner.Vastbase:
		return filepath.Join(i.App(), "etc/license")
	default:
		if i.Record.MediaFormat == "bin" {
			return filepath.Join(i.App(), "license/license.dat")
		}
		if i.Record.Tuning.Edition == "see" {
			return filepath.Join(filepath.Dir(i.Bin()), "etc/hgdb.lic")
		}
		return filepath.Join(i.Data(), "hgdb.lic")
	}
}
func (i *Instance) HasLicense() bool {
	for _, path := range []string{i.License(), i.Record.VastbaseTrialLicense} {
		if path == "" {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return true
		} else if os.IsPermission(err) {
			return i.Record.LicensePresent || i.Record.LicenseSHA256 != ""
		}
	}
	return false
}
func (i *Instance) Save() error { return i.Layout.Save(i.DB, i.Record) }
func (i *Instance) Command() []string {
	server := filepath.Join(i.Bin(), i.Record.Server)
	if i.DB == tuner.DM8 {
		return []string{server, i.Config(), "-noconsole"}
	}
	return []string{server, "-D", i.Data()}
}
func (i *Instance) Environment() map[string]string {
	all := engine.VendorEnvironment(i.Bin())
	result := map[string]string{"PATH": all["PATH"], "LD_LIBRARY_PATH": all["LD_LIBRARY_PATH"], "HOME": i.App(),
		"LANG": "C.UTF-8", "TMPDIR": i.SocketDir()}
	key := map[string]string{tuner.DM8: "DM_HOME", tuner.Kingbase: "KINGBASE_HOME", tuner.Vastbase: "GAUSSHOME", tuner.HighGo: "HGDB_HOME"}[i.DB]
	result[key] = all[key]
	if i.DB != tuner.DM8 {
		result["PGDATA"], result["PGPORT"], result["PGHOST"] = i.Data(), fmt.Sprint(i.Port()), i.SocketDir()
	}
	if i.Record.LDPreload != "" {
		result["LD_PRELOAD"] = filepath.Join(i.App(), i.Record.LDPreload)
	}
	return result
}
func (i *Instance) Major() string {
	return core.PackageMajor(core.Package{Engine: i.DB, Version: i.Record.PackageVersion, Edition: i.Record.Tuning.Edition, Major: i.Record.Major})
}

func Within(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(relative)
}
func overlap(a, b string) bool { return Within(a, b) || Within(b, a) }

func CheckedDataPath(l Layout, value string) (string, error) {
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("数据目录必须是绝对路径 %s", value)
	}
	if strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("数据目录路径不能包含换行符或其他控制字符 %q", value)
	}
	target := filepath.Clean(value)
	for _, root := range []string{"/", "/var", "/tmp", "/home"} {
		if target == root {
			return "", fmt.Errorf("禁止将系统路径用作数据目录 %s", target)
		}
	}
	for _, root := range []string{"/bin", "/sbin", "/lib", "/lib64", "/usr", "/etc", "/boot", "/dev", "/proc", "/sys", "/run", "/root"} {
		if Within(root, target) {
			return "", fmt.Errorf("禁止将系统路径用作数据目录 %s", target)
		}
	}
	for _, root := range []string{"/opt/cndbgo", l.Opt, l.Etc, l.Links} {
		if overlap(root, target) {
			return "", fmt.Errorf("数据目录 %s 与程序管理目录 %s 重叠", target, root)
		}
	}
	current := "/"
	for _, part := range strings.Split(value, "/") {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("数据目录路径包含符号链接 %s，请使用实际路径", current)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("数据目录路径不是目录 %s", current)
		}
	}
	return target, nil
}

func checkDataParent(l Layout, path string) error {
	if !l.Production() {
		return nil
	}
	for dir := filepath.Dir(path); dir != "/"; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode().Perm()&1 == 0 {
			return fmt.Errorf("上级目录 %s 缺少其他用户遍历权限（x），数据库专用账号无法访问", dir)
		}
	}
	return nil
}
func checkDataOverlap(i *Instance, records map[string]*Record) error {
	for _, db := range tuner.Engines {
		other := New(i.Layout, db, records[db])
		def := filepath.Join(i.Layout.Data, db)
		reserved := []string{filepath.Join(i.Layout.Data, ".reset-"+db)}
		if db != i.DB || i.Base() != def {
			reserved = append(reserved, def)
		}
		if db != i.DB {
			reserved = append(reserved, other.Base(), other.ResetBackup())
		}
		for _, path := range reserved {
			if overlap(i.Base(), path) {
				return fmt.Errorf("%s 数据目录 %s 与 %s 管理的路径 %s 重叠", i.DB, i.Base(), db, path)
			}
		}
	}
	return nil
}
func InstallDataDirs(l Layout, dbs []string, requested string, records map[string]*Record) (map[string]string, error) {
	paths := map[string]string{}
	for _, db := range dbs {
		record := records[db]
		current := New(l, db, record)
		path := current.Base()
		if requested != "" {
			var err error
			path, err = CheckedDataPath(l, requested)
			if err != nil {
				return nil, err
			}
			if len(dbs) > 1 {
				path = filepath.Join(path, db)
			}
		}
		target, err := CheckedDataPath(l, path)
		if err != nil {
			return nil, err
		}
		if record != nil && target != current.Base() {
			if !RetryableInstall(record) || (current.IsRunning(context.Background()) && Listening(current.Port())) {
				return nil, fmt.Errorf("当前安装根已有 %s 实例且数据目录不同，请先卸载或使用原数据目录 %s", db, current.Base())
			}
			if overlap(target, current.Base()) {
				return nil, fmt.Errorf("%s 数据目录 %s 与上次安装的数据目录 %s 重叠", db, target, current.Base())
			}
		}
		if err := checkDataOverlap(New(l, db, &Record{DataDir: target}), records); err != nil {
			return nil, err
		}
		for name, other := range paths {
			if overlap(other, target) {
				return nil, fmt.Errorf("%s 数据目录 %s 与 %s 数据目录 %s 重叠", db, target, name, other)
			}
		}
		if record == nil || target != current.Base() || RetryableInstall(record) {
			if err := checkDataParent(l, target); err != nil {
				return nil, err
			}
			if record == nil || target != current.Base() {
				if err := engine.Empty(target); err != nil {
					return nil, err
				}
			}
		}
		paths[db] = target
	}
	return paths, nil
}

func traversable(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := traversable(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	return os.Chmod(path, 0o755)
}

func present(path string) bool { _, err := os.Lstat(path); return err == nil }
func file(path string) bool    { info, err := os.Stat(path); return err == nil && info.Mode().IsRegular() }
func openRegular(path string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("需要普通文件 %s", path)
	}
	return f, nil
}
func readRegular(path string) ([]byte, error) {
	f, err := openRegular(path, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
func writeJSON(path string, value any, mode os.FileMode) error {
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	return core.AtomicWrite(path, data.Bytes(), mode)
}
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func boolPtr(value bool) *bool { return &value }
