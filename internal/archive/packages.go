package archive

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func ExtractDEB(filename, destination string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var signature [8]byte
	if _, err := io.ReadFull(f, signature[:]); err != nil || string(signature[:]) != "!<arch>\n" {
		return fmt.Errorf("DEB 介质缺少 ar 文件头")
	}
	for offset := int64(len(signature)); offset < info.Size(); {
		var header [60]byte
		if _, err := f.ReadAt(header[:], offset); err != nil || string(header[58:]) != "`\n" {
			return fmt.Errorf("DEB 介质成员头无效")
		}
		offset += int64(len(header))
		name := strings.TrimRight(strings.TrimSpace(string(header[:16])), "/")
		length := strings.TrimSpace(string(header[48:58]))
		size, err := strconv.ParseUint(length, 10, 63)
		if err != nil || size+size%2 > uint64(info.Size()-offset) {
			return fmt.Errorf("DEB 介质成员长度无效")
		}
		if extension, found := strings.CutPrefix(name, "data.tar"); found {
			kind := codec(strings.TrimPrefix(extension, "."))
			switch extension {
			case "", ".gz", ".bz2", ".xz", ".zst":
				reader, closeReader, err := decompress(io.NewSectionReader(f, offset, int64(size)), kind)
				if err != nil {
					return err
				}
				defer closeReader()
				return extractTARReader(reader, destination, true, kind)
			default:
				return fmt.Errorf("DEB 介质使用不支持的成员格式 %s", name)
			}
		}
		offset += int64(size + size%2)
	}
	return fmt.Errorf("DEB 介质缺少 data.tar 成员")
}

func rpmHeader(f *os.File, offset, end int64) (int64, error) {
	var header [16]byte
	if _, err := f.ReadAt(header[:], offset); err != nil || !bytes.Equal(header[:4], []byte{0x8e, 0xad, 0xe8, 1}) {
		return 0, fmt.Errorf("RPM 介质头无效")
	}
	length := int64(binary.BigEndian.Uint32(header[8:12]))*16 + int64(binary.BigEndian.Uint32(header[12:]))
	next := offset + 16 + length
	if next > end {
		return 0, fmt.Errorf("RPM 介质头长度无效")
	}
	return next, nil
}

func ExtractRPM(filename, destination string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var lead [96]byte
	if _, err := io.ReadFull(f, lead[:]); err != nil || !bytes.Equal(lead[:4], []byte{0xed, 0xab, 0xee, 0xdb}) ||
		(lead[4] != 3 && lead[4] != 4) {
		return fmt.Errorf("RPM 介质签名无效")
	}
	offset, err := rpmHeader(f, int64(len(lead)), info.Size())
	if err != nil {
		return err
	}
	offset, err = rpmHeader(f, (offset+7)&^7, info.Size())
	if err != nil {
		return err
	}
	payload, _, closeReader, err := autoDecompress(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil {
		return err
	}
	defer closeReader()
	return ExtractCPIO(payload, destination)
}

type cpioLink struct {
	name string
	mode os.FileMode
}

type checksumWriter struct {
	w   io.Writer
	sum uint32
}

func (w *checksumWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	for _, b := range p[:n] {
		w.sum += uint32(b)
	}
	return n, err
}

// ExtractCPIO reads a newc or crc payload, including RPM hardlink groups.
func ExtractCPIO(reader io.Reader, destination string) error {
	e, err := newExtractor(destination, true)
	if err != nil {
		return err
	}
	defer e.root.Close()
	type inode struct{ major, minor, number uint32 }
	inodes := make(map[inode]string)
	pending := make(map[inode][]cpioLink)
	seen := make(map[string]bool)
	var header [110]byte
	var padding [3]byte
	for {
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			return err
		}
		magic := string(header[:6])
		if magic != "070701" && magic != "070702" {
			return fmt.Errorf("RPM 载荷不是可读取的 newc 归档")
		}
		var fields [13]uint32
		for i := range fields {
			value, err := strconv.ParseUint(string(header[6+8*i:14+8*i]), 16, 32)
			if err != nil {
				return fmt.Errorf("CPIO 数值字段无效: %w", err)
			}
			fields[i] = uint32(value)
		}
		mode, count, size := fields[1], fields[4], fields[6]
		nameSize := fields[11]
		if nameSize < 2 || nameSize > 4096 {
			return fmt.Errorf("CPIO 文件名长度无效")
		}
		raw := make([]byte, nameSize)
		if _, err := io.ReadFull(reader, raw); err != nil {
			return err
		}
		if _, err := io.ReadFull(reader, padding[:(-(110+nameSize))&3]); err != nil {
			return err
		}
		if raw[nameSize-1] != 0 || bytes.IndexByte(raw[:nameSize-1], 0) >= 0 {
			return fmt.Errorf("CPIO 文件名终止符无效")
		}
		if string(raw[:nameSize-1]) == "TRAILER!!!" {
			if size != 0 {
				return fmt.Errorf("CPIO 结束记录长度无效")
			}
			break
		}
		name, err := memberName(string(raw[:nameSize-1]))
		if err != nil {
			return err
		}
		if seen[name] {
			return fmt.Errorf("RPM 中存在重复路径 %q", name)
		}
		seen[name] = true
		checksum := &checksumWriter{w: io.Discard}
		switch {
		case mode&unix.S_IFMT == unix.S_IFDIR && size == 0:
			err = e.directory(name, 0o755)
		case mode&unix.S_IFMT == unix.S_IFLNK && size > 0 && size <= 4096:
			link := make([]byte, size)
			_, err = io.ReadFull(reader, link)
			if err == nil {
				_, _ = checksum.Write(link)
				err = e.symlink(name, string(link))
			}
		case mode&unix.S_IFMT == unix.S_IFREG:
			key := inode{fields[7], fields[8], fields[0]}
			if count > 1 && size == 0 {
				pending[key] = append(pending[key], cpioLink{name, os.FileMode(mode)})
			} else {
				err = e.regular(name, os.FileMode(mode), false, func(w io.Writer) error {
					checksum.w = w
					return copyExact(reader, int64(size))(checksum)
				})
				if count > 1 {
					inodes[key] = name
				}
			}
		default:
			err = fmt.Errorf("RPM 包含无法解包的文件类型 %q", name)
		}
		if err != nil {
			return err
		}
		// The CRC variant checks regular-file data. RPM generators commonly
		// leave the symlink check field zero.
		if magic == "070702" && (mode&unix.S_IFMT == unix.S_IFREG || fields[12] != 0) && fields[12] != checksum.sum {
			return fmt.Errorf("CPIO 校验和无效 %q", name)
		}
		if _, err := io.ReadFull(reader, padding[:(-size)&3]); err != nil {
			return err
		}
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return err
	}
	for key, links := range pending {
		original, ok := inodes[key]
		if !ok {
			original = links[0].name
			if err := e.regular(original, links[0].mode, false, func(io.Writer) error { return nil }); err != nil {
				return err
			}
			links = links[1:]
		}
		for _, link := range links {
			if err := e.hardlink(link.name, original); err != nil {
				return err
			}
		}
	}
	return e.finish()
}

var makeselfSkip = regexp.MustCompile(`^skip="([0-9]{1,5})"[ \t\r\n\v\f]*$`)

func makeselfPayload(reader *bufio.Reader) error {
	skip, offset := 0, 0
	for line := 1; line <= 16384; line++ {
		data, err := reader.ReadSlice('\n')
		offset += len(data)
		if err != nil || len(data) > 65536 || offset > 1024*1024 {
			break
		}
		if skip == 0 {
			if match := makeselfSkip.FindSubmatch(data); match != nil {
				skip, _ = strconv.Atoi(string(match[1]))
				if skip < line || skip > 16384 {
					break
				}
			}
		}
		if line == skip {
			return nil
		}
	}
	return fmt.Errorf("瀚高 BIN 介质的 Makeself skip 头部无效")
}

func ExtractHighGoBIN(filename, destination string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	buffered := bufio.NewReaderSize(f, 65537)
	if err := makeselfPayload(buffered); err != nil {
		return err
	}
	payload, kind, closeReader, err := autoDecompress(buffered)
	if err != nil {
		return err
	}
	defer closeReader()
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	jar, err := os.CreateTemp(filepath.Dir(filepath.Clean(destination)), ".cndbgo-jar-")
	if err != nil {
		return err
	}
	defer os.Remove(jar.Name())
	defer jar.Close()
	r := tar.NewReader(payload)
	var size int64
	found := false
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, err := memberName(h.Name)
		if err != nil {
			return err
		}
		if path.Base(name) != "hgdb_install.jar" {
			continue
		}
		if found || (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA) {
			return fmt.Errorf("瀚高 BIN 归档的 hgdb_install.jar 成员无效")
		}
		found, size = true, h.Size
		if err := copyExact(r, size)(jar); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("瀚高 BIN 介质缺少 hgdb_install.jar")
	}
	if kind != "" {
		if _, err := io.Copy(io.Discard, payload); err != nil {
			return err
		}
	}
	z, err := zip.NewReader(jar, size)
	if err != nil {
		return err
	}
	var pack *zip.File
	for _, member := range z.File {
		if member.Name == "resources/packs/pack-Database" {
			if pack != nil || !member.Mode().IsRegular() {
				return fmt.Errorf("瀚高安装 JAR 缺少唯一的 pack-Database")
			}
			pack = member
		}
	}
	if pack == nil {
		return fmt.Errorf("瀚高安装 JAR 缺少唯一的 pack-Database")
	}
	input, err := pack.Open()
	if err != nil {
		return err
	}
	defer input.Close()
	tarReader, closeReader, err := decompress(input, "gz")
	if err != nil {
		return err
	}
	defer closeReader()
	return extractTARReader(tarReader, destination, false, "gz")
}
