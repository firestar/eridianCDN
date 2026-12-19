//go:build !linux && !windows

package inventory

import (
	"errors"
	"log/slog"
)

func newWatcher(string, *slog.Logger) (watcher, error) {
	return nil, errors.New("change notifications not supported on this platform")
}
