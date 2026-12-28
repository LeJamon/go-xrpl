package node

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/cockroachdb/pebble/vfs"
)

const minFreeDiskSpace = 512 << 20

// Pebble ends the process when a commit fails, so stop while it can still close.
func (r *nodeRuntime) startDiskMonitor() {
	if r.standalone {
		return
	}
	var paths []string
	for _, path := range []string{r.appConfig.LocalStateDir(), r.appConfig.NodeDB.Path} {
		if path != "" {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return
	}
	r.stopDiskMonitor = startTicker(r.appConfig.ResolvedSweepInterval(), func() {
		for _, path := range paths {
			r.checkDiskSpace(path)
		}
	})
}

func (r *nodeRuntime) checkDiskSpace(path string) {
	available, err := r.diskFree(path)
	if errors.Is(err, fs.ErrNotExist) {
		// Rotations retire the configured directory and keep its siblings.
		available, err = r.diskFree(filepath.Dir(path))
	}
	if err != nil {
		r.serverLog.Warn("Free disk space is unknown", "path", path, "err", err)
		return
	}
	if available < minFreeDiskSpace {
		r.serverLog.Error("Stopping the server: remaining free disk space is less than 512MB",
			"path", path, "available_bytes", available)
		select {
		case r.shutdownCh <- struct{}{}:
		default:
		}
	}
}

func freeDiskSpace(path string) (uint64, error) {
	usage, err := vfs.Default.GetDiskUsage(path)
	return usage.AvailBytes, err
}

type pebbleLogger struct{ log xrpllog.Logger }

func (l pebbleLogger) Infof(format string, args ...any) {
	l.log.Info(fmt.Sprintf(format, args...))
}

func (l pebbleLogger) Errorf(format string, args ...any) {
	l.log.Error(fmt.Sprintf(format, args...))
}

func (l pebbleLogger) Fatalf(format string, args ...any) {
	l.log.Fatal(fmt.Sprintf(format, args...))
	os.Exit(1)
}
