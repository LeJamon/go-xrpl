package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

func TestSetupStorageAllowsUnconfiguredRelationalDatabase(t *testing.T) {
	db, repo, err := setupStorage(context.Background(), &config.Config{}, xrpllog.Discard(), nil)
	require.NoError(t, err)
	require.Nil(t, db)
	require.Nil(t, repo)
}

func TestFreshStandaloneFeatureVotes(t *testing.T) {
	table := amendment.NewTable()
	table.UpVote(amendment.FeatureDID)
	svc, err := service.New(service.Config{
		Startup:       service.StartupConfig{Mode: service.StartupFresh},
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
		Table:         table,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	require.EqualValues(t, 2, svc.GetValidatedLedger().Sequence())
	services := types.NewTestServiceGraph(types.NewServiceContainer(adapter.NewLedgerServiceAdapter(svc)))
	method := &handlers.FeatureMethod{}
	for _, role := range []types.Role{types.RoleGuest, types.RoleAdmin} {
		ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: role, ApiVersion: types.ApiVersion2}
		list, rpcErr := method.Handle(ctx, json.RawMessage(`{}`))
		require.Nil(t, rpcErr)
		features := list.(map[string]any)["features"].(map[string]any)
		for _, id := range [][32]byte{amendment.FeatureFixBatchV1_2, amendment.FeatureDID} {
			name := amendment.FeatureByID(id).Name
			hash := protocol.Hash256Hex(id)
			want := map[string]any{"name": name, "enabled": true, "supported": true}
			require.Equal(t, want, features[hash])
			entry, rpcErr := method.Handle(ctx, json.RawMessage(fmt.Sprintf(`{"feature":%q}`, name)))
			require.Nil(t, rpcErr)
			require.Equal(t, map[string]any{hash: want}, entry)
		}
	}
}

func TestFeatureVoteRetainsStoredAlias(t *testing.T) {
	r := newNodeRuntime(t.Context(), &config.Config{
		NetworkID:    config.NetworkID{Set: true, ID: 0},
		DatabasePath: t.TempDir(),
	}, "", true, service.StartupConfig{}, xrpllog.Discard(), xrpllog.Discard(), RunOptions{})
	t.Cleanup(func() {
		r.stopRuntime()
		require.NoError(t, r.shutdownWithin(progressTimeout))
	})
	require.NoError(t, r.configureStorage())
	vote := relationaldb.AmendmentVoteRecord{
		Amendment: protocol.Hash256Hex(amendment.FeatureDID),
		Name:      protocol.Hash256Hex(amendment.FeatureAMM),
		Vetoed:    true,
	}
	require.NoError(t, r.repo.Amendment().SaveAmendmentVote(t.Context(), vote))
	require.NoError(t, r.configureLedger())

	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin,
		Services: types.NewTestServiceGraph(types.NewServiceContainer(adapter.NewLedgerServiceAdapter(r.ledger))),
	}
	result, rpcErr := (&handlers.FeatureMethod{}).Handle(ctx, json.RawMessage(
		`{"feature":"`+vote.Name+`","Feature":"AMM","vetoed":false,"Vetoed":true}`))
	require.Nil(t, rpcErr)
	require.Contains(t, result, vote.Amendment)
	votes, err := r.repo.Amendment().LoadAmendmentVotes(t.Context())
	require.NoError(t, err)
	vote.Vetoed = false
	require.Equal(t, []*relationaldb.AmendmentVoteRecord{&vote}, votes)
}

func TestSetupStorageRejectsUnavailablePostgreSQL(t *testing.T) {
	cfg := &config.Config{
		DatabasePath: "postgres://127.0.0.1:1/xrpl?connect_timeout=1",
	}

	started := time.Now()
	db, repo, err := setupStorage(context.Background(), cfg, xrpllog.Discard(), nil)
	require.ErrorContains(t, err, "initialize PostgreSQL database")
	require.Less(t, time.Since(started), 5*time.Second)
	require.Nil(t, db)
	require.Nil(t, repo)
}

func TestSetupStorageRejectsInvalidSQLitePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(path, []byte("occupied"), 0o600))

	db, repo, err := setupStorage(context.Background(), &config.Config{DatabasePath: path}, xrpllog.Discard(), nil)
	require.ErrorContains(t, err, "initialize SQLite database")
	require.Nil(t, db)
	require.Nil(t, repo)
}

func TestSetupStorageClosesNodeStoreWhenRelationalStorageFails(t *testing.T) {
	root := t.TempDir()
	nodeStorePath := filepath.Join(root, "node-store")
	databasePath := filepath.Join(root, "not-a-directory")
	require.NoError(t, os.WriteFile(databasePath, []byte("occupied"), 0o600))
	cfg := &config.Config{
		NodeDB:       config.NodeDBConfig{Path: nodeStorePath},
		DatabasePath: databasePath,
	}

	db, repo, err := setupStorage(context.Background(), cfg, xrpllog.Discard(), nil)
	require.ErrorContains(t, err, "initialize SQLite database")
	require.Nil(t, db)
	require.Nil(t, repo)

	cfg.DatabasePath = ""
	reopened, _, err := setupStorage(context.Background(), cfg, xrpllog.Discard(), nil)
	require.NoError(t, err)
	require.NoError(t, reopened.Close())
}

func TestSetupStorageHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	nodeStorePath := filepath.Join(t.TempDir(), "node-store")

	db, repo, err := setupStorage(ctx, &config.Config{
		NodeDB:       config.NodeDBConfig{Path: nodeStorePath},
		DatabasePath: "postgres://127.0.0.1:1/xrpl?connect_timeout=30",
	}, xrpllog.Discard(), nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, db)
	require.Nil(t, repo)
	_, statErr := os.Stat(nodeStorePath)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestRunDoesNotBindRPCWhenRelationalStorageFails(t *testing.T) {
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := reserved.Addr().String()
	require.NoError(t, reserved.Close())
	_, portText, err := net.SplitHostPort(address)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)

	databasePath := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(databasePath, []byte("occupied"), 0o600))
	cfg := &config.Config{
		DatabasePath: databasePath,
		Ports: map[string]config.PortConfig{
			"rpc": {IP: "127.0.0.1", Port: port, Protocol: "http"},
		},
	}

	err = Run(
		context.Background(),
		cfg,
		"",
		true,
		service.StartupConfig{},
		xrpllog.Discard(),
		xrpllog.Discard(),
	)
	require.ErrorContains(t, err, "initialize SQLite database")

	rebound, err := net.Listen("tcp", address)
	require.NoError(t, err)
	require.NoError(t, rebound.Close())
}
