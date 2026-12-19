package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
)

// hashBufSize is the read buffer per concurrent hash. Hashing memory is
// bounded by this, independent of file size.
const hashBufSize = 256 << 10

var bufPool = sync.Pool{New: func() any { b := make([]byte, hashBufSize); return &b }}

// errUnstable means the file changed (size, mtime or identity) while it was
// read, or is still held open for writing; it is retried after settling.
var errUnstable = errors.New("inventory: file changed while hashing")

// sameStat reports whether two stats describe the same unchanged content.
func sameStat(a, b fs.FileInfo) bool {
	return a.Mode().IsRegular() && b.Mode().IsRegular() &&
		a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// hashFile returns "sha256:<hex>" of the regular file at p. before is the
// lstat result the caller decided on; the file must still match it when
// opened, after the last byte is read, and when re-checked by path. This
// rejects partial writes, in-place rewrites and swaps by rename.
func hashFile(ctx context.Context, p string, before fs.FileInfo) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return "", err
		}
		return "", errUnstable // e.g. Windows sharing violation while a writer holds the file
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !sameStat(before, opened) {
		return "", errUnstable
	}
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	h := sha256.New()
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		m, err := f.Read(buf)
		h.Write(buf[:m])
		n += int64(m)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", errUnstable
		}
	}
	if n != before.Size() {
		return "", errUnstable
	}
	after, err := f.Stat()
	if err != nil || !sameStat(before, after) {
		return "", errUnstable
	}
	again, err := os.Lstat(p)
	if err != nil || !sameStat(before, again) || !os.SameFile(opened, again) {
		return "", errUnstable
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
