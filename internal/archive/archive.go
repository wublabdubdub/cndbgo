// Package archive extracts the database installation media supported by cndbgo.
package archive

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// Extract selects a decoder using the manifest format. An empty format uses the filename.
func Extract(format, filename, destination string) error {
	if format == "" {
		format = formatOf(filename)
	}
	switch format {
	case "iso":
		return ExtractISO(filename, destination, ISOOptions{PreferExternal: true})
	case "rpm":
		return ExtractRPM(filename, destination)
	case "deb":
		return ExtractDEB(filename, destination)
	case "bin":
		return ExtractHighGoBIN(filename, destination)
	case "zip":
		return ExtractZIP(filename, destination)
	case "tar", "tar.gz", "tgz", "tar.bz2", "tar.xz", "tar.zst":
		return ExtractTAR(filename, destination)
	default:
		return fmt.Errorf("无法识别的介质类型 %s", format)
	}
}

func formatOf(filename string) string {
	for _, format := range []string{"tar.gz", "tar.bz2", "tar.xz", "tar.zst", "tgz", "tar", "iso", "rpm", "deb", "bin", "zip"} {
		if strings.HasSuffix(strings.ToLower(filename), "."+format) {
			return format
		}
	}
	return ""
}

type directoryMode struct {
	name string
	mode os.FileMode
}

type extractor struct {
	root  *os.Root
	links map[string]string
	dirs  []directoryMode
}

func newExtractor(destination string, empty bool) (*extractor, error) {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(destination); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("解包目录无效 %s", destination)
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return nil, err
	}
	if empty {
		folder, err := root.Open(".")
		if err != nil {
			root.Close()
			return nil, err
		}
		_, err = folder.Readdirnames(1)
		folder.Close()
		if err != io.EOF {
			root.Close()
			return nil, fmt.Errorf("解包要求独立的空目录 %s", destination)
		}
	}
	return &extractor{root: root, links: make(map[string]string)}, nil
}

func relative(name string) bool {
	drive := len(name) >= 2 && name[1] == ':'
	return name != "" && !drive && !path.IsAbs(name) && !strings.ContainsAny(name, "\\\x00")
}

func memberName(name string) (string, error) {
	if !relative(name) || slices.Contains(strings.Split(name, "/"), "..") {
		return "", fmt.Errorf("归档成员超出解包目录 %q", name)
	}
	return path.Clean(name), nil
}

// resolve walks each component before interpreting "..", including through
// links that have been read from the archive and are awaiting validation.
func (e *extractor) resolve(name string) (string, error) {
	queue := strings.Split(name, "/")
	var parents []string
	for followed := 0; len(queue) > 0; {
		component := queue[0]
		queue = queue[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			if len(parents) == 0 {
				return "", fmt.Errorf("归档链接超出解包目录 %q", name)
			}
			parents = parents[:len(parents)-1]
			continue
		}
		current := strings.Join(append(parents, component), "/")
		link, planned := e.links[current]
		if !planned {
			info, err := e.root.Lstat(current)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				link, err = e.root.Readlink(current)
				if err != nil {
					return "", err
				}
			}
		}
		if link == "" {
			parents = append(parents, component)
			continue
		}
		followed++
		if followed > 40 || !relative(link) {
			return "", fmt.Errorf("归档链接超出解包目录或形成链接循环 %q", name)
		}
		queue = append(strings.Split(link, "/"), queue...)
	}
	if len(parents) == 0 {
		return ".", nil
	}
	return strings.Join(parents, "/"), nil
}

func (e *extractor) location(name string) (string, error) {
	parent, err := e.resolve(path.Dir(name))
	if err != nil {
		return "", err
	}
	return path.Join(parent, path.Base(name)), nil
}

func (e *extractor) symlink(name, target string) error {
	if name == "." || !relative(target) {
		return fmt.Errorf("归档链接超出解包目录 %q", name)
	}
	location, err := e.location(name)
	if err != nil {
		return err
	}
	if err := e.root.MkdirAll(path.Dir(location), 0o755); err != nil {
		return err
	}
	if info, err := e.root.Lstat(location); err == nil && info.IsDir() {
		return fmt.Errorf("归档链接覆盖目录 %q", name)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	e.links[location] = target
	_, err = e.resolve(location)
	return err
}

func (e *extractor) hardlink(name, target string) error {
	if name == "." || !relative(target) {
		return fmt.Errorf("归档链接超出解包目录 %q", name)
	}
	link, err := e.resolve(target)
	if err != nil {
		return err
	}
	location, err := e.location(target)
	if err != nil {
		return err
	}
	info, err := e.root.Lstat(location)
	if err != nil || !info.Mode().IsRegular() || location != link {
		return fmt.Errorf("归档硬链接缺少已展开的普通文件 %q", name)
	}
	name, err = e.location(name)
	if err != nil {
		return err
	}
	if _, exists := e.links[name]; exists {
		return fmt.Errorf("归档中存在重复路径 %q", name)
	}
	if err := e.root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	return e.root.Link(link, name)
}

func (e *extractor) directory(name string, mode os.FileMode) error {
	location, err := e.resolve(name)
	if err != nil {
		return err
	}
	if err := e.root.MkdirAll(location, 0o755); err != nil {
		return err
	}
	e.dirs = append(e.dirs, directoryMode{location, mode.Perm()})
	return nil
}

func (e *extractor) regular(name string, mode os.FileMode, replace bool, copyData func(io.Writer) error) (err error) {
	location, err := e.resolve(name)
	if err != nil {
		return err
	}
	if location == "." {
		return fmt.Errorf("归档文件不能覆盖解包目录 %q", name)
	}
	if err := e.root.MkdirAll(path.Dir(location), 0o755); err != nil {
		return err
	}
	if replace {
		if info, err := e.root.Lstat(location); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("归档文件不能覆盖 %q", name)
			}
			if err := e.root.Remove(location); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	f, err := e.root.OpenFile(location, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, f.Close())
		if err != nil {
			_ = e.root.Remove(location)
		}
	}()
	if err := copyData(f); err != nil {
		return err
	}
	return f.Chmod(mode.Perm())
}

func (e *extractor) finish() (err error) {
	for name := range e.links {
		if _, err := e.resolve(name); err != nil {
			return err
		}
	}
	links := e.links
	e.links = nil
	created := make([]string, 0, len(links))
	defer func() {
		if err != nil {
			for _, name := range created {
				err = errors.Join(err, e.root.Remove(name))
			}
		}
	}()
	for name, target := range links {
		if info, err := e.root.Lstat(name); err == nil {
			if info.IsDir() {
				return fmt.Errorf("归档链接覆盖目录 %q", name)
			}
			if err := e.root.Remove(name); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := e.root.Symlink(target, name); err != nil {
			return err
		}
		created = append(created, name)
	}
	// Consult the actual directory entries to account for case folding and
	// Unicode normalization on the extraction filesystem.
	for _, name := range created {
		if _, err := e.resolve(name); err != nil {
			return err
		}
	}
	// Directory permissions can restrict access to descendants.
	slices.SortStableFunc(e.dirs, func(a, b directoryMode) int {
		return depth(b.name) - depth(a.name)
	})
	for _, dir := range e.dirs {
		f, err := e.root.Open(dir.name)
		if err != nil {
			return err
		}
		err = errors.Join(f.Chmod(dir.mode), f.Close())
		if err != nil {
			return err
		}
	}
	return nil
}

func depth(name string) int {
	if name == "." {
		return 0
	}
	return 1 + strings.Count(name, "/")
}

type codec string

func detectCodec(header []byte) codec {
	switch {
	case bytes.HasPrefix(header, []byte{0x1f, 0x8b}):
		return "gz"
	case bytes.HasPrefix(header, []byte("BZh")):
		return "bz2"
	case bytes.HasPrefix(header, []byte("\xfd7zXZ\x00")):
		return "xz"
	case bytes.HasPrefix(header, []byte("\x28\xb5\x2f\xfd")) ||
		len(header) >= 4 && header[0]&0xf0 == 0x50 && bytes.Equal(header[1:4], []byte("\x2a\x4d\x18")):
		return "zst"
	default:
		return ""
	}
}

func decompress(source io.Reader, kind codec) (io.Reader, func(), error) {
	closeReader := func() {}
	switch kind {
	case "gz":
		r, err := gzip.NewReader(source)
		if err != nil {
			return nil, closeReader, err
		}
		return r, func() { _ = r.Close() }, nil
	case "bz2":
		return bzip2.NewReader(source), closeReader, nil
	case "xz":
		r, err := xz.NewReader(source)
		return r, closeReader, err
	case "zst":
		r, err := zstd.NewReader(source, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(128<<20))
		if err != nil {
			return nil, closeReader, err
		}
		return r, r.Close, nil
	case "":
		return source, closeReader, nil
	default:
		return nil, closeReader, fmt.Errorf("不支持的归档压缩格式 %s", kind)
	}
}

func autoDecompress(source io.Reader) (io.Reader, codec, func(), error) {
	buffered := bufio.NewReader(source)
	header, _ := buffered.Peek(6)
	kind := detectCodec(header)
	reader, closeReader, err := decompress(buffered, kind)
	return reader, kind, closeReader, err
}

func copyExact(reader io.Reader, size int64) func(io.Writer) error {
	return func(writer io.Writer) error {
		_, err := io.CopyN(writer, reader, size)
		return err
	}
}

func (e *extractor) tar(source io.Reader, preserve bool) error {
	r := tar.NewReader(source)
	for {
		h, err := r.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name, err := memberName(h.Name)
		if err != nil {
			return err
		}
		mode := os.FileMode(h.Mode).Perm()
		switch h.Typeflag {
		case tar.TypeDir:
			if !preserve {
				mode = mode&0o755 | 0o700
			}
			err = e.directory(name, mode)
		case tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse:
			if !preserve {
				mode = mode&0o755 | 0o600
			}
			err = e.regular(name, mode, true, copyExact(r, h.Size))
		case tar.TypeSymlink:
			err = e.symlink(name, h.Linkname)
		case tar.TypeLink:
			err = e.hardlink(name, h.Linkname)
		default:
			err = fmt.Errorf("归档包含不支持的文件类型 %q", name)
		}
		if err != nil {
			return err
		}
	}
}

func extractTARReader(reader io.Reader, destination string, preserve bool, kind codec) error {
	e, err := newExtractor(destination, false)
	if err != nil {
		return err
	}
	defer e.root.Close()
	if err := e.tar(reader, preserve); err != nil {
		return err
	}
	// TAR terminators can precede the integrity trailer of the compressor.
	if kind != "" {
		if _, err := io.Copy(io.Discard, reader); err != nil {
			return err
		}
	}
	return e.finish()
}

func ExtractTAR(filename, destination string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	reader, kind, closeReader, err := autoDecompress(f)
	if err != nil {
		return err
	}
	defer closeReader()
	return extractTARReader(reader, destination, false, kind)
}

// ExtractNestedTAR unwinds a known sequence of nested TAR members into destination.
// Each member is a relative path inside its containing archive.
func ExtractNestedTAR(filename, destination string, members ...string) error {
	if len(members) == 0 {
		return ExtractTAR(filename, destination)
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	work, err := os.MkdirTemp(filepath.Dir(filepath.Clean(destination)), ".cndbgo-tar-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	for i, member := range members {
		name, err := memberName(member)
		if err != nil {
			return err
		}
		layer := filepath.Join(work, fmt.Sprint(i))
		if err := ExtractTAR(filename, layer); err != nil {
			return err
		}
		filename = filepath.Join(layer, filepath.FromSlash(name))
		if info, err := os.Lstat(filename); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("嵌套归档缺少普通文件 %q", member)
		}
	}
	return ExtractTAR(filename, destination)
}

func ExtractZIP(filename, destination string) error {
	f, err := zip.OpenReader(filename)
	if err != nil {
		if f != nil {
			f.Close()
		}
		return err
	}
	defer f.Close()
	e, err := newExtractor(destination, false)
	if err != nil {
		return err
	}
	defer e.root.Close()
	for _, member := range f.File {
		name, err := memberName(member.Name)
		if err != nil {
			return err
		}
		mode := member.Mode()
		if mode.IsDir() {
			err = e.directory(name, mode.Perm()|0o700)
		} else {
			err = e.zipMember(member, name, mode)
		}
		if err != nil {
			return err
		}
	}
	return e.finish()
}

func (e *extractor) zipMember(member *zip.File, name string, mode os.FileMode) error {
	r, err := member.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	if mode&os.ModeSymlink != 0 {
		link, err := io.ReadAll(io.LimitReader(r, 4097))
		if err != nil {
			return err
		}
		if len(link) > 4096 {
			return fmt.Errorf("ZIP 链接目标过长 %q", name)
		}
		return e.symlink(name, string(link))
	}
	if !mode.IsRegular() {
		return fmt.Errorf("ZIP 包含不支持的文件类型 %q", name)
	}
	return e.regular(name, mode.Perm()&0o755|0o600, true, func(w io.Writer) error {
		_, err := io.Copy(w, r)
		return err
	})
}
