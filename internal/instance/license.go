package instance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/bootstrap"
	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
	"golang.org/x/sys/unix"
)

type LicenseRequired struct{ *core.Notice }

var (
	licenseInfo        = regexp.MustCompile(`(?i)\blicen[cs]e\s+(?:info|expir(?:ation|y|ed)\s+(?:date|time))\s*:`)
	licenseError       = regexp.MustCompile(`(?i)\b(?:invalid|missing|expired|no valid)\s+(?:licen[cs]e|hg_lic|hgdb\.lic)\b|\bno\s+licen[cs]e(?:\s+file)?(?:[.!]?\s*$|\s+(?:found|available|installed|provided))|\b(?:licen[cs]e(?:\.dat)?(?:\s+file)?|hg_lic|hgdb\.lic)\s+(?:(?:is|has|was|has been)\s+)?(?:invalid|expired|missing|does not exist|not (?:found|valid|available|installed)|format error|(?:verification|validation|check) failed)\b|\b(?:failed to|could not|unable to|cannot|can't)\s+(?:find|open|load|read|verify|validate|check)\s+(?:the\s+)?(?:licen[cs]e\b|[^:\n]+?\.lic\b)|(?:授权|许可证|许可文件|license\s*文件)(?:文件|校验|验证|加载|格式)?[\s:：]*(?:已)?(?:过期|失效|无效|失败|错误|缺失|不存在|未找到)|(?:缺少|找不到|未找到)(?:有效的?)?(?:授权|许可证|许可文件|license)`)
	highgoLicenseError = regexp.MustCompile(`(?i)license status\s*:\s*(?:expired|invalid|abnormal)|授权状态[：:]\s*(?:无效|异常|过期|已过期)|licchk.*(?:failed|error)|(?:invalid|expired|abnormal)\s+license`)
	startupError       = regexp.MustCompile(`(?i)\b(?:fatal|panic|error)\s*:|\b(?:out of memory|failed at step)\b|致命错误|内存不足`)
)

func HighGoRequiresLicense(p core.Package) bool {
	return p.Engine == tuner.HighGo && (p.Format == "bin" || p.LicenseRequired || core.PackageMajor(p) == "v9.0")
}

func LicenseReady(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= 16*core.MiB && unix.Access(path, unix.R_OK) == nil
}
func LicenseBytes(path string) ([]byte, error) {
	if !LicenseReady(path) {
		return nil, fmt.Errorf("License 必须是非空、可读且不超过 16 MiB 的普通文件 %s", path)
	}
	f, err := openRegular(path, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 16*core.MiB+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > 16*core.MiB {
		return nil, fmt.Errorf("License 文件必须非空且不超过 16 MiB %s", path)
	}
	return data, nil
}
func AuthorizationFields(l Layout, db, url, filename string) []ui.Field {
	if filename == "" {
		filename = "<license.dat>"
	}
	fields := []ui.Field{}
	if url != "" {
		fields = append(fields, ui.Field{Label: "官方下载", Value: url})
	}
	trial := map[string]string{
		tuner.DM8: "达梦介质附带试用授权", tuner.Kingbase: KingbaseTrial,
		tuner.Vastbase: "试用授权以厂商介质为准", tuner.HighGo: "V4.5 安全版内置 7 天试用授权",
	}[db]
	fields = append(fields, ui.Field{Label: "试用", Value: trial})
	return append(fields, ui.Field{Label: "启用授权", Value: CommandFor(l, "license "+db+" "+filename), Command: true})
}
func MissingHighGoLicense(l Layout, prepare bool) error {
	if prepare {
		dir := filepath.Dir(l.HighGoLicense)
		if err := engine.RejectSymlinkDirs(dir); err == nil {
			_ = os.MkdirAll(dir, 0o700)
		}
	}
	return &core.Notice{Title: "需要 License", Engine: tuner.HighGo,
		Fields: []ui.Field{{Label: "说明", Value: "瀚高 V9.0.10 安装前必须先准备官方 License 文件"},
			{Label: "放置路径", Value: l.HighGoLicense},
			{Value: "也可通过 --license-file <路径> 或 --license-dir <目录> 指定"},
			{Label: "官方下载", Value: ui.HighGoLicenseURL},
			{Label: "放好后", Value: CommandFor(l, "install highgo"), Command: true},
			{Label: "免证试用", Value: CommandFor(l, "install highgo -v4.5"), Note: "内置 7 天试用", Command: true}}}
}
func InvalidHighGoLicense(path string) error {
	return &core.Notice{Title: "License 无效或已过期", Kind: "error", Engine: tuner.HighGo,
		Fields: []ui.Field{{Label: "授权文件", Value: path}, {Label: "官方下载", Value: ui.HighGoLicenseURL}}}
}
func (i *Instance) licenseRequired() error {
	port := i.Port()
	return &LicenseRequired{&core.Notice{Title: NeedLicenseText, Engine: i.DB, Port: &port, Fields: AuthorizationFields(i.Layout, i.DB, i.Record.LicenseURL, "")}}
}
func classifyStartup(text string, highgo, expected, hasLicense bool) bool {
	otherFailure := false
	for _, line := range strings.Split(text, "\n") {
		if licenseInfo.MatchString(line) {
			continue
		}
		if licenseError.MatchString(line) || highgo && highgoLicenseError.MatchString(line) {
			return true
		}
		if startupError.MatchString(line) {
			otherFailure = true
		}
	}
	return expected && !otherFailure && !hasLicense
}
func (i *Instance) startupLicenseError(ctx context.Context, offsets map[string]logOffset, journal []string) bool {
	var data strings.Builder
	if len(journal) > 0 {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, _ := bootstrap.Run(probe, "journalctl", journal, bootstrap.CommandOptions{})
		cancel()
		data.Write(out)
		data.WriteByte('\n')
	}
	for _, path := range i.startupLogPaths() {
		data.WriteString(logDelta(path, offsets))
		data.WriteByte('\n')
	}
	return classifyStartup(data.String(), i.DB == tuner.HighGo, i.Record.LicenseRequired || i.Record.VastbaseTrialLicense != "", i.HasLicense())
}

func (i *Instance) storeLicense(data []byte) error {
	license := i.License()
	if i.Record.MediaFormat == "bin" {
		dir := filepath.Dir(license)
		owner, err := i.Owner()
		if err != nil {
			return err
		}
		if err := dirOwned(dir, 0o700, owner); err != nil {
			return err
		}
	}
	return i.write(license, data, 0o600)
}
func (i *Instance) ApplyLicense(ctx context.Context, source string) error {
	if err := i.checkManagedData(); err != nil {
		return err
	}
	data, err := LicenseBytes(source)
	if err != nil {
		return err
	}
	target := i.License()
	old, err := readRegular(target)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	existed := err == nil
	config, err := readRegular(i.Config())
	if err != nil {
		return err
	}
	running := i.IsRunning(ctx)
	original := *i.Record
	if err := i.storeLicense(data); err != nil {
		return err
	}
	apply := func() error {
		if i.DB == tuner.Vastbase {
			if err := i.Configure(i.Record.Tuning); err != nil {
				return err
			}
		}
		if running {
			if err := i.reloadLicense(ctx); err != nil {
				return err
			}
		} else if err := i.Start(ctx); err != nil {
			return err
		}
		if i.DB == tuner.Vastbase && i.Record.VastbaseRemoteUser == "" {
			if err := i.SyncVastbaseRemoteLogin(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	if err := apply(); err != nil {
		var restore error
		if existed {
			restore = i.storeLicense(old)
		} else {
			restore = removeFile(target)
		}
		*i.Record = original
		return errors.Join(err, restore, i.write(i.Config(), config, 0o600), i.Save())
	}
	digest, err := core.SHA256File(target)
	if err != nil {
		return err
	}
	i.Record.LicenseSHA256, i.Record.LicensePresent = digest, true
	return i.Save()
}
func (i *Instance) reloadLicense(ctx context.Context) error {
	var err error
	if i.DB == tuner.DM8 {
		var output []byte
		output, err = i.dmSQL(ctx, "CALL SP_LOAD_LIC_INFO();")
		if err == nil {
			message := dmMessages(output)
			if dmError.MatchString(message) || !dmSuccess.MatchString(message) {
				err = fmt.Errorf("DIsql 未返回成功")
			}
		}
	} else {
		name, args := "pg_ctl", []string{"reload", "-D", i.Data()}
		switch i.DB {
		case tuner.Kingbase:
			name, args = "sys_ctl", []string{"-D", i.Data(), "reload_license", i.License()}
		case tuner.Vastbase:
			name = "vb_ctl"
		}
		_, err = i.runSQL(ctx, filepath.Join(i.Bin(), name), args, "", nil)
	}
	if err != nil {
		return fmt.Errorf("%s License 重载失败，请检查厂商服务日志与授权文件", i.DB)
	}
	if !i.IsRunning(ctx) {
		return fmt.Errorf("%s 重载后服务已停止", i.DB)
	}
	return nil
}
