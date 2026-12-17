package instance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/engine"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

func (i *Instance) ResetBackup() string { return filepath.Join(filepath.Dir(i.Base()), ".reset-"+i.DB) }

func mounted(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return false
	}
	dev, _, ok := diskIdentity(info)
	above, _, other := diskIdentity(parent)
	if ok && other && dev != above {
		return true
	}
	if runtime.GOOS == "linux" {
		data, _ := os.ReadFile("/proc/self/mountinfo")
		target := strings.NewReplacer("\\", "\\134", " ", "\\040", "\t", "\\011", "\n", "\\012").Replace(path)
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 4 && fields[4] == target {
				return true
			}
		}
	}
	return false
}

func (i *Instance) Reset(ctx context.Context) (err error) {
	if err := i.checkManagedData(); err != nil {
		return err
	}
	if err := checkDataParent(i.Layout, i.Base()); err != nil {
		return err
	}
	backup := i.ResetBackup()
	if present(backup) {
		return fmt.Errorf("上次重建留下备份 %s", backup)
	}
	mount := mounted(i.Base())
	if err := i.checkResetSpace(ctx, mount); err != nil {
		return err
	}
	original := *i.Record
	running := i.IsRunning(ctx)
	credentials, err := readRegular(i.Credentials())
	if err != nil {
		return err
	}
	roles, err := i.RoleCredentials()
	if err != nil {
		return err
	}
	password := roles[i.DatabaseUser()]
	if password == "" {
		return fmt.Errorf("缺少实例初始化凭据")
	}
	licenses := []string{i.License(), i.Record.VastbaseTrialLicense}
	i.Record.Phase = "resetting"
	if err := i.Save(); err != nil {
		return err
	}
	backedUp := false
	dataChanged := false
	committed := false
	defer func() {
		if err == nil || committed {
			return
		}
		clean := context.WithoutCancel(ctx)
		if backedUp && dataChanged {
			if stopErr := i.Stop(clean); stopErr != nil {
				err = errors.Join(err, stopErr)
				return
			}
			var restore error
			if mount {
				if restore = engine.ClearData(i.Base()); restore == nil {
					restore = engine.CopyTree(backup, i.Base(), true)
				}
			} else {
				if restore = os.RemoveAll(i.Base()); restore == nil {
					restore = os.Rename(backup, i.Base())
				}
			}
			if restore != nil {
				err = errors.Join(err, restore)
				return
			}
		}
		if backedUp && mount {
			err = errors.Join(err, os.RemoveAll(backup))
		}
		*i.Record = original
		err = errors.Join(err, writeInstanceFile(i.Credentials(), credentials, 0o600), i.Save())
		if running && !i.IsRunning(clean) {
			err = errors.Join(err, i.Start(clean))
		}
	}()
	if err := i.Stop(ctx); err != nil {
		return err
	}
	if mount {
		if err := os.Mkdir(backup, 0o700); err != nil {
			return err
		}
		if err := engine.CopyTree(i.Base(), backup, true); err != nil {
			return errors.Join(err, os.RemoveAll(backup))
		}
	} else {
		if err := os.Rename(i.Base(), backup); err != nil {
			return err
		}
		dataChanged = true
	}
	backedUp = true
	i.Record.ResetBackup = true
	if err := i.Save(); err != nil {
		return err
	}
	if mount {
		dataChanged = true
		if err := engine.ClearData(i.Base()); err != nil {
			return err
		}
	}
	if err := i.prepareData(); err != nil {
		return err
	}
	i.RestoreSELinux(ctx, "")
	work, err := os.MkdirTemp(i.Layout.Work, i.DB+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	log, err := logFile(i.Log())
	if err != nil {
		return err
	}
	defer log.Close()
	r, err := i.engineRuntime(work, log)
	if err != nil {
		return err
	}
	if r.Owner != nil {
		if err := os.Chown(work, r.Owner.UID, r.Owner.GID); err != nil {
			return err
		}
	}
	r.Password = password
	var previous []byte
	if i.Record.VastbaseSilent {
		previous, err = readRegular(filepath.Join(backup, filepath.Base(i.Config())))
		if err != nil {
			return err
		}
	}
	if err := i.initialize(ctx, r, previous); err != nil {
		return err
	}
	for _, path := range licenses {
		if path != "" && Within(i.Base(), path) {
			relative, err := filepath.Rel(i.Base(), path)
			if err != nil {
				return err
			}
			saved := filepath.Join(backup, relative)
			if file(saved) {
				bytes, err := LicenseBytes(saved)
				if err != nil {
					return err
				}
				if err := i.write(path, bytes, 0o600); err != nil {
					return err
				}
			}
		}
	}
	if i.Record.LDPreload != original.LDPreload {
		if err := i.PublishClient(nil); err != nil {
			return err
		}
		if err := i.Register(ctx); err != nil {
			return err
		}
	} else {
		i.RestoreSELinux(ctx, "")
	}
	if err := i.Start(ctx); err != nil {
		var pending *LicenseRequired
		if !errors.As(err, &pending) {
			return err
		}
	} else {
		if err := i.PrepareDM8Group(ctx); err != nil {
			return err
		}
		if err := i.EnableDM8OSAuth(ctx); err != nil {
			return err
		}
		if err := i.SyncVastbaseRemoteLogin(ctx); err != nil {
			return err
		}
	}
	if i.DB == tuner.DM8 {
		if err := i.CreateCredentials(password); err != nil {
			return err
		}
	}
	i.Record.ResetBackup = false
	if i.Record.Phase == "resetting" {
		i.Record.Phase = Ready
	}
	if err := i.Save(); err != nil {
		return err
	}
	committed = true
	if err := os.RemoveAll(backup); err != nil {
		i.Record.ResetBackup = true
		_ = i.Save()
		return fmt.Errorf("已重建实例，无法删除备份 %s：%w", backup, err)
	}
	return nil
}

func (i *Instance) ConvertToCoexist(ctx context.Context, h core.Host, log io.Writer) error {
	current := i.Record.Tuning
	if current.Profile == tuner.Coexist {
		return nil
	}
	if i.DB == tuner.DM8 || i.Record.VastbaseSilent {
		if log != nil {
			fmt.Fprintf(log, "%s 保留独占档配置，新增实例使用共存预算\n", i.DB)
		}
		return nil
	}
	mode := current.Mode
	if i.DB == tuner.HighGo {
		mode = "pg"
	}
	tuned, err := tuner.Calculate(i.DB, h.MemoryMiB, current.CPU, current.Disk, tuner.Coexist, mode, tuner.Options{
		Count: 4, Edition: current.Edition,
	})
	if err != nil {
		return err
	}
	tuned.Initialize = current.Initialize
	original, err := readRegular(i.Config())
	if err != nil {
		return err
	}
	running := i.IsRunning(ctx)
	if running {
		if err := i.Stop(ctx); err != nil {
			return err
		}
	}
	err = i.Configure(tuned)
	if err == nil && running {
		err = i.Start(ctx)
	}
	if err != nil {
		restore := i.write(i.Config(), original, 0o600)
		if restore == nil && running {
			restore = i.Start(context.WithoutCancel(ctx))
		}
		return errors.Join(err, restore)
	}
	i.Record.Tuning = tuned
	if log != nil {
		fmt.Fprintf(log, "%s 已应用四库共存档位\n", i.DB)
	}
	return i.Save()
}
