package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

type tarMember struct {
	name, body, link string
	kind             byte
	mode             int64
}

func tarBytes(t *testing.T, members ...tarMember) []byte {
	t.Helper()
	var output bytes.Buffer
	w := tar.NewWriter(&output)
	for _, item := range members {
		h := &tar.Header{Name: item.name, Typeflag: item.kind, Mode: item.mode, Linkname: item.link, Size: int64(len(item.body))}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, item.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func compressBytes(t *testing.T, data []byte, kind string) []byte {
	t.Helper()
	var output bytes.Buffer
	var w io.WriteCloser
	var err error
	switch kind {
	case "gz":
		w = gzip.NewWriter(&output)
	case "xz":
		w, err = xz.NewWriter(&output)
	case "zst":
		w, err = zstd.NewWriter(&output, zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(true))
	case "":
		return data
	default:
		t.Fatalf("unknown codec %q", kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func writeFixture(t *testing.T, root, name string, body []byte) string {
	t.Helper()
	filename := filepath.Join(root, name)
	if err := os.WriteFile(filename, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return filename
}

func checkFile(t *testing.T, filename, want string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil || string(data) != want {
		t.Fatalf("%s content length %d, want %d (%v)", filename, len(data), len(want), err)
	}
	info, err := os.Stat(filename)
	if err != nil || info.Mode().Perm() != mode {
		t.Fatalf("%s mode %v (%v)", filename, info, err)
	}
}

func arBytes(name string, payload []byte) []byte {
	out := append([]byte("!<arch>\n"), []byte(fmt.Sprintf("%-16s%-12d%-6d%-6d%-8d%-10d`\n", name+"/", 0, 0, 0, 644, len(payload)))...)
	out = append(out, payload...)
	if len(payload)%2 != 0 {
		out = append(out, '\n')
	}
	return out
}

func TestTARAndDEBCodecs(t *testing.T) {
	inner := tarBytes(t,
		tarMember{name: "bin", kind: tar.TypeDir, mode: 0o775},
		tarMember{name: "bin/initdb", body: "fixture", kind: tar.TypeReg, mode: 0o4751},
		tarMember{name: "current", link: "bin/initdb", kind: tar.TypeSymlink, mode: 0o777},
		tarMember{name: "hard", link: "bin/initdb", kind: tar.TypeLink, mode: 0o777},
	)
	root := t.TempDir()
	for _, codec := range []string{"", "gz", "xz", "zst"} {
		t.Run(codec, func(t *testing.T) {
			suffix := ""
			if codec != "" {
				suffix = "." + codec
			}
			data := compressBytes(t, inner, codec)
			filename := writeFixture(t, root, "media.tar"+suffix, data)
			out := filepath.Join(root, "tar"+suffix)
			if err := Extract("", filename, out); err != nil {
				t.Fatal(err)
			}
			checkFile(t, filepath.Join(out, "current"), "fixture", 0o751)
			info, err := os.Stat(filepath.Join(out, "bin"))
			if err != nil || info.Mode().Perm() != 0o755 {
				t.Fatalf("TAR dir mode %v %v", info, err)
			}
			deb := writeFixture(t, root, "media"+suffix+".deb", arBytes("data.tar"+suffix, data))
			out = filepath.Join(root, "deb"+suffix)
			if err := ExtractDEB(deb, out); err != nil {
				t.Fatal(err)
			}
			checkFile(t, filepath.Join(out, "current"), "fixture", 0o751)
			info, err = os.Stat(filepath.Join(out, "bin"))
			if err != nil || info.Mode().Perm() != 0o775 {
				t.Fatalf("DEB dir mode %v %v", info, err)
			}
			first, _ := os.Stat(filepath.Join(out, "bin", "initdb"))
			second, _ := os.Stat(filepath.Join(out, "hard"))
			if first == nil || second == nil || !os.SameFile(first, second) {
				t.Fatal("missing hardlink")
			}
		})
	}
	for i, body := range [][]byte{arBytes("control.tar", inner), arBytes("data.tar.lz", inner), arBytes("data.tar", inner)[:73]} {
		file := writeFixture(t, root, fmt.Sprintf("invalid-%d.deb", i), body)
		if err := ExtractDEB(file, filepath.Join(root, "bad")); err == nil {
			t.Fatalf("accepted invalid DEB %d", i)
		}
	}
}

func TestZstdFrameIntegrityAndBZip2Stream(t *testing.T) {
	payload := tarBytes(t, tarMember{name: "file", kind: tar.TypeReg, mode: 0o644, body: strings.Repeat("zstd data\n", 30000)})
	encoded := compressBytes(t, payload, "zst")
	root := t.TempDir()
	skip := []byte{0x50, 0x2a, 0x4d, 0x18, 3, 0, 0, 0, 'a', 'b', 'c'}
	combined := append(slicesCopy(skip), encoded...)
	combined = append(combined, encoded...)
	if err := ExtractTAR(writeFixture(t, root, "frames.tar.zst", combined), filepath.Join(root, "frames")); err != nil {
		t.Fatal(err)
	}
	broken := slicesCopy(encoded)
	broken[len(broken)-1] ^= 1
	for i, data := range [][]byte{broken, encoded[:len(encoded)-1]} {
		if err := ExtractTAR(writeFixture(t, root, fmt.Sprintf("bad%d.tar.zst", i), data), filepath.Join(root, fmt.Sprintf("out%d", i))); err == nil {
			t.Fatal("accepted invalid zstd frame")
		}
	}
	bzipData, err := base64.StdEncoding.DecodeString("QlpoOTFBWSZTWVIbplAAAAHZgAAQQAAQABMgVlAgADEA0AEDQnqaepQ4DaPfJBfF3JFOFCQUhumUAA==")
	if err != nil {
		t.Fatal(err)
	}
	r, closeReader, err := decompress(bytes.NewReader(bzipData), "bz2")
	defer closeReader()
	if err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(r); err != nil || string(data) != "bzip2 fixture\n" {
		t.Fatalf("bzip2 stream %q, %v", data, err)
	}
}

func slicesCopy(data []byte) []byte { return append([]byte(nil), data...) }

func TestArchivePathsAndLinkChains(t *testing.T) {
	for _, members := range [][]tarMember{
		{{name: "../escaped", kind: tar.TypeReg, body: "bad"}},
		{{name: "/absolute", kind: tar.TypeReg, body: "bad"}},
		{{name: "bin/escape", link: "../../escaped", kind: tar.TypeSymlink}},
		{{name: "escape", link: "../escaped", kind: tar.TypeLink}},
		{{name: "bin/current", link: "later/../../escaped", kind: tar.TypeSymlink}, {name: "bin/later", link: "..", kind: tar.TypeSymlink}},
		{{name: "a", link: "b", kind: tar.TypeSymlink}, {name: "b", link: "a", kind: tar.TypeSymlink}},
		{{name: "device", kind: tar.TypeFifo}},
	} {
		root := t.TempDir()
		file := writeFixture(t, root, "escape.tar", tarBytes(t, members...))
		out := filepath.Join(root, "out")
		if err := ExtractTAR(file, out); err == nil {
			t.Fatalf("unsafe archive accepted %#v", members)
		}
		if _, err := os.Lstat(filepath.Join(root, "escaped")); !os.IsNotExist(err) {
			t.Fatalf("escaped %v", err)
		}
	}
	root := t.TempDir()
	out := filepath.Join(root, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(out, "external")); err != nil {
		t.Fatal(err)
	}
	filename := writeFixture(t, root, "via-existing.tar", tarBytes(t, tarMember{name: "external/escaped", kind: tar.TypeReg, body: "bad"}))
	if err := ExtractTAR(filename, out); err == nil {
		t.Fatal("traversed external link")
	}
	if _, err := os.Lstat(filepath.Join(root, "escaped")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func cpioBytes(crc bool, members ...struct {
	name, body         string
	mode, inode, nlink uint32
}) []byte {
	var out bytes.Buffer
	add := func(name, body string, mode, inode, nlink uint32) {
		magic := "070701"
		var sum uint32
		if crc {
			magic = "070702"
			for _, b := range []byte(body) {
				sum += uint32(b)
			}
		}
		fmt.Fprintf(&out, "%s%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
			magic, inode, mode, 0, 0, nlink, 0, len(body), 0, 0, 0, 0, len(name)+1, sum)
		out.WriteString(name)
		out.WriteByte(0)
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
		out.WriteString(body)
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
	}
	for _, m := range members {
		add(m.name, m.body, m.mode, m.inode, m.nlink)
	}
	add("TRAILER!!!", "", 0, 0, 1)
	return out.Bytes()
}

func rpmBytes(version byte, payload []byte) []byte {
	result := make([]byte, 128)
	copy(result, []byte{0xed, 0xab, 0xee, 0xdb, version})
	for _, offset := range []int{96, 112} {
		copy(result[offset:], []byte{0x8e, 0xad, 0xe8, 1})
	}
	return append(result, payload...)
}

func TestRPMNewcCRCAndLinks(t *testing.T) {
	type member = struct {
		name, body         string
		mode, inode, nlink uint32
	}
	root := t.TempDir()
	for i, kind := range []string{"", "gz", "xz", "zst"} {
		payload := cpioBytes(i%2 == 0,
			member{"bin", "", 0o040755, 1, 1},
			member{"alias", "", 0o100751, 2, 2},
			member{"bin/pg", "rpm", 0o104751, 2, 2},
			member{"current", "bin/pg", 0o120777, 3, 1},
		)
		data := rpmBytes(byte(3+i%2), compressBytes(t, payload, kind))
		filename := writeFixture(t, root, fmt.Sprintf("test%d.rpm", i), data)
		out := filepath.Join(root, fmt.Sprintf("out%d", i))
		if err := ExtractRPM(filename, out); err != nil {
			t.Fatal(err)
		}
		checkFile(t, filepath.Join(out, "alias"), "rpm", 0o751)
		checkFile(t, filepath.Join(out, "current"), "rpm", 0o751)
	}
	for i, payload := range [][]byte{
		cpioBytes(false, member{"../bad", "escape", 0o100644, 1, 1}),
		cpioBytes(false, member{"alias", "/absolute", 0o120777, 1, 1}),
		bytes.Replace(cpioBytes(true, member{"ok", "rpm", 0o100644, 1, 1}), []byte("rpm"), []byte("bad"), 1),
	} {
		filename := writeFixture(t, root, fmt.Sprintf("bad%d.rpm", i), rpmBytes(3, payload))
		if err := ExtractRPM(filename, filepath.Join(root, fmt.Sprintf("bad%d", i))); err == nil {
			t.Fatalf("accepted RPM %d", i)
		}
	}
}

func zipBytes(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var output bytes.Buffer
	w := zip.NewWriter(&output)
	f, err := w.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func TestHighGoBINZIPAndNestedTAR(t *testing.T) {
	root := t.TempDir()
	payload := tarBytes(t, tarMember{name: "bin/initdb", body: "highgo", mode: 0o755})
	jar := zipBytes(t, "resources/packs/pack-Database", compressBytes(t, payload, "gz"))
	outer := tarBytes(t, tarMember{name: "ignored", body: "ignored", mode: 0o644}, tarMember{name: "sub/hgdb_install.jar", body: string(jar), mode: 0o644})
	for i, codec := range []string{"", "gz"} {
		bin := append([]byte("#!/bin/sh\nskip=\"3\"\nexit 1\n"), compressBytes(t, outer, codec)...)
		f := writeFixture(t, root, fmt.Sprintf("high%d.bin", i), bin)
		out := filepath.Join(root, fmt.Sprintf("high%d", i))
		if err := ExtractHighGoBIN(f, out); err != nil {
			t.Fatal(err)
		}
		checkFile(t, filepath.Join(out, "bin/initdb"), "highgo", 0o755)
		if _, err := os.Stat(filepath.Join(out, "ignored")); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	filename := writeFixture(t, root, "bad.bin", append([]byte("#!/bin/sh\nskip=\"0\"\n"), outer...))
	if err := ExtractHighGoBIN(filename, filepath.Join(root, "bad")); err == nil {
		t.Fatal("accepted invalid offset")
	}
	filename = writeFixture(t, root, "escaped.zip", zipBytes(t, "../escape", []byte("bad")))
	if err := ExtractZIP(filename, filepath.Join(root, "zip")); err == nil {
		t.Fatal("accepted ZIP traversal")
	}
	filename = writeFixture(t, root, "valid.zip", zipBytes(t, "nested/file", []byte("zip")))
	if err := ExtractZIP(filename, filepath.Join(root, "zip")); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(root, "zip", "nested/file"), "zip", 0o666&0o755|0o600)

	middle := tarBytes(t, tarMember{name: "layer3.tar.xz", body: string(compressBytes(t, payload, "xz")), mode: 0o644})
	top := tarBytes(t, tarMember{name: "dir/layer2.tar.zst", body: string(compressBytes(t, middle, "zst")), mode: 0o644})
	nested := writeFixture(t, root, "vastbase.tar.gz", compressBytes(t, top, "gz"))
	if err := ExtractNestedTAR(nested, filepath.Join(root, "vastbase"), "dir/layer2.tar.zst", "layer3.tar.xz"); err != nil {
		t.Fatal(err)
	}
	checkFile(t, filepath.Join(root, "vastbase", "bin/initdb"), "highgo", 0o755)
}

func isoBoth(value int, size int) []byte {
	buf := make([]byte, 2*size)
	if size == 2 {
		binary.LittleEndian.PutUint16(buf, uint16(value))
		binary.BigEndian.PutUint16(buf[size:], uint16(value))
	} else {
		binary.LittleEndian.PutUint32(buf, uint32(value))
		binary.BigEndian.PutUint32(buf[size:], uint32(value))
	}
	return buf
}

func isoTestRecord(id []byte, block, size int, flags byte, extra []byte) []byte {
	end := 33 + len(id)
	r := make([]byte, end+end%2)
	r[18], r[19], r[20] = 126, 1, 1
	copy(r[2:], isoBoth(block, 4))
	copy(r[10:], isoBoth(size, 4))
	r[25] = flags
	copy(r[28:], isoBoth(1, 2))
	r[32] = byte(len(id))
	copy(r[33:], id)
	r = append(r, extra...)
	r[0] = byte(len(r))
	return r
}

func suspTest(tag string, payload []byte) []byte {
	return append([]byte{tag[0], tag[1], byte(len(payload) + 4), 1}, payload...)
}

func makeISO(joliet, escape bool) []byte {
	data := make([]byte, 24*isoSector)
	block := func(i int) []byte { return data[i*isoSector : (i+1)*isoSector] }
	header := func(i int, kind byte) {
		sector := block(i)
		copy(sector, []byte{kind, 'C', 'D', '0', '0', '1', 1})
		if kind != 255 {
			copy(sector[80:], isoBoth(24, 4))
			copy(sector[120:], isoBoth(1, 2))
			copy(sector[124:], isoBoth(1, 2))
			copy(sector[128:], isoBoth(isoSector, 2))
			copy(sector[156:], isoTestRecord([]byte{0}, 20, isoSector, 2, nil))
			sector[881] = 1
		}
	}
	header(16, 1)
	term, rootExtra := 17, []byte(nil)
	id := []byte("INSTALL.;1")
	var fileExtra, linkExtra []byte
	if joliet {
		header(17, 2)
		copy(block(17)[88:], "%/E")
		term = 18
		id = nil
		for _, u := range utf16.Encode([]rune("安装.sh;1")) {
			id = binary.BigEndian.AppendUint16(id, u)
		}
	} else {
		rootExtra = suspTest("SP", []byte{0xbe, 0xef, 0})
		cont := suspTest("NM", []byte("\x00stall.bin"))
		copy(block(22), cont)
		ce := append(append(isoBoth(22, 4), isoBoth(0, 4)...), isoBoth(len(cont), 4)...)
		fileExtra = append(suspTest("NM", []byte("\x01DMIn")), suspTest("CE", ce)...)
		fileExtra = append(fileExtra, suspTest("PX", isoBoth(0o100755, 4))...)
		linkExtra = suspTest("NM", []byte("\x00current"))
		link := []byte{0, 0, 13}
		if escape {
			link = []byte{0, 4, 0, 0, 13}
		}
		link = append(link, []byte("DMInstall.bin")...)
		linkExtra = append(linkExtra, suspTest("SL", link)...)
	}
	header(term, 255)
	dir := append(isoTestRecord([]byte{0}, 20, isoSector, 2, rootExtra), isoTestRecord([]byte{1}, 20, isoSector, 2, nil)...)
	dir = append(dir, isoTestRecord(id, 21, 3, 128, fileExtra)...)
	dir = append(dir, isoTestRecord(id, 23, 2, 0, nil)...)
	if !joliet {
		dir = append(dir, isoTestRecord([]byte("LINK.;1"), 0, 0, 0, linkExtra)...)
	}
	copy(block(20), dir)
	copy(block(21), "ISO")
	copy(block(23), "!!")
	return data
}

func TestISOJolietRockRidgeAndTraversal(t *testing.T) {
	t.Setenv("PATH", "")
	root := t.TempDir()
	for _, tc := range []struct {
		filename, entry string
		joliet          bool
	}{{"rr.iso", "DMInstall.bin", false}, {"joliet.iso", "安装.sh", true}} {
		f := writeFixture(t, root, tc.filename, makeISO(tc.joliet, false))
		out := filepath.Join(root, tc.filename+".out")
		if err := ExtractISO(f, out, ISOOptions{PreferExternal: true, Entry: tc.entry}); err != nil {
			t.Fatal(err)
		}
		checkFile(t, filepath.Join(out, tc.entry), "ISO!!", 0o755)
		if !tc.joliet {
			checkFile(t, filepath.Join(out, "current"), "ISO!!", 0o755)
		}
	}
	bad := makeISO(false, true)
	filename := writeFixture(t, root, "escape.iso", bad)
	if err := ExtractISO(filename, filepath.Join(root, "bad"), ISOOptions{}); err == nil {
		t.Fatal("accepted ISO escaping symlink")
	}
	bad = makeISO(false, false)
	bad[16*isoSector+128] = 1
	filename = writeFixture(t, root, "bad-endian.iso", bad)
	if err := ExtractISO(filename, filepath.Join(root, "bad-endian"), ISOOptions{}); err == nil {
		t.Fatal("accepted mismatched endian")
	}
}
