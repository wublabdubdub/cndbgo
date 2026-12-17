package cli

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/instance"
	"github.com/wublabdubdub/cndbgo/internal/offline"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

func (a application) bundle(ctx context.Context) error {
	var result offline.Summary
	var err error
	var title, filename string
	switch a.args.Action {
	case "create":
		title, filename = "离线包已创建", a.args.Value("output")
		result, err = offline.Create(ctx, offline.CreateOptions{Output: filename, Arch: a.args.Value("arch"),
			OS: a.args.Value("os"), Version: a.args.Value("version"), Mode: a.args.Value("mode"), Edition: a.args.Value("edition"),
			DBs: a.args.Targets, Mirror: a.mirror(), LocalDir: a.local(), CacheDir: a.layout.Cache,
			WithOSPkgs: a.args.Has("with-os-pkgs"), OSPkgsDir: a.args.Value("os-pkgs-dir"),
			Download: core.DownloadOptions{Terminal: a.out}})
	case "verify":
		title, filename = "离线包校验通过", a.args.Targets[0]
		result, err = offline.Verify(ctx, filename)
	}
	if err != nil {
		return err
	}
	a.printBundle(title, filename, result)
	return nil
}

func (a application) printBundle(title, filename string, result offline.Summary) {
	a.out.Write(a.out.Notice("success", title, []ui.Field{
		{Label: "路径", Value: filename},
		{Label: "架构", Value: result.Arch},
		{Label: "目标系统", Value: result.TargetOS},
		{Label: "数据库", Value: strings.Join(result.DBs, "、")},
		{Label: "文件", Value: fmt.Sprintf("%d 个 · %s", len(result.Files), ui.FormatSize(&result.Size))},
		{Label: "系统依赖", Value: fmt.Sprintf("%d 个软件包", result.OSPackages)},
	}, "", nil))
}

func (a application) serve(ctx context.Context) error {
	dir := a.args.Value("dir")
	repo, err := offline.OpenRepository(dir)
	if err != nil {
		return err
	}
	defer repo.Close()
	bundle, err := repo.Summary(ctx)
	if err != nil {
		return err
	}
	if bundle != nil {
		a.printBundle("离线包校验通过", dir, *bundle)
	}
	listen := a.args.Value("listen")
	if listen == "" {
		listen = "0.0.0.0:8086"
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("无法监听 %s：%w", listen, err)
	}
	defer listener.Close()
	advertise, err := offline.Advertise(listen, listener.Addr().String(), a.args.Value("advertise"))
	if err != nil {
		return err
	}
	handler, err := repo.Handler(advertise)
	if err != nil {
		return err
	}
	db := "dm8"
	var flags string
	if bundle != nil {
		db = bundle.DBs[0]
		major, mode := core.PublishedDefaults(repo.Manifest(), db, bundle.Arch)
		defaultMajor, _ := core.RequestedMajor(db, "", "")
		defaultMode, _ := tuner.CompatibilityMode(db, "")
		if major != "" && major != defaultMajor {
			flags += " --version " + instance.ShellQuote(major)
		}
		if mode != "" && mode != defaultMode {
			flags += " --mode " + instance.ShellQuote(mode)
		}
	} else if len(repo.Manifest().Packages) > 0 {
		db = repo.Manifest().Packages[0].Engine
	}
	a.out.Write(a.out.Notice("success", "局域网离线分发站已启动", []ui.Field{
		{Label: "目录", Value: dir}, {Label: "监听", Value: listener.Addr().String()}, {Label: "分发源", Value: advertise},
		{Label: "安装 CLI", Value: "curl -fsSL " + instance.ShellQuote(advertise+"/get") + " | bash -s cli", Command: true},
		{Label: "安装数据库", Value: "cndbgo install " + db + " --mirror " + instance.ShellQuote(advertise) + flags, Command: true},
	}, "", nil))
	return offline.Serve(ctx, listener, handler)
}

func (a application) installCLI(ctx context.Context, host core.Host) error {
	local := a.local()
	manifest, err := core.ManifestFrom(ctx, core.ManifestOptions{LocalDir: local})
	if err != nil {
		return err
	}
	source, digest, err := offline.VerifyBinary(ctx, local, host.Arch)
	if err != nil {
		return err
	}
	if a.args.Has("dry-run") {
		a.out.Write(a.out.Heading("cndbgo install", "离线 CLI 安装计划 · 仅预览"))
		return nil
	}
	entry, err := instance.PublishCLI(ctx, a.layout, source, digest, local, manifest)
	if err != nil {
		return err
	}
	a.args.options["entry"] = entry
	a.welcome(host)
	return nil
}
