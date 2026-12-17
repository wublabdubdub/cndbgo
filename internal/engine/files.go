package engine

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// CopyTree copies a media payload or preserves ownership and timestamps for a data backup.
func CopyTree(src, dst string, preserve bool) error {
	if src == "" || src == dst {
		return fmt.Errorf("复制源目录无效 %s", src)
	}
	if err := RejectSymlinkDirs(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	source, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer source.Close()
	type metadata struct {
		name string
		info fs.FileInfo
	}
	var dirs []metadata
	inodes := map[[2]uint64]string{}
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := root.Mkdir(rel, 0o700); err != nil && !os.IsExist(err) {
				return err
			}
			if info, err := root.Lstat(rel); err != nil || !info.IsDir() {
				return fmt.Errorf("复制目标不是目录 %s", rel)
			}
			dirs = append(dirs, metadata{rel, info})
			return nil
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if !preserve {
				if filepath.IsAbs(target) || !within(src, filepath.Clean(filepath.Join(filepath.Dir(path), target))) {
					return fmt.Errorf("载荷符号链接超出安装目录 %s", rel)
				}
				resolved, err := filepath.EvalSymlinks(path)
				if err == nil && !within(src, resolved) {
					return fmt.Errorf("载荷符号链接超出安装目录 %s", rel)
				}
			}
			if err := root.Symlink(target, rel); err != nil {
				return err
			}
			if stat, ok := info.Sys().(*syscall.Stat_t); ok && preserve && os.Geteuid() == 0 {
				return root.Lchown(rel, int(stat.Uid), int(stat.Gid))
			}
			return nil
		case info.Mode().IsRegular():
			if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
				key := [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}
				if previous := inodes[key]; previous != "" {
					return root.Link(previous, rel)
				}
				inodes[key] = rel
			}
			return copyFile(source, root, rel, info, preserve)
		default:
			return fmt.Errorf("复制目录包含不支持的文件类型 %s", rel)
		}
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		dir := dirs[i]
		f, err := root.Open(dir.name)
		if err != nil {
			return err
		}
		err = setMetadata(f, dir.info, preserve)
		f.Close()
		if err != nil {
			return err
		}
		if preserve {
			if err := root.Chtimes(dir.name, dir.info.ModTime(), dir.info.ModTime()); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(source, root *os.Root, rel string, info fs.FileInfo, preserve bool) error {
	in, err := source.OpenFile(rel, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return fmt.Errorf("复制期间源文件已被替换 %s", rel)
	}
	out, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = setMetadata(out, info, preserve)
	}
	closeErr := out.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if preserve {
		return root.Chtimes(rel, info.ModTime(), info.ModTime())
	}
	return nil
}

func readVendorFile(path string, limit int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("需要普通文件 %s", path)
	}
	if limit == 0 {
		return io.ReadAll(file)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("文件超过允许大小 %s", path)
	}
	return data, err
}

func setMetadata(f *os.File, info fs.FileInfo, preserve bool) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && preserve && os.Geteuid() == 0 {
		if err := f.Chown(int(stat.Uid), int(stat.Gid)); err != nil {
			return err
		}
	}
	return f.Chmod(info.Mode().Perm())
}

func ClearData(dir string) error {
	if err := RejectSymlinkDirs(dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.Contains(name, "/") {
			return fmt.Errorf("无效目录成员 %s", name)
		}
		if err := root.RemoveAll(name); err != nil {
			return err
		}
	}
	return nil
}
