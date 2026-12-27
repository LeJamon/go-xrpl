package node

import (
	"context"
	"encoding/hex"
	"net"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/stretchr/testify/require"
)

func TestRunWithOptionsStandaloneReadyThenStopping(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), progressTimeout)
	defer cancel()
	var events []string

	err := RunWithOptions(
		ctx,
		&config.Config{
			Resources: config.ResourcesConfig{MemoryMB: 2048},
			NetworkID: config.NetworkID{Set: true, ID: 0},
			NodeDB:    config.NodeDBConfig{Path: filepath.Join(t.TempDir(), "node-store")},
			Ports: map[string]config.PortConfig{
				"http": {IP: "127.0.0.1", Port: 0, Protocol: "http"},
			},
		},
		"",
		true,
		service.StartupConfig{},
		xrpllog.Discard(),
		xrpllog.Discard(),
		RunOptions{
			Ready: func() {
				events = append(events, "ready")
				cancel()
			},
			Stopping: func() {
				events = append(events, "stopping")
			},
		},
	)

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"ready", "stopping"}, events)
}

func TestRunWithOptionsBindFailureSuppressesReadyAndClosesStorage(t *testing.T) {
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = reserved.Close() })
	_, portText, err := net.SplitHostPort(reserved.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)

	cfg := &config.Config{
		Resources: config.ResourcesConfig{MemoryMB: 2048},
		NetworkID: config.NetworkID{Set: true, ID: 0},
		NodeDB:    config.NodeDBConfig{Path: filepath.Join(t.TempDir(), "node-store")},
		Ports: map[string]config.PortConfig{
			"http": {IP: "127.0.0.1", Port: port, Protocol: "http"},
		},
	}
	var ready, stopping bool
	ctx, cancel := context.WithTimeout(context.Background(), progressTimeout)
	defer cancel()
	err = RunWithOptions(
		ctx,
		cfg,
		"",
		true,
		service.StartupConfig{},
		xrpllog.Discard(),
		xrpllog.Discard(),
		RunOptions{
			Ready:    func() { ready = true },
			Stopping: func() { stopping = true },
		},
	)

	require.ErrorContains(t, err, "listen on")
	var listenErr *net.OpError
	require.ErrorAs(t, err, &listenErr)
	require.False(t, ready)
	require.True(t, stopping)
	require.NoError(t, reserved.Close())

	reopened, repo, reopenErr := setupStorage(context.Background(), cfg, xrpllog.Discard(), nil)
	require.NoError(t, reopenErr)
	require.Nil(t, repo)
	require.NotNil(t, reopened)
	require.NoError(t, reopened.Close())
}

func TestStandaloneSubmitReportsBroadcast(t *testing.T) {
	r := newNodeRuntime(t.Context(), &config.Config{
		NetworkID: config.NetworkID{Set: true, ID: 0},
	}, "", true, service.StartupConfig{}, xrpllog.Discard(), xrpllog.Discard(), RunOptions{})
	t.Cleanup(func() {
		r.stopRuntime()
		require.NoError(t, r.shutdownWithin(progressTimeout))
	})
	require.NoError(t, r.configureStorage())
	require.NoError(t, r.configureLedger())
	require.NoError(t, r.configureMaintenance())
	require.NoError(t, r.configureConsensus())
	t.Cleanup(r.stopTransactionIngressMetrics)

	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	txn := payment.Pay(master, jtx.NewAccount("standalone-relay"), 100_000_000).Sequence(1).Build()
	env.SignWith(txn, master)
	blob, err := tx.SerializeTransaction(txn)
	require.NoError(t, err)
	result, err := r.ledgerAdapter.SubmitTransaction(nil, hex.EncodeToString(blob))
	require.NoError(t, err)
	require.True(t, result.Applied, "payment returned %s", result.EngineResult)
	require.True(t, result.Broadcast)
}

func TestRuntimeNetworkRetentionFloor(t *testing.T) {
	dir := t.TempDir()
	r := newNodeRuntime(t.Context(), &config.Config{
		NetworkID: config.NetworkID{Set: true, ID: 0},
		NodeDB: config.NodeDBConfig{
			Path: filepath.Join(dir, "nodes"), EarliestSeq: 32570, OnlineDelete: 512,
		},
	}, "", false, service.StartupConfig{}, xrpllog.Discard(), xrpllog.Discard(), RunOptions{})
	t.Cleanup(func() {
		r.stopRuntime()
		require.NoError(t, r.shutdownWithin(progressTimeout))
		if r.stopSHAMapMetrics != nil {
			r.stopSHAMapMetrics()
		}
		if r.stopNodeStoreMetrics != nil {
			r.stopNodeStoreMetrics()
		}
	})
	require.NoError(t, r.configureStorage())
	require.NoError(t, r.configureLedger())
	require.NoError(t, r.configureMaintenance())
	require.NotNil(t, r.rotator)
	require.Equal(t, uint32(32570), r.retentionFloor())

	require.NoError(t, r.rotator.SetMinimumOnlineFloor(32580))
	require.Equal(t, uint32(32580), r.retentionFloor())
}
