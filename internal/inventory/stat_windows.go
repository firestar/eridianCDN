//go:build windows

package inventory

import (
	"io/fs"
	"syscall"
)

// statExtra: Windows directory listings carry no file ID or change time;
// unchanged detection relies on size and mtime.
func statExtra(fs.FileInfo) (dev, ino uint64, ctimeNs int64) { return 0, 0, 0 }

// identify opens the path (without following reparse points) and returns
// the NTFS volume serial number and 64-bit file index. Called only for
// files about to be hashed, so the extra open is amortized by the read.
func identify(p string, _ fs.FileInfo) (dev, ino uint64) {
	name, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return 0, 0
	}
	h, err := syscall.CreateFile(name, 0,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, 0
	}
	defer syscall.CloseHandle(h)
	var d syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &d); err != nil {
		return 0, 0
	}
	return uint64(d.VolumeSerialNumber), uint64(d.FileIndexHigh)<<32 | uint64(d.FileIndexLow)
}
