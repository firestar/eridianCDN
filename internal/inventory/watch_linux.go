//go:build linux

package inventory

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"os"
	"sync"
	"syscall"
)

const inotifyMask = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MODIFY | syscall.IN_CLOSE_WRITE |
	syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO | syscall.IN_ATTRIB | syscall.IN_DELETE_SELF |
	syscall.IN_MOVE_SELF | syscall.IN_ONLYDIR | syscall.IN_DONT_FOLLOW | syscall.IN_EXCL_UNLINK

type wdEntry struct {
	rel   string
	epoch uint64
}

// inotifyWatcher keeps one inotify watch per indexed directory. When the
// kernel watch limit (fs.inotify.max_user_watches) is reached it stops
// adding watches and the share relies on periodic scans.
type inotifyWatcher struct {
	*hintSet
	f   *os.File
	fd  int
	log *slog.Logger

	mu       sync.Mutex
	byWD     map[int32]wdEntry
	epoch    uint64
	disabled bool
	done     chan struct{}
}

func newWatcher(_ string, log *slog.Logger) (watcher, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	// A non-blocking fd joins the runtime poller, so Close unblocks Read.
	w := &inotifyWatcher{hintSet: newHintSet(), f: os.NewFile(uintptr(fd), "inotify"), fd: fd, log: log,
		byWD: map[int32]wdEntry{}, done: make(chan struct{})}
	go w.loop()
	return w, nil
}

func (w *inotifyWatcher) add(osDir, rel string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.disabled {
		return
	}
	wd, err := syscall.InotifyAddWatch(w.fd, osDir, inotifyMask)
	if err != nil {
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.ENOMEM) {
			w.disabled = true
			w.log.Warn("inotify watch limit reached; relying on periodic scans", "watches", len(w.byWD))
		}
		return
	}
	// The same directory (inode) yields the same wd, so a moved directory
	// is remapped to its new path here.
	w.byWD[int32(wd)] = wdEntry{rel: rel, epoch: w.epoch}
}

func (w *inotifyWatcher) beginEpoch() {
	w.mu.Lock()
	w.epoch++
	w.mu.Unlock()
}

func (w *inotifyWatcher) sweep() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for wd, e := range w.byWD {
		if e.epoch < w.epoch {
			syscall.InotifyRmWatch(w.fd, uint32(wd))
			delete(w.byWD, wd)
		}
	}
}

func (w *inotifyWatcher) close() error {
	err := w.f.Close()
	<-w.done
	return err
}

func (w *inotifyWatcher) loop() {
	defer close(w.done)
	buf := make([]byte, 64<<10)
	for {
		n, err := w.f.Read(buf)
		if err != nil {
			if !errors.Is(err, os.ErrClosed) {
				w.log.Warn("inotify read failed; relying on periodic scans", "err", err)
			}
			return
		}
		for off := 0; off+syscall.SizeofInotifyEvent <= n; {
			wd := int32(binary.NativeEndian.Uint32(buf[off:]))
			mask := binary.NativeEndian.Uint32(buf[off+4:])
			nameLen := int(binary.NativeEndian.Uint32(buf[off+12:]))
			off += syscall.SizeofInotifyEvent + nameLen
			if mask&syscall.IN_Q_OVERFLOW != 0 {
				w.all()
				continue
			}
			w.mu.Lock()
			e, ok := w.byWD[wd]
			if mask&syscall.IN_IGNORED != 0 {
				delete(w.byWD, wd)
			}
			w.mu.Unlock()
			if !ok {
				continue
			}
			switch {
			case mask&(syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF) != 0:
				if e.rel == "" {
					w.all() // the root itself went away
				} else {
					w.dir(parentOf(e.rel))
				}
			case mask&syscall.IN_IGNORED == 0:
				w.dir(e.rel)
			}
		}
	}
}
