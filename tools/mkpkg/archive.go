package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"time"
)

// archiveFile is one file of a plain download archive, in archive order.
type archiveFile struct {
	name string
	mode int64
	data []byte
}

// buildTarGz packs the files under one top folder.
func buildTarGz(top string, mtime time.Time, files []archiveFile) ([]byte, error) {
	var out bytes.Buffer
	gz, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: top + "/", Mode: 0o755,
		Uname: "root", Gname: "root", ModTime: mtime, Format: tar.FormatGNU}); err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: top + "/" + f.name, Mode: f.mode,
			Size: int64(len(f.data)), Uname: "root", Gname: "root", ModTime: mtime, Format: tar.FormatGNU}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// buildZip packs the files without a top folder (the Windows download is
// expanded straight into the program folder).
func buildZip(mtime time.Time, files []archiveFile) ([]byte, error) {
	// Zip times start in 1980; SOURCE_DATE_EPOCH 0 does not fit.
	if first := time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC); mtime.Before(first) {
		mtime = first
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, f := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: mtime.UTC()})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
