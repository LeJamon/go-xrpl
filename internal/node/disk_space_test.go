package node

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/stretchr/testify/require"
)

func TestDiskMonitorStopsNetworkedNodeOnLowSpace(t *testing.T) {
	const low, enough = minFreeDiskSpace - 1, minFreeDiskSpace
	for _, tc := range []struct {
		name       string
		cfg        config.Config
		standalone bool
		free       map[string]uint64
		stops      bool
	}{
		{"enough space", config.Config{DatabasePath: "/db"}, false, map[string]uint64{"/db": enough}, false},
		{"low database path", config.Config{DatabasePath: "/db"}, false, map[string]uint64{"/db": low}, true},
		{"standalone", config.Config{DatabasePath: "/db"}, true, map[string]uint64{"/db": low}, false},
		{"in memory", config.Config{}, false, nil, false},
		{
			"low node store volume",
			config.Config{DatabasePath: "/db", NodeDB: config.NodeDBConfig{Path: "/fast/nodes"}},
			false, map[string]uint64{"/db": enough, "/fast/nodes": low}, true,
		},
		{
			"retired base directory",
			config.Config{DatabasePath: "/db", NodeDB: config.NodeDBConfig{Path: "/fast/nodes"}},
			false, map[string]uint64{"/db": enough, "/fast": low}, true,
		},
		{"unknown space", config.Config{DatabasePath: "/db"}, false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				interval := 10
				tc.cfg.SweepInterval = &interval
				r := newNodeRuntime(t.Context(), &tc.cfg, "", tc.standalone, service.StartupConfig{}, xrpllog.Discard(), xrpllog.Discard(), RunOptions{})
				r.transports = &boundRPCTransports{}
				r.diskFree = func(path string) (uint64, error) {
					if free, ok := tc.free[path]; ok {
						return free, nil
					}
					return 0, fs.ErrNotExist
				}
				require.NoError(t, r.start())
				defer r.stopRuntime()
				require.Empty(t, r.shutdownCh)
				time.Sleep(25 * time.Second)
				synctest.Wait()
				if tc.stops {
					require.Len(t, r.shutdownCh, 1)
				} else {
					require.Empty(t, r.shutdownCh)
				}
			})
		})
	}
}

type recordingLogger struct {
	xrpllog.Logger
	mu   sync.Mutex
	info []string
}

func (l *recordingLogger) Info(msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.info = append(l.info, msg)
}

func TestNodeStoreLogsThroughNodeLogger(t *testing.T) {
	cfg := &config.Config{NodeDB: config.NodeDBConfig{Path: filepath.Join(t.TempDir(), "nodes")}}
	log := &recordingLogger{Logger: xrpllog.Discard()}
	for range 2 {
		db, _, err := setupStorage(t.Context(), cfg, log, nil)
		require.NoError(t, err)
		require.NoError(t, db.Close())
	}
	fromPebble := slices.DeleteFunc(log.info, func(msg string) bool { return msg == "Storage initialized" })
	require.NotEmpty(t, fromPebble)
}

func TestNodeStoreFatalErrorEndsProcess(t *testing.T) {
	const child = "GOXRPL_TEST_NODE_STORE_FATAL"
	if os.Getenv(child) != "" {
		pebbleLogger{xrpllog.Discard()}.Fatalf("commit failed: %s", "disk full")
		return
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestNodeStoreFatalErrorEndsProcess$")
	cmd.Env = append(os.Environ(), child+"=1")
	var exit *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exit)
	require.Equal(t, 1, exit.ExitCode())
}
