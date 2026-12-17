package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/unix"
)

const isoSector = 2048

var isoVersion = regexp.MustCompile(`\.?;[0-9]+$`)

type ISOOptions struct {
	PreferExternal bool
	// Entry is the expected installer basename, compared case-insensitively.
	Entry string
}

func bothEndian(data []byte, offset, size int) (int64, error) {
	if offset+2*size > len(data) {
		return 0, fmt.Errorf("ISO 双字节序字段不完整")
	}
	little, big := data[offset:offset+size], data[offset+size:offset+2*size]
	for i, b := range little {
		if b != big[size-i-1] {
			return 0, fmt.Errorf("ISO 双字节序字段的两份数值不一致")
		}
	}
	if size == 2 {
		return int64(binary.LittleEndian.Uint16(little)), nil
	}
	return int64(binary.LittleEndian.Uint32(little)), nil
}

type isoRecord struct {
	block, size      int64
	flags, unit, gap byte
	id, systemUse    []byte
}

func parseISORecord(data []byte) (isoRecord, error) {
	if len(data) < 34 || int(data[0]) != len(data) || data[32] == 0 || int(data[32]) > len(data)-33 {
		return isoRecord{}, fmt.Errorf("ISO 目录记录长度无效")
	}
	block, err := bothEndian(data, 2, 4)
	if err != nil {
		return isoRecord{}, err
	}
	size, err := bothEndian(data, 10, 4)
	if err != nil {
		return isoRecord{}, err
	}
	end := 33 + int(data[32])
	return isoRecord{block + int64(data[1]), size, data[25], data[26], data[27],
		data[33:end], data[min(end+end%2, len(data)):]}, nil
}

func (r isoRecord) directory() bool { return r.flags&2 != 0 }

type isoImage struct {
	source          io.ReaderAt
	size, blockSize int64
	useSUSP, joliet bool
	skip            int
}

func (im *isoImage) read(offset, length int64) ([]byte, error) {
	if offset < 0 || length < 0 || offset > im.size || length > im.size-offset {
		return nil, fmt.Errorf("ISO 卷内位置超出镜像范围")
	}
	data := make([]byte, length)
	_, err := im.source.ReadAt(data, offset)
	return data, err
}

func (im *isoImage) root(descriptor []byte) (isoRecord, error) {
	blockSize, err := bothEndian(descriptor, 128, 2)
	if err != nil {
		return isoRecord{}, err
	}
	if blockSize != 512 && blockSize != 1024 && blockSize != 2048 {
		return isoRecord{}, fmt.Errorf("ISO 9660 逻辑块大小无效")
	}
	im.blockSize = blockSize
	return parseISORecord(descriptor[156 : 156+int(descriptor[156])])
}

func (im *isoImage) volume() (isoRecord, error) {
	var primary, joliet []byte
	for index := int64(16); index < min(16+256, im.size/isoSector); index++ {
		data, err := im.read(index*isoSector, isoSector)
		if err != nil {
			return isoRecord{}, err
		}
		if string(data[1:7]) != "CD001\x01" {
			return isoRecord{}, fmt.Errorf("未找到有效的 ISO 9660 卷描述符")
		}
		switch data[0] {
		case 1:
			if primary == nil {
				primary = data
			}
		case 2:
			if slices.Contains([]string{"%/@", "%/C", "%/E"}, string(data[88:91])) &&
				(joliet == nil || data[90] > joliet[90]) {
				joliet = data
			}
		case 255:
			if primary == nil {
				return isoRecord{}, fmt.Errorf("镜像缺少 ISO 主卷描述符")
			}
			root, err := im.root(primary)
			if err != nil {
				return isoRecord{}, err
			}
			records := im.records(root)
			first, err := records.next()
			if err != nil || !bytes.Equal(first.id, []byte{0}) {
				return isoRecord{}, fmt.Errorf("ISO 根目录缺少当前目录记录")
			}
			sp := []byte("SP\x07\x01\xbe\xef")
			if off := bytes.Index(first.systemUse, sp); off >= 0 && off+len(sp) < len(first.systemUse) {
				im.useSUSP, im.skip = true, int(first.systemUse[off+len(sp)])
			} else if joliet != nil {
				im.joliet = true
				return im.root(joliet)
			}
			return root, nil
		}
	}
	return isoRecord{}, fmt.Errorf("镜像缺少 ISO 卷描述符终止记录")
}

type isoDirectory struct {
	image     *isoImage
	record    isoRecord
	nextBlock int64
	buffer    []byte
}

func (im *isoImage) records(record isoRecord) *isoDirectory {
	return &isoDirectory{image: im, record: record}
}

func (d *isoDirectory) next() (isoRecord, error) {
	r, im := d.record, d.image
	if !r.directory() || r.unit != 0 || r.gap != 0 || r.size == 0 {
		return isoRecord{}, fmt.Errorf("ISO 目录记录的类型或数据范围无效")
	}
	for len(d.buffer) == 0 || d.buffer[0] == 0 {
		if d.nextBlock >= r.size {
			return isoRecord{}, io.EOF
		}
		block, err := im.read(r.block*im.blockSize+d.nextBlock, min(im.blockSize, r.size-d.nextBlock))
		if err != nil {
			return isoRecord{}, err
		}
		d.buffer = block
		d.nextBlock += im.blockSize
	}
	length := int(d.buffer[0])
	if length > len(d.buffer) {
		return isoRecord{}, fmt.Errorf("ISO 目录记录跨越了逻辑块边界")
	}
	record, err := parseISORecord(d.buffer[:length])
	d.buffer = d.buffer[length:]
	return record, err
}

type suspField struct {
	tag  string
	data []byte
}

func (im *isoImage) susp(record isoRecord) ([]suspField, error) {
	if !im.useSUSP || len(record.systemUse) <= im.skip {
		return nil, nil
	}
	var fields []suspField
	pending := [][]byte{record.systemUse[im.skip:]}
	seen := make(map[[2]int64]bool)
	for len(pending) > 0 {
		area := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for len(area) >= 4 {
			length := int(area[2])
			if length == 0 && len(bytes.Trim(area, "\x00")) == 0 {
				break
			}
			if length < 4 || length > len(area) {
				return nil, fmt.Errorf("ISO SUSP 扩展字段长度无效")
			}
			tag, version, data := string(area[:2]), area[3], area[4:length]
			area = area[length:]
			if version != 1 {
				continue
			}
			if tag == "ST" {
				break
			}
			if tag != "CE" {
				fields = append(fields, suspField{tag, data})
				continue
			}
			block, errBlock := bothEndian(data, 0, 4)
			offset, errOffset := bothEndian(data, 8, 4)
			count, errCount := bothEndian(data, 16, 4)
			location := [2]int64{block*im.blockSize + offset, count}
			if errBlock != nil || errOffset != nil || errCount != nil || seen[location] ||
				len(seen) >= 64 || offset >= im.blockSize || count < 1 || count > 1024*1024 {
				return nil, fmt.Errorf("ISO SUSP 延续区范围无效或形成循环")
			}
			continuation, err := im.read(location[0], count)
			if err != nil {
				return nil, err
			}
			seen[location] = true
			pending = append(pending, area, continuation)
			break
		}
	}
	return fields, nil
}

func (im *isoImage) name(record isoRecord, fields []suspField) (string, error) {
	var name strings.Builder
	found := false
	for _, field := range fields {
		if field.tag != "NM" {
			continue
		}
		if len(field.data) == 0 || field.data[0]&^1 != 0 {
			return "", fmt.Errorf("Rock Ridge 文件名标记无效")
		}
		found = true
		name.Write(field.data[1:])
		if field.data[0]&1 == 0 {
			break
		}
	}
	value := name.String()
	if !found {
		if im.joliet {
			if len(record.id)%2 != 0 {
				return "", fmt.Errorf("Joliet 文件名长度无效")
			}
			chars := make([]uint16, len(record.id)/2)
			for i := range chars {
				chars[i] = binary.BigEndian.Uint16(record.id[i*2:])
			}
			for i := 0; i < len(chars); i++ {
				if utf16.IsSurrogate(rune(chars[i])) {
					if i+1 == len(chars) || utf16.DecodeRune(rune(chars[i]), rune(chars[i+1])) == '\ufffd' {
						return "", fmt.Errorf("Joliet 文件名编码无效")
					}
					i++
				}
			}
			value = string(utf16.Decode(chars))
		} else {
			for _, b := range record.id {
				if b > 127 {
					return "", fmt.Errorf("ISO 9660 文件名包含非 ASCII 字符")
				}
			}
			value = string(record.id)
		}
		value = isoVersion.ReplaceAllString(value, "")
	}
	if value == "." || value == ".." || !relative(value) || strings.Contains(value, "/") {
		return "", fmt.Errorf("ISO 镜像中包含无效文件名 %q", value)
	}
	return value, nil
}

func isoLink(fields []suspField) (string, error) {
	var components []string
	var part strings.Builder
	for _, field := range fields {
		if field.tag != "SL" {
			continue
		}
		if len(field.data) == 0 {
			return "", fmt.Errorf("Rock Ridge 符号链接字段为空")
		}
		for data := field.data[1:]; len(data) > 0; {
			if len(data) < 2 || int(data[1])+2 > len(data) {
				return "", fmt.Errorf("Rock Ridge 符号链接组件不完整")
			}
			flags, count := data[0], int(data[1])
			value := string(data[2 : 2+count])
			data = data[2+count:]
			switch {
			case flags == 2 && count == 0 && part.Len() == 0:
				components = append(components, ".")
			case flags == 4 && count == 0 && part.Len() == 0:
				components = append(components, "..")
			case flags <= 1 && relative(value) && !strings.Contains(value, "/"):
				part.WriteString(value)
				if flags == 0 {
					components = append(components, part.String())
					part.Reset()
				}
			default:
				return "", fmt.Errorf("Rock Ridge 链接指向绝对路径或使用了无效组件")
			}
		}
	}
	if part.Len() != 0 || len(components) == 0 {
		return "", fmt.Errorf("Rock Ridge 符号链接目标不完整")
	}
	return strings.Join(components, "/"), nil
}

func (im *isoImage) copyRecord(record isoRecord, writer io.Writer) error {
	offset, remaining := record.block*im.blockSize, record.size
	unit := int64(record.unit) * im.blockSize
	if record.gap != 0 && unit == 0 {
		return fmt.Errorf("ISO 交错文件缺少文件单元长度")
	}
	if unit == 0 || record.gap == 0 {
		unit = max(remaining, 1)
	}
	for remaining > 0 {
		length := min(unit, remaining)
		if offset > im.size || length > im.size-offset {
			return fmt.Errorf("ISO 文件超出镜像范围")
		}
		if err := copyExact(io.NewSectionReader(im.source, offset, length), length)(writer); err != nil {
			return err
		}
		remaining -= length
		offset += length + int64(record.gap)*im.blockSize
	}
	return nil
}

func isoExecutable(name string) bool {
	base := path.Base(name)
	parent := path.Dir(name)
	return strings.EqualFold(base, "DMInstall.bin") || strings.EqualFold(base, "setup.sh") ||
		strings.HasSuffix(base, ".sh") || strings.EqualFold(base, "jspawnhelper") ||
		(path.Base(parent) == "bin" && path.Base(path.Dir(parent)) == "jre")
}

func (im *isoImage) tree(e *extractor, directory isoRecord, folder string, ancestors []int64,
	external func(string, int64, io.Writer) error) error {
	if len(ancestors) >= 128 || slices.Contains(ancestors, directory.block) {
		return fmt.Errorf("ISO 目录引用形成循环或超过支持的目录深度")
	}
	ancestors = append(ancestors, directory.block)
	records := im.records(directory)
	names := make(map[string]bool)
	for {
		record, err := records.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if (len(record.id) == 1 && record.id[0] <= 1) || record.flags&4 != 0 {
			continue
		}
		fields, err := im.susp(record)
		if err != nil {
			return err
		}
		tags := make(map[string][]byte, len(fields))
		for _, field := range fields {
			tags[field.tag] = field.data
		}
		if _, relocated := tags["RE"]; relocated {
			continue
		}
		name, err := im.name(record, fields)
		if err != nil {
			return err
		}
		if names[name] {
			return fmt.Errorf("ISO 镜像中存在重复路径 %q", path.Join(folder, name))
		}
		names[name] = true
		target := path.Join(folder, name)
		child, relocation := tags["CL"]
		isDirectory := record.directory() || relocation
		mode := int64(0o644)
		if isDirectory {
			mode = 0o755
		}
		if px, ok := tags["PX"]; ok {
			mode, err = bothEndian(px, 0, 4)
			if err != nil {
				return err
			}
		} else if !isDirectory && isoExecutable(target) {
			mode |= 0o111
		}
		switch {
		case tags["SL"] != nil:
			link, err := isoLink(fields)
			if err != nil {
				return err
			}
			if err := e.symlink(target, link); err != nil {
				return err
			}
		case isDirectory:
			if relocation {
				block, err := bothEndian(child, 0, 4)
				if err != nil {
					return err
				}
				head, err := im.read(block*im.blockSize, 1)
				if err != nil {
					return err
				}
				data, err := im.read(block*im.blockSize, int64(head[0]))
				if err != nil {
					return err
				}
				record, err = parseISORecord(data)
				if err != nil || len(record.id) != 1 || record.id[0] != 0 || record.block != block {
					return fmt.Errorf("Rock Ridge 重定位目录无效")
				}
			}
			if err := e.directory(target, os.FileMode(mode)|0o700); err != nil {
				return err
			}
			if err := im.tree(e, record, target, ancestors, external); err != nil {
				return err
			}
		case mode&unix.S_IFMT == 0 || mode&unix.S_IFMT == unix.S_IFREG:
			err := e.regular(target, os.FileMode(mode), false, func(writer io.Writer) error {
				if external != nil && record.flags&128 == 0 && record.size > 0 {
					return external(target, record.size, writer)
				}
				id := record.id
				for {
					if err := im.copyRecord(record, writer); err != nil {
						return err
					}
					if record.flags&128 == 0 {
						return nil
					}
					next, err := records.next()
					if err != nil || !bytes.Equal(id, next.id) || next.directory() {
						return fmt.Errorf("ISO 多段文件缺少后续数据记录")
					}
					record = next
				}
			})
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("ISO 镜像包含无法解包的文件类型 %q", target)
		}
	}
}

func extractISO(filename, destination string, external func(string, int64, io.Writer) error) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	im := isoImage{source: f, size: info.Size()}
	root, err := im.volume()
	if err != nil {
		return err
	}
	e, err := newExtractor(destination, true)
	if err != nil {
		return err
	}
	defer e.root.Close()
	if err := im.tree(e, root, ".", nil, external); err != nil {
		return err
	}
	return e.finish()
}

// External ISO tools send bytes to the Go extractors over stdout.
func isoBSDTar(command, filename, destination string) error {
	process := exec.Command(command, "--format", "pax", "--absolute-paths", "-cf", "-", "@"+filename)
	stdout, err := process.StdoutPipe()
	if err != nil {
		return err
	}
	if err := process.Start(); err != nil {
		return err
	}
	err = extractTARReader(stdout, destination, true, "")
	if err != nil {
		_ = process.Process.Kill()
	} else {
		_, err = io.Copy(io.Discard, stdout)
	}
	return errors.Join(err, process.Wait())
}

func iso7z(command, filename, destination string) error {
	return extractISO(filename, destination, func(name string, size int64, writer io.Writer) error {
		if strings.HasPrefix(name, "@") {
			return fmt.Errorf("7z 无法安全选择 ISO 成员 %q", name)
		}
		process := exec.Command(command, "x", "-so", "-spd", "-y", "--", filename, name)
		stdout, err := process.StdoutPipe()
		if err != nil {
			return err
		}
		if err := process.Start(); err != nil {
			return err
		}
		count, readErr := io.Copy(writer, io.LimitReader(stdout, size))
		if readErr != nil {
			_ = process.Process.Kill()
			return errors.Join(readErr, process.Wait())
		}
		extra, extraErr := io.CopyN(io.Discard, stdout, 1)
		if extra != 0 {
			_ = process.Process.Kill()
		}
		waitErr := process.Wait()
		if count != size || extra != 0 || extraErr != io.EOF {
			return fmt.Errorf("7z 返回的 ISO 成员长度无效 %q", name)
		}
		return waitErr
	})
}

func checkISOEntry(destination, entry string, repair bool) error {
	found := entry == ""
	err := filepath.WalkDir(destination, func(filename string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if repair {
				info, err := d.Info()
				if err != nil {
					return err
				}
				return os.Chmod(filename, info.Mode().Perm()|0o700)
			}
			return nil
		}
		if d.Type().IsRegular() {
			found = found || strings.EqualFold(entry, d.Name())
			if repair && isoExecutable(filepath.ToSlash(filename)) {
				info, err := d.Info()
				if err != nil {
					return err
				}
				return os.Chmod(filename, info.Mode().Perm()|0o100)
			}
		}
		return nil
	})
	if err == nil && !found {
		return fmt.Errorf("ISO 镜像中缺少 %s", entry)
	}
	return err
}

func ExtractISO(filename, destination string, options ISOOptions) error {
	e, err := newExtractor(destination, true)
	if err != nil {
		return err
	}
	defer e.root.Close()
	if options.PreferExternal && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
		filename, err = filepath.Abs(filename)
		if err != nil {
			return err
		}
		for _, tool := range []struct {
			name    string
			extract func(string, string, string) error
		}{{"bsdtar", isoBSDTar}, {"7z", iso7z}} {
			command, err := exec.LookPath(tool.name)
			if err != nil {
				continue
			}
			stage, err := os.MkdirTemp(filepath.Dir(filepath.Clean(destination)), ".cndbgo-iso-")
			if err != nil {
				return err
			}
			content := filepath.Join(stage, "media")
			err = tool.extract(command, filename, content)
			if err == nil {
				err = checkISOEntry(content, options.Entry, true)
			}
			if err != nil {
				if cleanupErr := os.RemoveAll(stage); cleanupErr != nil {
					return errors.Join(err, cleanupErr)
				}
				continue
			}
			err = publishISO(content, e.root)
			return errors.Join(err, os.RemoveAll(stage))
		}
	}
	if err := extractISO(filename, destination, nil); err != nil {
		return err
	}
	if options.Entry == "" {
		return nil
	}
	return checkISOEntry(destination, options.Entry, false)
}

func publishISO(content string, destination *os.Root) error {
	from, err := os.Open(content)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := destination.Open(".")
	if err != nil {
		return err
	}
	defer to.Close()
	children, err := from.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range children {
		if err := unix.Renameat(int(from.Fd()), name, int(to.Fd()), name); err != nil {
			return err
		}
	}
	return nil
}
