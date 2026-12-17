// Package engine adapts vendor installation media to cndbgo instances.
package engine

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/archive"
	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

var servers = map[string][]string{
	tuner.DM8: {"dmserver"}, tuner.Kingbase: {"kingbase"}, tuner.Vastbase: {"vastbase", "gaussdb", "postgres"}, tuner.HighGo: {"postgres", "highgo", "hgdb"},
}

type Runtime struct {
	DB, App, Data, Work, Bin, Format, User, License, Password string
	Port                                                      int
	Strict, VastbaseSilent                                    bool
	Tuning                                                    tuner.Result
	Owner                                                     *Owner
	Log                                                       io.Writer
	Configure                                                 func(*exec.Cmd)
	Runner                                                    bootstrap.Runner
	OpenSSL                                                   *bootstrap.OpenSSL
	Packages                                                  *bootstrap.PackageManager
}
type Owner struct{ UID, GID int }
type Media struct{ Path, Payload, Installer string }
type Installed struct {
	Bin, Server, Client string
	VastbaseSilent      bool
}
type Initialized struct{ Preload, Edition string }

func (r *Runtime) env() []string {
	values := []string{"PATH=" + bootstrap.SystemPath, "HOME=" + r.Work, "TMPDIR=" + r.Work, "TMP=" + r.Work, "TEMP=" + r.Work, "LANG=C.UTF-8"}
	values = append(values, "CNDBGO_APP="+r.App, "CNDBGO_DATA="+r.Data, "CNDBGO_WORK="+r.Work,
		"CNDBGO_KIND="+r.Format, "CNDBGO_MODE="+r.Tuning.Mode, "CNDBGO_EDITION="+r.Tuning.Edition)
	if !strings.Contains(r.Work, " ") {
		values = append(values, "JAVA_TOOL_OPTIONS=-Djava.io.tmpdir="+r.Work)
	}
	if r.Bin != "" {
		values = bootstrap.Environment(values, VendorEnvironment(r.Bin))
	}
	return values
}

func VendorEnvironment(bin string) map[string]string {
	home := filepath.Dir(bin)
	return map[string]string{"PATH": bin + ":" + bootstrap.SystemPath,
		"LD_LIBRARY_PATH": strings.Join([]string{filepath.Join(home, "lib"), filepath.Join(home, "lib/postgresql"), filepath.Join(home, "lib64"), bin}, ":"),
		"DM_HOME":         home, "KINGBASE_HOME": home, "GAUSSHOME": home, "HGDB_HOME": home,
	}
}

func (r *Runtime) options() bootstrap.CommandOptions {
	return bootstrap.CommandOptions{Dir: r.Work, Env: r.env(), Configure: r.Configure, Log: r.Log}
}
func (r *Runtime) run(ctx context.Context, file string, args []string, options bootstrap.CommandOptions) ([]byte, error) {
	run := r.Runner
	if run == nil {
		run = bootstrap.Run
	}
	return run(ctx, file, args, options)
}
func (r *Runtime) capture(ctx context.Context, file string, args ...string) ([]byte, error) {
	options := r.options()
	options.Log = nil
	return r.run(ctx, file, args, options)
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}
func regular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
func nonempty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func Find(root string, match func(string, fs.DirEntry) bool) (string, error) {
	var filename string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && match(path, d) {
			filename = path
			return fs.SkipAll
		}
		return nil
	})
	return filename, err
}
func FindName(root, name string) string {
	file, _ := Find(root, func(_ string, d fs.DirEntry) bool { return strings.EqualFold(d.Name(), name) })
	return file
}

func searchPayload(root, work, marker string, required ...string) (string, error) {
	count := 0
	var search func(string, int) (string, error)
	search = func(dir string, depth int) (string, error) {
		found, err := Find(dir, func(path string, d fs.DirEntry) bool {
			bin := filepath.Dir(path)
			if d.Name() != marker || filepath.Base(bin) != "bin" || !executable(path) {
				return false
			}
			for _, name := range required {
				if !executable(filepath.Join(bin, name)) {
					return false
				}
			}
			return true
		})
		if err != nil {
			return "", err
		}
		if found != "" {
			return filepath.Dir(filepath.Dir(found)), nil
		}
		if depth >= 6 {
			return "", nil
		}
		archives := []string{}
		if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			for _, suffix := range []string{".tar.gz", ".tar.xz", ".tgz", ".tar.bz2", ".tar.zst", ".tar"} {
				if strings.HasSuffix(d.Name(), suffix) {
					archives = append(archives, path)
					break
				}
			}
			return nil
		}); err != nil {
			return "", err
		}
		for _, filename := range archives {
			if count >= 64 {
				return "", nil
			}
			count++
			dest, err := os.MkdirTemp(work, "nested-")
			if err != nil {
				return "", err
			}
			if err := archive.ExtractTAR(filename, dest); err == nil {
				if payload, err := search(dest, depth+1); err != nil || payload != "" {
					return payload, err
				}
			}
		}
		return "", nil
	}
	payload, err := search(root, 0)
	if err == nil && payload == "" {
		return "", fmt.Errorf("介质中缺少完整的 bin/%s 安装目录", marker)
	}
	return payload, err
}

func (r *Runtime) Prepare(packageFile string) (Media, error) {
	path := filepath.Join(r.Work, "media")
	media := Media{Path: path}
	if r.Format == "iso" {
		entry := map[string]string{tuner.DM8: "DMInstall.bin", tuner.Kingbase: "setup.sh"}[r.DB]
		if err := archive.ExtractISO(packageFile, path, archive.ISOOptions{PreferExternal: r.Owner == nil, Entry: entry}); err != nil {
			return media, err
		}
	} else if err := archive.Extract(r.Format, packageFile, path); err != nil {
		return media, err
	}
	var err error
	switch r.DB {
	case tuner.DM8:
		media.Installer = FindName(path, "DMInstall.bin")
		if media.Installer == "" {
			err = fmt.Errorf("介质中缺少 DMInstall.bin")
		}
	case tuner.Kingbase:
		media.Installer = filepath.Join(path, "setup.sh")
		if !regular(media.Installer) {
			media.Installer = FindName(path, "setup.sh")
		}
		if r.Format == "deb" || r.Format == "rpm" || media.Installer == "" {
			preferred := filepath.Join(path, "opt", "Kingbase", "ES", "Server")
			if executable(filepath.Join(preferred, "bin", "initdb")) && executable(filepath.Join(preferred, "bin", "sys_ctl")) &&
				executable(filepath.Join(preferred, "bin", "ksql")) {
				media.Payload = preferred
			} else {
				media.Payload, err = searchPayload(path, r.Work, "initdb", "sys_ctl", "ksql")
			}
		}
		if media.Installer != "" {
			err = nil
		}
	case tuner.Vastbase:
		media.Installer, err = Find(path, func(p string, d fs.DirEntry) bool {
			return d.Name() == "vastbase_installer" && filepath.Base(filepath.Dir(p)) == "vastbase-installer" && executable(p)
		})
		if err == nil && media.Installer == "" {
			media.Payload, err = searchPayload(path, r.Work, "vb_initdb", "vb_ctl", "vsql")
		}
	case tuner.HighGo:
		paths, _ := filepath.Glob(filepath.Join(path, "opt", "highgo", "hgdb*"))
		for _, p := range paths {
			if executable(filepath.Join(p, "bin", "initdb")) && executable(filepath.Join(p, "bin", "pg_ctl")) && executable(filepath.Join(p, "bin", "psql")) {
				media.Payload = p
				break
			}
		}
		if media.Payload == "" {
			media.Payload, err = searchPayload(path, r.Work, "initdb", "pg_ctl", "psql")
		}
		if err == nil && r.Format == "bin" {
			if info, err := os.Stat(filepath.Join(media.Payload, "lib")); err != nil || !info.IsDir() {
				return media, fmt.Errorf("瀚高 BIN 介质缺少 lib 目录")
			}
		}
	default:
		err = fmt.Errorf("未知数据库 %s", r.DB)
	}
	return media, err
}

func (r *Runtime) Install(ctx context.Context, media Media) (Installed, error) {
	options := r.options()
	var result Installed
	var err error
	switch {
	case r.DB == tuner.DM8:
		setup := media.Installer
		info, err := os.Stat(setup)
		if err != nil {
			return result, err
		}
		if err := os.Chmod(setup, info.Mode().Perm()|0o100); err != nil {
			return result, err
		}
		response := filepath.Join(r.Work, "dm8.xml")
		if err := r.write(response, []byte(DMResponse(r.App)), 0o600); err != nil {
			return result, err
		}
		options.Dir = filepath.Dir(setup)
		if _, err := r.run(ctx, setup, []string{"-q", response}, options); err != nil {
			return result, err
		}
		if init := FindName(r.App, "dminit"); init != "" {
			result.Bin = filepath.Dir(init)
		}
	case r.DB == tuner.Kingbase && media.Payload == "":
		options.Dir = filepath.Dir(media.Installer)
		template, _ := os.ReadFile(filepath.Join(options.Dir, "setup", "silent.cfg"))
		response := filepath.Join(r.Work, "silent.cfg")
		if err := r.write(response, []byte(KingbaseResponse(string(template), r)), 0o600); err != nil {
			return result, err
		}
		defer os.Remove(response)
		if _, err := r.run(ctx, "/bin/sh", []string{media.Installer, "-i", "silent", "-f", response}, options); err != nil {
			return result, err
		}
		payload, err := searchPayload(r.App, r.Work, "initdb", "sys_ctl", "ksql")
		if err != nil {
			return result, err
		}
		result.Bin = filepath.Join(payload, "bin")
	case r.DB == tuner.Vastbase && media.Installer != "":
		result.Bin, err = r.installVastbase(ctx, media.Installer)
		result.VastbaseSilent = err == nil
	default:
		err = CopyTree(media.Payload, r.App, false)
		result.Bin = filepath.Join(r.App, "bin")
	}
	if err != nil {
		return result, err
	}
	if result.Bin == "" {
		return result, fmt.Errorf("%s 安装目录缺少数据库程序", r.DB)
	}
	if r.DB == tuner.Kingbase {
		target := filepath.Join(result.Bin, "license.dat")
		key := r.License
		if key == "" && !nonempty(target) {
			for _, root := range []string{r.App, r.Data, media.Path} {
				key, _ = Find(root, func(p string, d fs.DirEntry) bool { return d.Name() == "license.dat" && nonempty(p) })
				if key != "" {
					break
				}
			}
		}
		if key != "" {
			data, err := readVendorFile(key, 16*core.MiB)
			if err != nil {
				return result, err
			}
			if err := r.write(target, data, 0o600); err != nil {
				return result, err
			}
		}
	}
	result.Server, result.Client, err = Identify(r.DB, result.Bin)
	return result, err
}

func Identify(db, bin string) (server, client string, err error) {
	for _, name := range servers[db] {
		if executable(filepath.Join(bin, name)) {
			server = name
			break
		}
	}
	client = core.Clients[db]
	if db == tuner.HighGo && !executable(filepath.Join(bin, client)) && executable(filepath.Join(bin, "hgsql")) {
		client = "hgsql"
	}
	if server == "" || !executable(filepath.Join(bin, client)) {
		return "", "", fmt.Errorf("%s 安装目录缺少数据库服务或客户端 %s", db, bin)
	}
	return server, client, nil
}

func DMResponse(app string) string {
	var path strings.Builder
	_ = xml.EscapeText(&path, []byte(app))
	return fmt.Sprintf("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<DATABASE>\n  <LANGUAGE>zh</LANGUAGE>\n"+
		"  <TIME_ZONE>+08:00</TIME_ZONE>\n  <INSTALL_TYPE>1</INSTALL_TYPE>\n  <INSTALL_PATH>%s</INSTALL_PATH>\n"+
		"  <INIT_DB>N</INIT_DB>\n  <CREATE_DB_SERVICE>N</CREATE_DB_SERVICE>\n  <STARTUP_DB_SERVICE>N</STARTUP_DB_SERVICE>\n</DATABASE>\n", path.String())
}

var kbInstallPath = regexp.MustCompile(`(?m)^[ \t]*INSTALL_PATH[ \t]*=`)
var kbShortMode = regexp.MustCompile(`(?m)^[ \t]*-m(?:[ \t,=]|$)`)
var kbModes = map[string]string{"oracle": "ORACLE", "mysql": "MySQL", "pg": "PG", "sqlserver": "SQLServer"}

func KingbaseResponse(template string, r *Runtime) string {
	mode := kbModes[r.Tuning.Mode]
	if kbInstallPath.MatchString(template) {
		var lines []string
		for _, line := range strings.Split(strings.TrimRight(template, "\n"), "\n") {
			line = strings.TrimSuffix(line, "\r")
			key, _, assignment := strings.Cut(line, "=")
			if assignment {
				switch strings.TrimSpace(key) {
				case "INSTALL_PATH", "LICENSE_PATH", "COMPONENTS", "CREATE_SHORTCUT":
					continue
				case "DATABASE_MODE_PARAM":
					line = "DATABASE_MODE_PARAM=" + mode
				}
			}
			lines = append(lines, line)
		}
		return strings.Join(append(lines, "INSTALL_PATH="+r.App, "LICENSE_PATH="+r.License, "COMPONENTS=Server", "CREATE_SHORTCUT=no", ""), "\n")
	}
	return fmt.Sprintf("CHOSEN_INSTALL_SET=Custom\nCHOSEN_FEATURE_LIST=SERVER\nUSER_INSTALL_DIR=%s\nUSER_SELECTED_DATA_FOLDER=%s\n"+
		"KB_LICENSE_PATH=%s\nDB_PORT=54321\nDB_USER=system\nDB_PASS=%s\nDB_PASS2=%s\nENCODING_PARAM=UTF8\nLOCALE_PARAM=C\n"+
		"DATABASE_MODE_PARAM=%s\nCASE_SENSITIVE_PARAM=NO\nBLOCK_SIZE_PARAM=8k\nAUTHENTICATION_METHOD_PARAM=scram-sha-256\nSHORTCUT_INSTALL=N\n",
		r.App, r.Data, r.License, r.Password, r.Password, mode)
}

func DMArguments(base, password string, initialize tuner.Settings, help string) []string {
	args := []string{"PATH=" + base, "DB_NAME=DAMENG", "INSTANCE_NAME=CNDBGO_DM8", "SYSDBA_PWD=" + password, "SYSAUDITOR_PWD=" + password}
	words := strings.FieldsFunc(help, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
	})
	length := any(1)
	if v, ok := initialize["LENGTH_IN_CHAR"]; ok {
		length = v
	}
	keys := []string{"PAGE_SIZE", "EXTENT_SIZE", "LOG_SIZE", "CHARSET", "CASE_SENSITIVE", "BLANK_PAD_MODE", "PORT_NUM"}
	for _, key := range []string{"AUTO_ADJ_PARA", "AUTO_ADJ_CPUS", "AUTO_ADJ_MEM", "BUFFER"} {
		if slices.Contains(words, key) {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		if v, ok := initialize[key]; ok {
			args = append(args, fmt.Sprintf("%s=%v", key, v))
		}
	}
	if slices.Contains(words, "LENGTH_IN_CHAR") {
		args = append(args, fmt.Sprintf("LENGTH_IN_CHAR=%v", length))
	}
	return args
}

func (r *Runtime) Initialize(ctx context.Context) (Initialized, error) {
	var result Initialized
	options := r.options()
	passwordFile := filepath.Join(r.Work, "password")
	if err := r.write(passwordFile, []byte(r.Password+"\n"), 0o600); err != nil {
		return result, err
	}
	defer os.Remove(passwordFile)
	openssl := r.OpenSSL
	if openssl == nil {
		instance := bootstrap.NewOpenSSL()
		openssl = &instance
	}
	var name string
	var args []string
	switch r.DB {
	case tuner.DM8:
		name = filepath.Join(r.Bin, "dminit")
		help, _ := r.capture(ctx, name, "help")
		init := cloneSettings(r.Tuning.Initialize)
		delete(init, "BUFFER")
		for key, v := range tuner.DMAutoAdjust(r.Tuning.BudgetRAM, r.Tuning.CPU, r.Tuning.Profile == tuner.Coexist) {
			init[key] = v
		}
		args = DMArguments(r.Data, r.Password, init, string(help))
	case tuner.Kingbase:
		name = filepath.Join(r.Bin, "initdb")
		preload, err := openssl.PrepareKDF(ctx, r.App, name, options, r.Packages)
		if err != nil {
			return result, err
		}
		result.Preload = preload
		options.Env = bootstrap.Environment(options.Env, map[string]string{"LD_PRELOAD": preload})
		if regular(filepath.Join(r.Data, "kingbase.conf")) {
			return result, nil
		}
		probe := options
		probe.Log = nil
		help, _ := r.run(ctx, name, []string{"--help"}, probe)
		args = []string{"-D", r.Data, "-U", "system", "-E", "UTF8", "--locale=C", "-A", "scram-sha-256", "--pwfile=" + passwordFile}
		switch {
		case kbShortMode.Match(help):
			args = append(args, "-m", r.Tuning.Mode)
		case strings.Contains(string(help), "--dbmode"):
			args = append(args, "--dbmode="+kbModes[r.Tuning.Mode])
		case r.Tuning.Mode != "oracle":
			return result, fmt.Errorf("当前金仓 initdb 未提供设置 %s 兼容模式的选项", r.Tuning.Mode)
		}
	case tuner.Vastbase:
		if r.VastbaseSilent && regular(filepath.Join(r.Data, "postgresql.conf")) {
			return result, nil
		}
		name = filepath.Join(r.Bin, "vb_initdb")
		if err := openssl.HealBundledOpenSSLConflict(ctx, r.App, name, VendorEnvironment(r.Bin)["LD_LIBRARY_PATH"], options); err != nil {
			return result, err
		}
		return result, r.vastbaseInitialize(ctx, name, options)
	case tuner.HighGo:
		return r.highgoInitialize(ctx, openssl, options, passwordFile)
	default:
		return result, fmt.Errorf("未知数据库 %s", r.DB)
	}
	_, err := r.run(ctx, name, args, options)
	return result, err
}

func cloneSettings(src tuner.Settings) tuner.Settings {
	result := make(tuner.Settings, len(src))
	for key, value := range src {
		result[key] = value
	}
	return result
}

func (r *Runtime) write(path string, data []byte, mode os.FileMode) error {
	return WriteOwned(path, data, mode, r.Owner)
}

func WriteOwned(path string, data []byte, mode os.FileMode, owner *Owner) error {
	if err := RejectSymlinkDirs(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := RejectSymlinkDirs(filepath.Dir(path)); err != nil {
		return err
	}
	if owner == nil {
		return core.AtomicWrite(path, data, mode)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".cndbgo-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Chown(owner.UID, owner.GID), f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func RejectSymlinkDirs(dir string) error {
	for current := filepath.Clean(dir); ; current = filepath.Dir(current) {
		if info, err := os.Lstat(current); err == nil && !info.IsDir() {
			return fmt.Errorf("管理目录存在符号链接或不是目录 %s", current)
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		if current == filepath.Dir(current) {
			return nil
		}
	}
}

func Empty(dir string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("数据目录非空 %s，请指定空目录或新目录，例如挂载点下的 /mnt/nvme/kingbase", dir)
	}
	return nil
}
