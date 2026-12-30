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
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/adaptor"
	"github.com/LeJamon/go-xrpl/internal/consensus/amendmentvote"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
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

func TestFeatureVoteBeforeActivationQuorum(t *testing.T) {
	all.RegisterAll()
	id := amendment.FeatureFixBatchV1_2
	unknown := [32]byte{0xac}
	hash := protocol.Hash256Hex(id)
	table := amendment.NewTable()
	table.UpVote(id)
	cfg := genesis.DefaultConfig()
	cfg.Amendments = [][32]byte{amendment.FeatureXRPFees, amendment.FeatureFixPreviousTxnID}
	svc, err := service.New(service.Config{GenesisConfig: cfg, Table: table})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	a := adaptor.New(adaptor.Config{LedgerService: svc, Table: table})
	a.SetOperatingMode(consensus.OpModeFull)
	var modes []consensus.OperatingMode
	a.SetOnOperatingModeChange(func(mode consensus.OperatingMode) {
		require.EqualValues(t, 513, svc.GetClosedLedgerIndex())
		modes = append(modes, mode)
	})
	g, err := genesis.Create(cfg)
	require.NoError(t, err)
	tip, err := ledger.FromGenesis(g.Header, g.StateMap, g.TxMap, drops.DefaultFees())
	require.NoError(t, err)
	since := protocol.FromRippleTime(850_000_000)
	const hold = 14 * 24 * time.Hour
	for seq := uint32(2); seq <= 513; seq++ {
		at := since.Add((time.Duration(seq) - 256) * 10 * time.Second)
		if seq >= 511 {
			at = since.Add(hold + time.Duration(seq-511)*10*time.Second)
		}
		if seq == 257 || seq == 513 {
			in := amendmentvote.Inputs{
				UpcomingSeq: seq, CloseTime: tip.ParentCloseTime(), MajorityTimeout: hold,
				TrustedValidations: 1, Votes: map[[32]byte]int{id: 1},
				Stances: map[[32]byte]amendmentvote.Stance{id: amendmentvote.VoteUp},
			}
			count := 1
			if seq == 513 {
				// The received set can activate an ID with no prior local vote or majority entry.
				in.Votes[unknown] = 1
				in.Stances[unknown] = amendmentvote.VoteUp
				in.Majority = map[[32]byte]time.Time{id: since, unknown: since}
				count = 2
			}
			blobs, err := amendmentvote.DoVoting(in)
			require.NoError(t, err)
			require.Len(t, blobs, count)
			if seq == 513 {
				_, err = svc.AcceptConsensusResultWithPublicationGuard(t.Context(), tip, blobs, nil, at, true, 0,
					func(*ledger.Ledger) (func(), error) { return nil, service.ErrConsensusPublicationStale })
				require.ErrorIs(t, err, service.ErrConsensusPublicationStale)
				require.False(t, svc.IsAmendmentBlocked())
				require.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
				require.Empty(t, modes)
				require.False(t, table.IsEnabled(id))
				require.False(t, table.IsEnabled(unknown))
				require.False(t, table.FeatureSnapshot().IsEnabled(id))
				require.False(t, table.FeatureSnapshot().IsEnabled(unknown))
			}
			_, err = svc.AcceptConsensusResult(t.Context(), tip, blobs, nil, at, true)
			require.NoError(t, err)
			tip = svc.GetClosedLedger()
			if seq == 257 {
				svc.SetValidatedLedgerAt(seq, tip.Hash(), at)
				require.False(t, table.IsEnabled(id))
				require.False(t, table.IsEnabled(unknown))
				require.False(t, table.FeatureSnapshot().IsEnabled(id))
				require.False(t, table.FeatureSnapshot().IsEnabled(unknown))
			}
			continue
		}
		tip, err = ledger.NewOpen(tip, at)
		require.NoError(t, err)
		require.NoError(t, tip.Close(at, 0))
		if seq == 256 || seq == 512 {
			require.NoError(t, svc.SwitchToPreferredLedger(tip))
			svc.SetValidatedLedgerAt(seq, tip.Hash(), at)
		}
	}
	require.EqualValues(t, 512, svc.GetValidatedLedgerIndex())
	require.EqualValues(t, 513, tip.Sequence())
	before := adaptor.WrapLedger(svc.GetValidatedLedger())
	after := adaptor.WrapLedger(tip)
	require.Contains(t, a.GetAmendmentVote(before), id)
	require.NotContains(t, a.GetAmendmentVote(after), id)
	require.True(t, table.NeedValidatedLedger(513))
	require.True(t, svc.IsAmendmentBlocked())
	require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
	require.Equal(t, []consensus.OperatingMode{consensus.OpModeConnected}, modes)
	require.True(t, table.HasUnsupportedEnabled())
	require.True(t, table.FeatureSnapshot().IsEnabled(id))
	require.True(t, table.FeatureSnapshot().IsEnabled(unknown))
	services := types.NewTestServiceGraph(types.NewServiceContainer(adapter.NewLedgerServiceAdapter(svc)))
	method := &handlers.FeatureMethod{}
	admin := &types.RpcContext{Context: t.Context(), Services: services, Role: types.RoleAdmin, ApiVersion: types.ApiVersion2}
	vote, rpcErr := method.Handle(admin, json.RawMessage(`{"feature":"","Feature":"AMM","vetoed":false,"Vetoed":true}`))
	require.Nil(t, rpcErr)
	require.True(t, table.IsUpVoted(unknown))
	require.Equal(t, map[string]any{
		protocol.Hash256Hex(unknown): map[string]any{"enabled": true, "supported": false},
	}, vote)
	for _, validated := range []bool{false, true} {
		if validated {
			svc.SetValidatedLedgerAt(513, tip.Hash(), tip.CloseTime())
			require.Equal(t, []consensus.OperatingMode{consensus.OpModeConnected}, modes)
			require.EqualValues(t, 513, svc.GetValidatedLedgerIndex())
			require.Contains(t, a.GetAmendmentVote(before), id)
			require.NotContains(t, a.GetAmendmentVote(after), id)
			require.True(t, table.IsEnabled(id))
			require.True(t, table.IsEnabled(unknown))
		}
		for _, role := range []types.Role{types.RoleGuest, types.RoleAdmin} {
			ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: role, ApiVersion: types.ApiVersion2}
			info := map[string]any{"name": "fixBatchV1_2", "enabled": true, "supported": true}
			want := map[string]any{hash: info}
			if !validated {
				want["majority"] = protocol.ToRippleTime(since)
			}
			entry, rpcErr := method.Handle(ctx, json.RawMessage(`{"feature":"fixBatchV1_2","Feature":"AMM"}`))
			require.Nil(t, rpcErr)
			require.Equal(t, want, entry)
			list, rpcErr := method.Handle(ctx, nil)
			require.Nil(t, rpcErr)
			if !validated {
				info["majority"] = protocol.ToRippleTime(since)
			}
			require.Equal(t, info, list.(map[string]any)["features"].(map[string]any)[hash])
		}
	}
}

type blockingVoteStore struct {
	relationaldb.RepositoryManager
	relationaldb.AmendmentVoteRepository
	release chan struct{}
	saved   []bool
}

func (s *blockingVoteStore) Amendment() relationaldb.AmendmentVoteRepository {
	return s
}

func (s *blockingVoteStore) SaveAmendmentVote(_ context.Context, vote relationaldb.AmendmentVoteRecord) error {
	if vote.Vetoed {
		<-s.release
	}
	s.saved = append(s.saved, vote.Vetoed)
	return nil
}

func TestConcurrentAmendmentVotesPersistInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockingVoteStore{release: make(chan struct{})}
		table := amendment.NewTable()
		svc, err := service.New(service.Config{Table: table, RelationalDB: store})
		require.NoError(t, err)
		ledger := adapter.NewLedgerServiceAdapter(svc)
		services := types.NewTestServiceGraph(types.NewServiceContainer(ledger))
		id := amendment.FeatureFixBatchV1_2
		done := make(chan *rpcerrors.RpcError, 4)
		request := func(vetoed bool) {
			ctx := &types.RpcContext{Context: context.Background(), Services: services, Role: types.RoleAdmin, ApiVersion: types.ApiVersion1}
			params := json.RawMessage(fmt.Sprintf(`{"feature":"fixBatchV1_2","Feature":"AMM","vetoed":%t,"Vetoed":false}`, vetoed))
			_, rpcErr := (&handlers.FeatureMethod{}).Handle(ctx, params)
			done <- rpcErr
		}
		go request(true)
		synctest.Wait()
		// Even a duplicate veto waits for the first write to finish.
		go request(true)
		synctest.Wait()
		go request(false)
		go request(false)
		synctest.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		canceled := make(chan error, 1)
		go func() { canceled <- svc.SetAmendmentVote(ctx, id, false) }()
		synctest.Wait()
		cancel()
		cancelErr := <-canceled
		stillVetoed := table.IsVetoed(id)
		completed := len(done)
		close(store.release)
		for range 4 {
			require.Nil(t, <-done)
		}
		require.Zero(t, completed)
		require.ErrorIs(t, cancelErr, context.Canceled)
		require.True(t, stillVetoed)
		require.True(t, table.IsUpVoted(id))
		require.Equal(t, []bool{true, false}, store.saved)
	})
}

func TestFeatureVoteWriteFailure(t *testing.T) {
	cfg := &config.Config{DatabasePath: t.TempDir()}
	_, repo, err := setupStorage(t.Context(), cfg, xrpllog.Discard(), nil)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	table := amendment.NewTable()
	svc, err := service.New(service.Config{Table: table, RelationalDB: repo})
	require.NoError(t, err)
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin, ApiVersion: types.ApiVersion2,
		Services: types.NewTestServiceGraph(types.NewServiceContainer(adapter.NewLedgerServiceAdapter(svc))),
	}
	method := &handlers.FeatureMethod{}
	id := amendment.FeatureFixBatchV1_2
	for _, vetoed := range []bool{true, false} {
		params := json.RawMessage(fmt.Sprintf(`{"feature":"fixBatchV1_2","Feature":"DID","vetoed":%t,"Vetoed":%t}`, vetoed, !vetoed))
		response, rpcErr := method.Handle(ctx, params)
		require.Nil(t, response)
		require.NotNil(t, rpcErr)
		require.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		require.True(t, rpcErr.IsHandlerException())
		require.Equal(t, vetoed, table.IsVetoed(id))
		require.Equal(t, !vetoed, table.IsUpVoted(id))
		require.False(t, table.IsVetoed(amendment.FeatureDID))
		require.False(t, table.IsUpVoted(amendment.FeatureDID))

		// The live transition already happened, so a duplicate needs no write.
		response, rpcErr = method.Handle(ctx, params)
		require.Nil(t, rpcErr)
		details := response.(map[string]any)[protocol.Hash256Hex(id)].(map[string]any)
		require.Equal(t, vetoed, details["vetoed"])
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
