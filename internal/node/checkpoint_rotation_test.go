package node

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/stretchr/testify/require"
)

func startRotationRuntime(t *testing.T, cfg *config.Config, mode service.StartupMode) (*nodeRuntime, *checkpointLogBuffer, func()) {
	t.Helper()
	logs, logger := checkpointShutdownTestLogger()
	ctx, cancel := context.WithCancelCause(t.Context())
	r := &nodeRuntime{
		ctx: ctx, cancel: cancel, appConfig: cfg, standalone: true,
		startup: service.StartupConfig{Mode: mode}, rootLogger: logger, serverLog: logger,
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			if r.stopSampler != nil {
				r.stopSampler()
			}
			cancel(nil)
			require.NoError(t, r.shutdownWithin(progressTimeout))
		})
	}
	t.Cleanup(stop)
	require.NoError(t, r.configureStorage())
	require.NoError(t, r.configureLedger())
	return r, logs, stop
}

func TestCheckpointRecertificationAcrossOnlineDeleteAndRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		NetworkID:    config.NetworkID{Set: true, ID: 0},
		NodeSize:     "small",
		DatabasePath: filepath.Join(dir, "relational"),
		NodeDB: config.NodeDBConfig{
			Path: filepath.Join(dir, "nodes"), OnlineDelete: 4, FastLoad: true, EarliestSeq: 32570,
		},
	}
	start := func(mode service.StartupMode, checkpoint bool) (*nodeRuntime, func()) {
		r, logs, stop := startRotationRuntime(t, cfg, mode)
		if checkpoint {
			require.Contains(t, logs.String(), "Fast-load checkpoint accepted")
		} else {
			require.NotContains(t, logs.String(), "Fast-load checkpoint accepted")
		}
		return r, stop
	}

	writer, stopWriter := start(service.StartupFresh, false)
	_, err := writer.ledger.AcceptLedger(t.Context())
	require.NoError(t, err)
	stopWriter()

	runtime, stopRuntime := start(service.StartupNormal, true)
	require.NoError(t, runtime.configureMaintenance())
	durable := runtime.nodeStore.(nodestore.DurableSnapshotDatabase)
	before, err := durable.DurableFingerprint(t.Context())
	require.NoError(t, err)
	initialSeq := runtime.ledger.GetValidatedLedgerIndex()
	runtime.rotator.Notify(initialSeq)
	require.Eventually(t, func() bool {
		return runtime.services.AdvisoryDeleteState.GetLastRotated() == initialSeq
	}, progressTimeout, 10*time.Millisecond)
	for range 8 {
		seq, err := runtime.ledger.AcceptLedger(t.Context())
		require.NoError(t, err)
		runtime.ledger.FlushPersists()
		runtime.rotator.Notify(seq)
		if (seq-initialSeq)%4 == 0 {
			require.Eventually(t, func() bool {
				return runtime.services.AdvisoryDeleteState.GetLastRotated() == seq
			}, progressTimeout, 10*time.Millisecond)
		}
	}
	after, err := durable.DurableFingerprint(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	require.Positive(t, runtime.rotator.MinimumOnline())
	require.Equal(t, runtime.rotator.MinimumOnline(), runtime.nodeFamily.MinimumLedgerSeq())
	require.Less(t, runtime.nodeFamily.MinimumLedgerSeq(), uint32(cfg.NodeDB.EarliestSeq))
	require.Eventually(t, func() bool {
		root, release, available, err := runtime.ledger.AcquireValidatedStateBase(t.Context())
		if release != nil {
			release()
		}
		return err == nil && available && root == runtime.ledger.GetValidatedLedger().Header().AccountHash
	}, progressTimeout, 10*time.Millisecond)
	want := runtime.ledger.GetValidatedLedger().Hash()
	stopRuntime()

	restarted, stopRestarted := start(service.StartupNormal, true)
	require.Equal(t, want, restarted.ledger.GetValidatedLedger().Hash())
	restarted.prepareFastLoadCheckpoint = func(context.Context) (bool, error) { return false, nil }
	stopRestarted()
	consumed, stopConsumed := start(service.StartupNormal, false)
	require.Equal(t, want, consumed.ledger.GetValidatedLedger().Hash())
	stopConsumed()
}

func TestOnlineDeleteKeepsLastRotatedLedgerReadable(t *testing.T) {
	const cacheSize = 4
	for _, interval := range []uint32{cacheSize, 2 * cacheSize} {
		t.Run(fmt.Sprintf("online_delete=%d", interval), func(t *testing.T) {
			dir := t.TempDir()
			ledgerCacheSize := cacheSize
			cfg := &config.Config{
				NetworkID:       config.NetworkID{Set: true, ID: 0},
				NodeSize:        "small",
				LedgerCacheSize: &ledgerCacheSize,
				DatabasePath:    filepath.Join(dir, "relational"),
				NodeDB:          config.NodeDBConfig{Path: filepath.Join(dir, "nodes"), OnlineDelete: int(interval), FastLoad: true},
			}
			runtime, _, stopRuntime := startRotationRuntime(t, cfg, service.StartupFresh)
			require.NoError(t, runtime.configureMaintenance())
			env := jtx.NewTestEnv(t)
			env.SetVerifySignatures(true)
			master := jtx.MasterAccount()

			type contents struct{ state, txs map[[32]byte][]byte }
			read := func(l *ledger.Ledger) contents {
				t.Helper()
				got := contents{state: make(map[[32]byte][]byte), txs: make(map[[32]byte][]byte)}
				require.NoError(t, l.ForEach(func(key [32]byte, data []byte) bool {
					got.state[key] = bytes.Clone(data)
					return true
				}))
				require.NoError(t, l.ForEachTransaction(func(hash [32]byte, data []byte) bool {
					got.txs[hash] = bytes.Clone(data)
					return true
				}))
				return got
			}
			var txSequence uint32
			closeLedger := func() *ledger.Ledger {
				t.Helper()
				txSequence++
				destination := jtx.NewAccount(fmt.Sprintf("destination-%d", txSequence%5))
				txn := payment.Pay(master, destination, 100_000_000).Fee(10).Sequence(txSequence).Build()
				env.SignWith(txn, master)
				blob, err := tx.SerializeTransaction(txn)
				require.NoError(t, err)
				parsed, err := tx.ParseFromBinary(blob)
				require.NoError(t, err)
				result, err := runtime.ledger.SubmitTransaction(parsed, blob, false)
				require.NoError(t, err)
				require.True(t, result.Applied)
				_, err = runtime.ledger.AcceptLedger(t.Context())
				require.NoError(t, err)
				runtime.ledger.FlushPersists()
				return runtime.ledger.GetValidatedLedger()
			}
			rotate := func(seq uint32) {
				t.Helper()
				runtime.rotator.Notify(seq)
				require.Eventually(t, func() bool {
					return runtime.services.AdvisoryDeleteState.GetLastRotated() == seq
				}, progressTimeout, 10*time.Millisecond)
			}

			lastRotated := closeLedger()
			want := read(lastRotated)
			require.Len(t, want.txs, 1)
			rotate(lastRotated.Sequence())
			for range 4 {
				for range interval - 1 {
					closeLedger()
				}
				validated := closeLedger()
				rotate(validated.Sequence())

				require.Equal(t, lastRotated.Sequence()+1, runtime.rotator.MinimumOnline())
				require.Equal(t,
					fmt.Sprintf("%d-%d", lastRotated.Sequence(), validated.Sequence()),
					runtime.ledger.GetServerInfo().CompleteLedgers)
				oldest, err := runtime.ledger.GetLedgerBySequence(lastRotated.Sequence())
				require.NoError(t, err)
				require.Equal(t, lastRotated.Hash(), oldest.Hash())
				require.Equal(t, want, read(oldest))

				lastRotated, want = validated, read(validated)
			}
			boundarySeq := runtime.rotator.MinimumOnline() - 1
			boundary, err := runtime.ledger.GetLedgerBySequence(boundarySeq)
			require.NoError(t, err)
			boundaryHash := boundary.Hash()
			boundaryContents := read(boundary)
			stopRuntime()

			restarted, _, stopRestarted := startRotationRuntime(t, cfg, service.StartupNormal)
			require.NoError(t, restarted.configureMaintenance())
			restored, err := restarted.ledger.GetLedgerBySequence(boundarySeq)
			require.NoError(t, err)
			require.Equal(t, boundaryHash, restored.Hash())
			require.True(t, restored.IsValidated())
			require.Equal(t, fmt.Sprintf("%d,%d", boundarySeq, lastRotated.Sequence()),
				restarted.ledger.GetServerInfo().CompleteLedgers)
			require.True(t, restarted.ledger.HasCompleteLedgerHash(boundarySeq, boundaryHash))
			require.Equal(t, boundaryContents, read(restored))
			_, err = restarted.ledger.GetLedgerBySequence(boundarySeq - 1)
			require.ErrorIs(t, err, svcerr.ErrLedgerNotFound)
			stopRestarted()

			filled, _, _ := startRotationRuntime(t, cfg, service.StartupNormal)
			require.NoError(t, filled.configureMaintenance())
			require.True(t, filled.ledger.FillStoredHistory(t.Context(), lastRotated.Sequence()-1))
			require.Eventually(t, func() bool {
				return filled.ledger.HasCompleteLedger(boundarySeq)
			}, progressTimeout, 10*time.Millisecond)
			require.Equal(t, fmt.Sprintf("%d-%d", boundarySeq, lastRotated.Sequence()),
				filled.ledger.GetServerInfo().CompleteLedgers)
			restored, err = filled.ledger.GetLedgerBySequence(boundarySeq)
			require.NoError(t, err)
			require.Equal(t, boundaryContents, read(restored))
		})
	}
}
