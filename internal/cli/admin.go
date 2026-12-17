package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/instance"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

func (a application) status(ctx context.Context, licenses map[string]string) error {
	l := a.layout
	running := 0
	var cards, uninstalled, profiles []string
	for _, db := range tuner.Engines {
		record, err := l.Read(db)
		if err != nil {
			return err
		}
		name, port := tuner.Names[db], tuner.Ports[db]
		if record == nil {
			note := ""
			if db == tuner.HighGo && !instance.LicenseReady(l.HighGoLicense) {
				note = "需 License"
			}
			uninstalled = append(uninstalled, a.out.Uninstalled(db, name, port, instance.CommandFor(l, "install "+db), note))
			continue
		}
		i := instance.New(l, db, record)
		state := i.State(ctx)
		if state == "运行中" {
			running++
		}
		if p := record.Tuning.Profile; p != "" && !slices.Contains(profiles, p) {
			profiles = append(profiles, p)
		}
		fields := []ui.Field{{Label: "数据目录", Value: i.Data()}}
		if record.Bin != "" && state != "安装未完成" {
			url := record.LicenseURL
			if url == "" {
				url = licenses[db]
			}
			fields = i.AccessFields(state, url, false)
		}
		cards = append(cards, a.out.Card(db, name, port, state, fields))
	}
	heading := fmt.Sprintf("%d/%d 运行中", running, len(tuner.Engines))
	if len(profiles) > 0 {
		slices.Sort(profiles)
		heading += " · " + strings.Join(profiles, " / ") + " 档位"
	}
	if !l.Production() {
		heading += " · 当前用户"
	}
	blocks := append([]string{a.out.Heading("cndbgo status", heading)}, cards...)
	if len(uninstalled) > 0 {
		blocks = append(blocks, strings.Join(uninstalled, "\n"))
	}
	a.out.Write(strings.Join(blocks, "\n\n"))
	return nil
}
func (a application) admin(ctx context.Context, licenses map[string]string) error {
	dbs := a.args.Engines()
	l := a.layout
	if a.args.Command == "license" && !instance.LicenseReady(a.args.LicenseArgument) {
		db := dbs[0]
		port := tuner.Ports[db]
		url := licenses[db]
		if r, err := l.Read(db); err == nil && r != nil && r.LicenseURL != "" {
			url = r.LicenseURL
		}
		fields := instance.AuthorizationFields(l, db, url, "")
		if a.args.LicenseArgument != "" {
			fields = append([]ui.Field{{Label: "文件不可用", Value: a.args.LicenseArgument}}, fields...)
		}
		return &core.Notice{Title: "请提供 License 文件", Fields: fields, Engine: db, Port: &port}
	}
	return l.Transaction(ctx, true, func() error {
		for _, db := range dbs {
			r, err := l.Read(db)
			if err != nil {
				return err
			}
			port := tuner.Ports[db]
			if r == nil {
				if len(dbs) > 1 {
					a.out.Write(a.out.Notice("skip", "未安装，已跳过", nil, db, &port))
					continue
				}
				return &core.Notice{Title: "未安装", Engine: db, Port: &port,
					Fields: []ui.Field{{Label: "安装", Value: instance.CommandFor(l, "install "+db), Command: true}}}
			}
			if r.Phase != instance.Ready && r.Phase != instance.NeedLicense {
				return fmt.Errorf("%s 的安装或重建未完成，请检查状态目录和数据目录", db)
			}
			i := instance.New(l, db, r)
			kind, title := "success", ""
			var fields []ui.Field
			switch a.args.Command {
			case "license":
				err = i.ApplyLicense(ctx, a.args.LicenseArgument)
				title = "已替换 License"
				fields = []ui.Field{{Label: "数据目录", Value: i.Data()}, {Label: "实例状态", Value: i.State(ctx)}}
			case "reset":
				err = i.Reset(ctx)
				title = "已重新初始化"
				fields = []ui.Field{{Label: "数据目录", Value: i.Data()}, {Label: "凭据", Value: i.Credentials()}}
				if r.Phase == instance.NeedLicense {
					fields = append(fields, instance.AuthorizationFields(l, db, r.LicenseURL, "")...)
				} else {
					fields = append(fields, i.LoginFields(false)...)
				}
			case "start":
				err = i.Start(ctx)
				kind, title = "running", "已启动"
			case "stop":
				err = i.Stop(ctx)
				kind, title = "stopped", "已停止"
			case "restart":
				err = i.Restart(ctx)
				kind, title = "running", "已重启"
			}
			if err != nil {
				return err
			}
			a.out.Write(a.out.Notice(kind, title, fields, db, &port))
		}
		return nil
	})
}
func (a application) uninstall(ctx context.Context) error {
	l := a.layout
	a.out.Write(a.out.Heading("cndbgo uninstall", "卸载实例与清理"))
	return l.Transaction(ctx, false, func() error {
		records, err := l.Records()
		if err != nil {
			return err
		}
		var actions []string
		report := func(s string) { actions = append(actions, s) }
		fields := func() []ui.Field { return []ui.Field{{Label: "清理", Value: strings.Join(actions, "\n")}} }
		for _, db := range a.args.Engines() {
			actions = nil
			removed, err := instance.Uninstall(ctx, l, db, report)
			if err != nil {
				if len(actions) > 0 {
					a.out.Write("\n" + a.out.Notice("progress", "已完成的清理步骤", fields(), db, nil))
				}
				return err
			}
			if removed {
				a.out.Write("\n" + a.out.Notice("success", "已彻底卸载", fields(), db, nil))
			} else {
				a.out.Write("\n" + a.out.Notice("skip", "未安装，无需卸载", nil, db, nil))
			}
		}
		actions = nil
		empty, err := instance.CleanupShared(ctx, l, report)
		if len(actions) > 0 {
			a.out.Write("\n" + a.out.Notice("success", "已清理共享配置", fields(), "", nil))
		}
		if err != nil {
			return err
		}
		target := a.args.Targets[0]
		if a.args.Has("purge") {
			actions = nil
			var db string
			var packages []core.Package
			if !empty && target != "all" {
				db = target
				manifest, err := core.BundledManifest()
				if err != nil {
					return err
				}
				packages = manifest.Packages
			}
			if err := instance.PurgeCache(l, db, packages, records, report); err != nil {
				return err
			}
			if len(actions) > 0 {
				a.out.Write("\n" + a.out.Notice("success", "已清理安装包缓存", fields(), "", nil))
			} else {
				a.out.Write("\n" + a.out.Notice("skip", "没有可清理的安装包缓存", nil, "", nil))
			}
		} else if entries, err := os.ReadDir(l.Cache); err == nil && len(entries) > 0 {
			a.out.Write("\n" + a.out.Notice("skip", "已保留安装包缓存", []ui.Field{{Label: "目录", Value: l.Cache},
				{Label: "清理缓存", Value: instance.CommandFor(l, "uninstall "+target+" --purge"), Command: true}}, "", nil))
		}
		return nil
	})
}
