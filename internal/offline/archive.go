package offline

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func archiveSuffix(filename string) string {
	for _, suffix := range []string{".tar.gz", ".tgz", ".tar"} {
		if strings.HasSuffix(filename, suffix) {
			return suffix
		}
	}
	return ""
}

func writeArchive(ctx context.Context, output, suffix, dir string) error {
	prefix := strings.TrimSuffix(filepath.Base(output), suffix)
	if !safePath(prefix) {
		return fmt.Errorf("归档文件名无法用作顶层目录 %q", prefix)
	}
	f, err := os.OpenFile(output+".tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	var w io.Writer = f
	var gzipWriter *gzip.Writer
	if suffix != ".tar" {
		gzipWriter, _ = gzip.NewWriterLevel(f, gzip.BestSpeed)
		w = gzipWriter
	}
	tw := tar.NewWriter(w)
	err = filepath.WalkDir(dir, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, filename)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = path.Join(prefix, filepath.ToSlash(rel))
		if entry.IsDir() {
			header.Name += "/"
		}
		if err := tw.WriteHeader(header); err != nil || entry.IsDir() {
			return err
		}
		in, err := os.Open(filename)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(tw, cancelReader{ctx, in})
		return err
	})
	err = errors.Join(err, tw.Close())
	if gzipWriter != nil {
		err = errors.Join(err, gzipWriter.Close())
	}
	if err := errors.Join(err, f.Sync(), f.Close(), ctx.Err()); err != nil {
		return err
	}
	return os.Rename(f.Name(), output)
}
