package instance

import (
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/wublabdubdub/cndbgo/internal/core"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

const (
	vendorMediaMin = 64 * core.MiB
	diskHeadroom   = 256 * core.MiB
)

type InstallSpaceRequest struct {
	DB, DataDir, Format, MediaPath string
	Size, CacheBytes               int64
	Tuning                         tuner.Result
}

type diskSpaceProbe func(path string) (device uint64, available int64, err error)
type diskSpaceKey struct{}

// WithDiskSpaceProbe supplies filesystem readings for controlled install and reset calls.
func WithDiskSpaceProbe(ctx context.Context, probe func(string) (uint64, int64, error)) context.Context {
	return context.WithValue(ctx, diskSpaceKey{}, diskSpaceProbe(probe))
}

func existingSpacePath(path string) (string, os.FileInfo, error) {
	for path = filepath.Clean(path); ; path = filepath.Dir(path) {
		info, err := os.Stat(path)
		if err == nil {
			return path, info, nil
		}
		if !os.IsNotExist(err) || filepath.Dir(path) == path {
			return "", nil, err
		}
	}
}

func filesystemSpace(path string) (uint64, int64, error) {
	ancestor, info, err := existingSpacePath(path)
	if err != nil {
		return 0, 0, err
	}
	dev, _, ok := diskIdentity(info)
	if !ok {
		return 0, 0, fmt.Errorf("无法识别文件系统设备 %s", ancestor)
	}
	available, err := availableBytes(ancestor)
	return dev, available, err
}

func addSpace(a, b int64) int64 {
	return a + min(b, math.MaxInt64-a)
}

func scaledSpace(size, numerator, denominator int64) int64 {
	whole := size / denominator
	if whole > math.MaxInt64/numerator {
		return math.MaxInt64
	}
	return addSpace(whole*numerator, size%denominator*numerator/denominator)
}

func dm8DataBytes(t tuner.Result) (int64, error) {
	raw, ok := t.Initialize["LOG_SIZE"]
	if !ok {
		return 0, nil
	}
	var logMB int64
	if _, err := fmt.Sscan(fmt.Sprint(raw), &logMB); err != nil || logMB < 0 || logMB > 1<<40 {
		return 0, fmt.Errorf("达梦日志大小无效 %v", raw)
	}
	return dm8LogBytes(logMB), nil
}

func dm8LogBytes(logMB int64) int64 { return (2*logMB + 512) * core.MiB }

func initDataBytes(db string, size int64, prodFloor bool, t tuner.Result) (int64, error) {
	if db == tuner.DM8 {
		return dm8DataBytes(t)
	}
	if prodFloor {
		minimum := int64(512 * core.MiB)
		if db == tuner.Vastbase {
			minimum = 768 * core.MiB
		}
		return max(size, minimum), nil
	}
	return size, nil
}

func installPayloadBytes(db, format string, size int64, prodFloor bool) (work, app int64) {
	var workFloor, appFloor int64
	switch {
	case db == tuner.DM8:
		work, app = scaledSpace(size, 11, 10), scaledSpace(size, 2, 1)
		workFloor, appFloor = 900, 1600
	case db == tuner.Kingbase && format == "iso":
		work, app = scaledSpace(size, 11, 10), scaledSpace(size, 3, 2)
		workFloor, appFloor = 1200, 1800
	case db == tuner.Kingbase:
		work, app = scaledSpace(size, 3, 1), scaledSpace(size, 3, 1)
		workFloor, appFloor = 750, 768
	case db == tuner.Vastbase:
		work, app = scaledSpace(size, 9, 2), scaledSpace(size, 5, 1)
		workFloor, appFloor = 1100, 1280
	case db == tuner.HighGo && format == "bin":
		work, app = scaledSpace(size, 2, 1), scaledSpace(size, 2, 1)
		workFloor, appFloor = 1200, 1300
	case db == tuner.HighGo:
		work, app = scaledSpace(size, 3, 1), scaledSpace(size, 3, 1)
		workFloor, appFloor = 450, 512
	}
	if prodFloor {
		work, app = max(work, workFloor*core.MiB), max(app, appFloor*core.MiB)
	}
	return work, app
}

type diskUse uint8

const (
	useCache diskUse = 1 << iota
	useWork
	useApp
	useData
	useRedo
	useBackup
)

type partitionSpace struct {
	path, dataPath                       string
	available, persistent, peak, reserve int64
	uses                                 diskUse
	canPurge                             bool
}

func (p *partitionSpace) record(path string, use diskUse, prodFloor bool) {
	if p.path == "" {
		p.path = path
	}
	if use&useData != 0 && p.dataPath == "" {
		p.dataPath = path
	}
	p.uses |= use
	if prodFloor {
		p.reserve = diskHeadroom
	}
}

func (p *partitionSpace) addPermanent(bytes int64) {
	p.persistent = addSpace(p.persistent, bytes)
	p.peak = max(p.peak, p.persistent)
}

func (p *partitionSpace) shortage(l Layout, reset bool) error {
	required := addSpace(p.peak, p.reserve)
	if p.available >= required {
		return nil
	}
	var purposes []string
	for _, use := range []struct {
		flag diskUse
		name string
	}{{useCache, "介质缓存"}, {useWork, "临时解包"}, {useApp, "程序目录"}, {useData, "数据库数据"},
		{useRedo, "重做日志"}, {useBackup, "挂载点数据备份"}} {
		if p.uses&use.flag != 0 {
			purposes = append(purposes, use.name)
		}
	}
	if p.reserve != 0 {
		purposes = append(purposes, "256 MiB 安全余量")
	}
	location := p.path + " 所在分区"
	suggestion := fmt.Sprintf("请清理磁盘空间，或为 %s 挂载空间更充足的分区。", p.path)
	switch {
	case p.dataPath != "":
		if p.dataPath == p.path {
			location = "数据目录 " + location
		} else {
			location += "（含数据目录 " + p.dataPath + "）"
		}
		suggestion = "请清理磁盘空间，或使用 -d <其他大分区目录> 将数据目录放到空间充足的磁盘。"
		if reset {
			suggestion = "请清理数据盘空间。重新安装时可使用 -d <其他大分区目录> 指定数据盘。"
		}
	case p.canPurge || p.uses&useCache != 0:
		suggestion += fmt.Sprintf("可执行 %s 卸载选定实例并清理介质缓存。", CommandFor(l, "uninstall <引擎|all> --purge"))
	}
	short := required - p.available
	missing := ui.FormatSize(&short)
	if short < core.MiB {
		missing = fmt.Sprintf("%d 字节", short)
	}
	const gib = 1024 * core.MiB
	return fmt.Errorf("%s空间不足。当前剩余 %.1f GiB，预计峰值至少需要 %.1f GiB（含%s），还差 %s。%s",
		location, float64(p.available)/gib, float64(required)/gib, strings.Join(purposes, "、"), missing, suggestion)
}

type spaceBudget struct {
	probe diskSpaceProbe
	byDev map[uint64]*partitionSpace
	order []*partitionSpace
}

func newSpaceBudget(ctx context.Context) *spaceBudget {
	probe, _ := ctx.Value(diskSpaceKey{}).(diskSpaceProbe)
	if probe == nil {
		probe = filesystemSpace
	}
	return &spaceBudget{probe: probe, byDev: make(map[uint64]*partitionSpace)}
}

func (b *spaceBudget) partition(path string) (*partitionSpace, error) {
	dev, available, err := b.probe(path)
	if err != nil {
		return nil, fmt.Errorf("无法读取 %s 所在分区的剩余空间：%w", path, err)
	}
	available = max(available, 0)
	if existing := b.byDev[dev]; existing != nil {
		existing.available = min(existing.available, available)
		return existing, nil
	}
	p := &partitionSpace{available: available}
	b.byDev[dev] = p
	b.order = append(b.order, p)
	return p, nil
}

// CheckInstallSpace includes all media caches before measuring each sequential install stage.
func CheckInstallSpace(ctx context.Context, l Layout, requests []InstallSpaceRequest) error {
	if len(requests) == 0 {
		return nil
	}
	budget := newSpaceBudget(ctx)
	opt, err := budget.partition(l.Opt)
	if err != nil {
		return err
	}
	opt.path = l.Opt
	cache, err := budget.partition(l.Cache)
	if err != nil {
		return err
	}
	cache.canPurge = true
	work, err := budget.partition(l.Work)
	if err != nil {
		return err
	}
	type stage struct {
		app, data                      *partitionSpace
		workBytes, appBytes, dataBytes int64
	}
	stages := make([]stage, 0, len(requests))
	countedMedia := make(map[string]bool)
	for _, req := range requests {
		i := New(l, req.DB, &Record{DataDir: req.DataDir})
		media, err := budget.partition(req.MediaPath)
		if err != nil {
			return err
		}
		app, err := budget.partition(i.App())
		if err != nil {
			return err
		}
		data, err := budget.partition(i.Data())
		if err != nil {
			return err
		}
		prodFloor := l.Production() && req.Size >= vendorMediaMin
		workBytes, appBytes := installPayloadBytes(req.DB, req.Format, req.Size, prodFloor)
		dataBytes, err := initDataBytes(req.DB, req.Size, prodFloor, req.Tuning)
		if err != nil {
			return err
		}
		if req.CacheBytes > 0 || Within(l.Cache, req.MediaPath) {
			path := filepath.Dir(req.MediaPath)
			if media == cache {
				path = l.Cache
			}
			media.record(path, useCache, prodFloor)
			if !countedMedia[req.MediaPath] {
				media.addPermanent(req.CacheBytes)
				countedMedia[req.MediaPath] = true
			}
		}
		if media != work {
			workBytes = addSpace(workBytes, req.Size)
		}
		work.record(l.Work, useWork, prodFloor)
		app.record(i.App(), useApp, prodFloor)
		dataUse := useData
		if req.DB == tuner.DM8 {
			dataUse |= useRedo
		}
		data.record(i.Data(), dataUse, prodFloor)
		stages = append(stages, stage{app, data, workBytes, appBytes, dataBytes})
	}
	for _, s := range stages {
		s.app.addPermanent(s.appBytes)
		s.data.addPermanent(s.dataBytes)
		work.peak = max(work.peak, addSpace(work.persistent, s.workBytes))
	}
	for _, p := range budget.order {
		if err := p.shortage(l, false); err != nil {
			return err
		}
	}
	return nil
}

func CheckDM8InitSpace(data string, t tuner.Result) error {
	required, err := dm8DataBytes(t)
	if err != nil || required == 0 {
		return err
	}
	return checkDataSpace(data, required, availableBytes)
}

func checkDataSpace(data string, required int64, free func(string) (int64, error)) error {
	path, _, err := existingSpacePath(data)
	if err != nil {
		return err
	}
	available, err := free(path)
	if err != nil {
		return err
	}
	p := partitionSpace{available: max(available, 0), peak: required}
	p.record(data, useData|useRedo, false)
	return p.shortage(Layout{}, false)
}

func (i *Instance) resetMediaSize() int64 {
	if i.Record.MediaSize > 0 {
		return i.Record.MediaSize
	}
	if i.Record.Media == "" {
		return 0
	}
	digest := i.Record.MediaSHA256
	if media, err := core.RelativePath(i.Record.Media); err == nil && cacheDigest.MatchString(digest) {
		path := filepath.Join(i.Layout.Cache, digest, filepath.Base(media))
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return info.Size()
		}
	}
	sizeIn := func(m *core.Manifest) int64 {
		if m != nil {
			for _, p := range m.Packages {
				if p.Path == i.Record.Media && p.Published() && (digest == "" || digest == *p.SHA256) {
					return *p.Size
				}
			}
		}
		return 0
	}
	local, _, _ := core.LoadManifestCache(i.Layout.ManifestCache(), "")
	if size := sizeIn(local); size > 0 {
		return size
	}
	bundled, _ := core.BundledManifest()
	return sizeIn(bundled)
}

func resetBackupBytes(root string) (int64, error) {
	var bytes int64
	seen := make(map[[2]uint64]bool)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if device, inode, ok := diskIdentity(info); ok {
			id := [2]uint64{device, inode}
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		// CopyTree reads logical file contents, including sparse regions.
		bytes = addSpace(bytes, info.Size())
		return nil
	})
	return bytes, err
}

func (i *Instance) checkResetSpace(ctx context.Context, mount bool) error {
	size := i.resetMediaSize()
	// Legacy production records without a known media size still need the vendor minimum.
	prodFloor := i.Layout.Production() && (size == 0 || size >= vendorMediaMin)
	required, err := initDataBytes(i.DB, size, prodFloor, i.Record.Tuning)
	if err != nil {
		return err
	}
	budget := newSpaceBudget(ctx)
	data, err := budget.partition(i.Data())
	if err != nil {
		return err
	}
	use := useData
	if i.DB == tuner.DM8 {
		use |= useRedo
	}
	data.record(i.Data(), use, prodFloor)
	data.addPermanent(required)
	if mount {
		path := i.ResetBackup()
		backup, err := budget.partition(path)
		if err != nil {
			return err
		}
		bytes, err := resetBackupBytes(i.Base())
		if err != nil {
			return fmt.Errorf("无法估算 %s 的重建备份空间：%w", i.Base(), err)
		}
		backup.record(path, useBackup, prodFloor)
		backup.addPermanent(bytes)
	}
	for _, p := range budget.order {
		if err := p.shortage(i.Layout, true); err != nil {
			return err
		}
	}
	return nil
}
