//go:build windows

package inventory

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

const rdcMask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
	windows.FILE_NOTIFY_CHANGE_ATTRIBUTES | windows.FILE_NOTIFY_CHANGE_SIZE |
	windows.FILE_NOTIFY_CHANGE_LAST_WRITE | windows.FILE_NOTIFY_CHANGE_CREATION

// rdcWatcher watches the whole share with one recursive
// ReadDirectoryChangesW handle. Buffer overflow requests a full reconcile.
type rdcWatcher struct {
	*hintSet
	h, ev windows.Handle
	log   *slog.Logger

	mu      sync.Mutex
	closing bool
	done    chan struct{}
}

func newWatcher(root string, log *slog.Logger) (watcher, error) {
	name, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	w := &rdcWatcher{hintSet: newHintSet(), h: h, ev: ev, log: log, done: make(chan struct{})}
	go w.loop()
	return w, nil
}

func (w *rdcWatcher) add(string, string) {}
func (w *rdcWatcher) beginEpoch()        {}
func (w *rdcWatcher) sweep()             {}

func (w *rdcWatcher) close() error {
	w.mu.Lock()
	w.closing = true
	windows.CancelIoEx(w.h, nil)
	w.mu.Unlock()
	<-w.done
	windows.CloseHandle(w.ev)
	return windows.CloseHandle(w.h)
}

func (w *rdcWatcher) loop() {
	defer close(w.done)
	buf := make([]byte, 64<<10) // network shares reject larger buffers
	for {
		var ov windows.Overlapped
		ov.HEvent = w.ev
		w.mu.Lock()
		if w.closing {
			w.mu.Unlock()
			return
		}
		err := windows.ReadDirectoryChanges(w.h, &buf[0], uint32(len(buf)), true, rdcMask, nil, &ov, 0)
		w.mu.Unlock()
		if err != nil {
			w.log.Warn("ReadDirectoryChangesW failed; relying on periodic scans", "err", err)
			return
		}
		var n uint32
		if err := windows.GetOverlappedResult(w.h, &ov, &n, true); err != nil {
			switch {
			case errors.Is(err, windows.ERROR_OPERATION_ABORTED):
				return
			case errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR):
				w.all()
				continue
			default:
				w.log.Warn("change notification failed; relying on periodic scans", "err", err)
				w.all()
				return
			}
		}
		if n == 0 {
			w.all() // overflow: changes were lost
			continue
		}
		for off := uint32(0); off+12 <= n; {
			next := binary.LittleEndian.Uint32(buf[off:])
			nameLen := binary.LittleEndian.Uint32(buf[off+8:])
			if off+12+nameLen > n {
				break
			}
			u := make([]uint16, nameLen/2)
			for i := range u {
				u[i] = binary.LittleEndian.Uint16(buf[off+12+uint32(i)*2:])
			}
			w.dir(parentOf(filepath.ToSlash(string(utf16.Decode(u)))))
			if next == 0 {
				break
			}
			off += next
		}
	}
}
