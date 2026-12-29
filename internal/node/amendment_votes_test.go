package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus/amendmentvote"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

type emptyAmendmentsView struct{ types.LedgerStateView }

func (emptyAmendmentsView) Read(keylet.Keylet) ([]byte, error) {
	return pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{})
}

type voteLedger struct {
	*adapter.LedgerServiceAdapter
	closed, validated types.LedgerStateView
}

func newVoteLedger(svc *service.Service) *voteLedger {
	return &voteLedger{adapter.NewLedgerServiceAdapter(svc), emptyAmendmentsView{}, emptyAmendmentsView{}}
}

func (v *voteLedger) GetClosedLedgerView() (types.LedgerStateView, error) {
	return v.closed, nil
}

func (v *voteLedger) GetLedgerViewByShortcut(_ context.Context, shortcut string) (types.LedgerStateView, types.LedgerReader, error) {
	if shortcut != "validated" {
		panic("feature queried " + shortcut)
	}
	return v.validated, nil, nil
}

func withVoteLedger(t *testing.T, path string, votes config.AmendmentsConfig, check func(*types.ServiceGraph)) {
	t.Helper()
	cfg := &config.Config{DatabasePath: path, Amendments: votes}
	_, repo, err := setupStorage(t.Context(), cfg, xrpllog.Discard(), nil)
	require.NoError(t, err)
	if repo != nil {
		defer func() { require.NoError(t, repo.Close()) }()
	}
	table, err := buildTable(t.Context(), votes, repo, xrpllog.Discard())
	require.NoError(t, err)
	svc, err := service.New(service.Config{Table: table, RelationalDB: repo})
	require.NoError(t, err)
	ledger := newVoteLedger(svc)
	check(types.NewTestServiceGraph(types.NewServiceContainer(ledger)))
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
				require.False(t, table.IsEnabled(id))
				require.False(t, table.IsEnabled(unknown))
			}
			_, err = svc.AcceptConsensusResult(t.Context(), tip, blobs, nil, at, true)
			require.NoError(t, err)
			tip = svc.GetClosedLedger()
			if seq == 257 {
				svc.SetValidatedLedgerAt(seq, tip.Hash(), at)
				require.False(t, table.IsEnabled(id))
				require.False(t, table.IsEnabled(unknown))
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
	require.True(t, table.IsEnabled(id))
	require.True(t, table.IsEnabled(unknown))
	services := types.NewTestServiceGraph(types.NewServiceContainer(adapter.NewLedgerServiceAdapter(svc)))
	method := &handlers.FeatureMethod{}
	admin := &types.RpcContext{Context: t.Context(), Services: services, Role: types.RoleAdmin, ApiVersion: types.ApiVersion2}
	vote, rpcErr := method.Handle(admin, json.RawMessage(`{"feature":"","vetoed":false}`))
	require.Nil(t, rpcErr)
	require.True(t, table.IsUpVoted(unknown))
	require.Equal(t, map[string]any{
		protocol.Hash256Hex(unknown): map[string]any{"enabled": true, "supported": false},
	}, vote)
	for _, validated := range []bool{false, true} {
		if validated {
			svc.SetValidatedLedgerAt(513, tip.Hash(), tip.CloseTime())
			require.EqualValues(t, 513, svc.GetValidatedLedgerIndex())
		}
		for _, role := range []types.Role{types.RoleGuest, types.RoleAdmin} {
			ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: role, ApiVersion: types.ApiVersion2}
			info := map[string]any{"name": "fixBatchV1_2", "enabled": true, "supported": true}
			want := map[string]any{hash: info}
			if !validated {
				want["majority"] = protocol.ToRippleTime(since)
			}
			entry, rpcErr := method.Handle(ctx, json.RawMessage(`{"feature":"fixBatchV1_2"}`))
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

func TestAmendmentVoteRestart(t *testing.T) {
	const historical = "fixNFTokenDirV1"
	const hash = "0285B7E5E08E1A8E4C15636F0591D87F73CB6A7B6452A932AD72BBC8E5D1CBE3"
	require.Equal(t, hash, protocol.Hash256Hex(amendment.FeatureFixNFTokenDirV1))
	const supported = "fixBatchV1_2"
	initial := config.AmendmentsConfig{Upvote: []string{historical}, Veto: []string{supported}}
	empty := config.AmendmentsConfig{}
	seeded := expectedVotes{historical: true, supportedVeto: true}
	afterVeto := expectedVotes{supportedVeto: true}
	for _, tc := range []struct {
		name           string
		first, restart config.AmendmentsConfig
		veto           bool
		want           expectedVotes
	}{
		{"configured votes survive removing config", initial, empty, false, seeded},
		{"veto with original config", initial, initial, true, afterVeto},
		{"veto without config", initial, empty, true, afterVeto},
		{"existing empty store ignores config", empty, initial, false, expectedVotes{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			withVoteLedger(t, dir, tc.first, func(services *types.ServiceGraph) {
				if tc.first.IsEmpty() {
					checkFeatureVotes(t, services, expectedVotes{})
					return
				}
				checkFeatureVotes(t, services, seeded)
				if tc.veto {
					ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: types.RoleAdmin, ApiVersion: types.ApiVersion1}
					_, rpcErr := (&handlers.FeatureMethod{}).Handle(ctx, json.RawMessage(`{"feature":"`+hash+`","vetoed":true}`))
					require.Nil(t, rpcErr)
					checkFeatureVotes(t, services, expectedVotes{historical: true, historicalVeto: true, supportedVeto: true})
				}
			})
			withVoteLedger(t, dir, tc.restart, func(services *types.ServiceGraph) {
				checkFeatureVotes(t, services, tc.want)
			})
		})
	}
	t.Run("no database", func(t *testing.T) {
		withVoteLedger(t, "", initial, func(services *types.ServiceGraph) {
			checkFeatureVotes(t, services, seeded)
		})
	})
}

func TestStoredAmendmentVoteNamesAndEligibility(t *testing.T) {
	ctx := t.Context()
	cfg := &config.Config{DatabasePath: t.TempDir()}
	_, repo, err := setupStorage(ctx, cfg, xrpllog.Discard(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()

	up, down := amendment.FeatureDID, amendment.FeatureFixBatchV1_2
	obsolete, unsupported := amendment.FeatureXChainBridge, amendment.FeatureFixNFTokenDirV1
	unknown := [32]byte{1}
	for _, vote := range []relationaldb.AmendmentVoteRecord{
		{Amendment: protocol.Hash256Hex(up), Name: "StoredUp"},
		{Amendment: protocol.Hash256Hex(down), Name: "StoredDown", Vetoed: true},
		{Amendment: protocol.Hash256Hex(obsolete), Name: "StoredObsolete"},
		{Amendment: protocol.Hash256Hex(unsupported), Name: "Ignored", Vetoed: true},
		{Amendment: protocol.Hash256Hex(unknown), Name: "Historical"},
	} {
		require.NoError(t, repo.Amendment().SaveAmendmentVote(ctx, vote))
	}
	load := func() *amendment.Table {
		t.Helper()
		table, err := buildTable(ctx, cfg.Amendments, repo, xrpllog.Discard())
		require.NoError(t, err)
		for id, want := range map[[32]byte]string{
			up: "StoredUp", down: "StoredDown", obsolete: "StoredObsolete", unknown: "Historical",
		} {
			name, found := table.EntryName(id)
			require.True(t, found)
			require.Equal(t, want, name)
		}
		require.NotContains(t, table.EntryIDs(), unsupported)
		require.False(t, table.IsVetoed(unsupported))
		require.False(t, table.IsUpVoted(obsolete))
		require.True(t, table.IsUpVoted(unknown))
		require.NotContains(t, table.Desired(), unknown)
		return table
	}
	table := load()
	require.Contains(t, table.Desired(), up)
	require.NotContains(t, table.Desired(), down)
	svc, err := service.New(service.Config{Table: table, RelationalDB: repo})
	require.NoError(t, err)
	ledger := newVoteLedger(svc)
	services := types.NewTestServiceGraph(types.NewServiceContainer(ledger))
	rpcCtx := &types.RpcContext{Context: ctx, Services: services, Role: types.RoleAdmin, ApiVersion: types.ApiVersion1}
	method := &handlers.FeatureMethod{}
	for id, name := range map[[32]byte]string{
		up: "StoredUp", down: "StoredDown", obsolete: "StoredObsolete", unknown: "Historical",
	} {
		hash := protocol.Hash256Hex(id)
		byName, rpcErr := method.Handle(rpcCtx, json.RawMessage(fmt.Sprintf(`{"feature":%q}`, name)))
		require.Nil(t, rpcErr)
		byID, rpcErr := method.Handle(rpcCtx, json.RawMessage(fmt.Sprintf(`{"feature":%q}`, hash)))
		require.Nil(t, rpcErr)
		require.Equal(t, byName, byID)
		require.Equal(t, name, byName.(map[string]any)[hash].(map[string]any)["name"])
	}
	for _, name := range []string{"DID", "fixBatchV1_2", "XChainBridge", "Ignored", "storedup"} {
		_, rpcErr := method.Handle(rpcCtx, json.RawMessage(fmt.Sprintf(`{"feature":%q}`, name)))
		require.NotNil(t, rpcErr)
		require.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
	}
	vote := func(id [32]byte, vetoed bool) {
		t.Helper()
		params := json.RawMessage(fmt.Sprintf(`{"feature":%q,"vetoed":%t}`, protocol.Hash256Hex(id), vetoed))
		_, rpcErr := (&handlers.FeatureMethod{}).Handle(rpcCtx, params)
		require.Nil(t, rpcErr)
		require.Equal(t, vetoed, table.IsVetoed(id))
	}
	for _, vetoed := range []bool{false, true} {
		result, rpcErr := method.Handle(rpcCtx, json.RawMessage(fmt.Sprintf(`{"feature":"StoredObsolete","vetoed":%t}`, vetoed)))
		require.Nil(t, rpcErr)
		require.Equal(t, "Obsolete", result.(map[string]any)[protocol.Hash256Hex(obsolete)].(map[string]any)["vetoed"])
		require.False(t, table.IsUpVoted(obsolete))
		require.False(t, table.IsVetoed(obsolete))
	}
	vote(up, true)
	vote(down, false)
	vote(unknown, true)
	vote(unknown, false)
	table = load()
	require.NotContains(t, table.Desired(), up)
	require.Contains(t, table.Desired(), down)
}

func TestStoredVoteSelectorPrecedence(t *testing.T) {
	for _, name := range []string{"0", protocol.Hash256Hex(amendment.FeatureFixBatchV1_2)} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{DatabasePath: t.TempDir()}
			_, repo, err := setupStorage(t.Context(), cfg, xrpllog.Discard(), nil)
			require.NoError(t, err)
			hash := protocol.Hash256Hex(amendment.FeatureDID)
			require.NoError(t, repo.Amendment().SaveAmendmentVote(t.Context(), relationaldb.AmendmentVoteRecord{
				Amendment: hash, Name: name,
			}))
			require.NoError(t, repo.Close())

			withVoteLedger(t, cfg.DatabasePath, cfg.Amendments, func(services *types.ServiceGraph) {
				ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: types.RoleAdmin}
				params := fmt.Sprintf(`{"feature":%q,"Feature":"fixBatchV1_2","vetoed":true,"VETOED":false}`, name)
				result, rpcErr := (&handlers.FeatureMethod{}).Handle(ctx, json.RawMessage(params))
				require.Nil(t, rpcErr)
				require.Contains(t, result, hash)
				require.True(t, services.Ledger().(*voteLedger).Table().IsVetoed(amendment.FeatureDID))
			})
			withVoteLedger(t, cfg.DatabasePath, cfg.Amendments, func(services *types.ServiceGraph) {
				ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: types.RoleAdmin}
				result, rpcErr := (&handlers.FeatureMethod{}).Handle(ctx, json.RawMessage(fmt.Sprintf(`{"feature":%q}`, name)))
				require.Nil(t, rpcErr)
				require.Equal(t, map[string]any{
					"name": name, "supported": true, "enabled": false, "vetoed": true,
				}, result.(map[string]any)[hash])
				require.False(t, services.Ledger().(*voteLedger).Table().IsVetoed(amendment.FeatureFixBatchV1_2))
			})
		})
	}
}

type voteState struct {
	types.LedgerStateView
	data []byte
}

func (v voteState) Read(keylet.Keylet) ([]byte, error) { return v.data, nil }

func TestVoteForRetainedMajority(t *testing.T) {
	path := t.TempDir()
	id := [32]byte{0xad, 0x11}
	hash := protocol.Hash256Hex(id)
	withVoteLedger(t, path, config.AmendmentsConfig{}, func(services *types.ServiceGraph) {
		v := services.Ledger().(*voteLedger)
		ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: types.RoleAdmin}
		data, err := pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{
			Majorities: []pseudo.MajorityEntry{{Amendment: id, CloseTime: 123}},
		})
		require.NoError(t, err)
		v.closed = voteState{data: data}
		method := &handlers.FeatureMethod{}
		byID := json.RawMessage(fmt.Sprintf(`{"feature":%q,"vetoed":false}`, hash))
		_, rpcErr := method.Handle(ctx, byID)
		require.NotNil(t, rpcErr)
		require.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
		require.False(t, v.Table().IsUpVoted(id))

		v.validated, v.closed = v.closed, emptyAmendmentsView{}
		list, rpcErr := method.Handle(ctx, nil)
		require.Nil(t, rpcErr)
		require.Equal(t, map[string]any{"majority": uint32(123)}, list.(map[string]any)["features"].(map[string]any)[hash])
		_, rpcErr = method.Handle(ctx, byID)
		require.NotNil(t, rpcErr)
		require.Equal(t, rpcerrors.RpcBAD_FEATURE, rpcErr.Code)
		require.False(t, v.Table().IsUpVoted(id))

		v.Table().DoValidatedLedger(257, nil, map[[32]byte]uint32{id: 123})
		v.Table().SetLastVote(&amendment.LastVote{
			TrustedValidations: 5, Threshold: 4, Votes: map[[32]byte]int{id: 4},
		})
		result, rpcErr := method.Handle(ctx, json.RawMessage(`{"feature":""}`))
		require.Nil(t, rpcErr)
		require.Equal(t, uint32(123), result.(map[string]any)["majority"])
		require.Equal(t, map[string]any{
			"enabled": false, "supported": false, "vetoed": true,
			"count": 4, "validations": 5, "threshold": 4,
		}, result.(map[string]any)[hash])
		v.validated = voteState{data: []byte{0xff}}
		_, rpcErr = method.Handle(ctx, byID)
		require.NotNil(t, rpcErr)
		require.EqualValues(t, 73, rpcErr.Code)
		require.False(t, v.Table().IsUpVoted(id))

		v.validated = emptyAmendmentsView{}
		v.Table().DoValidatedLedger(513, nil, nil)
		result, rpcErr = method.Handle(ctx, json.RawMessage(`{"feature":"","vetoed":false}`))
		require.Nil(t, rpcErr)
		require.NotContains(t, result, "majority")
		require.True(t, v.Table().IsUpVoted(id))
	})
	withVoteLedger(t, path, config.AmendmentsConfig{}, func(services *types.ServiceGraph) {
		require.True(t, services.Ledger().(*voteLedger).Table().IsUpVoted(id))
	})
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
		ledger := newVoteLedger(svc)
		services := types.NewTestServiceGraph(types.NewServiceContainer(ledger))
		id := amendment.FeatureFixBatchV1_2
		done := make(chan *rpcerrors.RpcError, 4)
		request := func(vetoed bool) {
			ctx := &types.RpcContext{Context: context.Background(), Services: services, Role: types.RoleAdmin, ApiVersion: types.ApiVersion1}
			params := json.RawMessage(fmt.Sprintf(`{"feature":"fixBatchV1_2","vetoed":%t}`, vetoed))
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

func TestAmendmentVoteLoadFailure(t *testing.T) {
	cfg := &config.Config{DatabasePath: t.TempDir()}
	_, repo, err := setupStorage(t.Context(), cfg, xrpllog.Discard(), nil)
	require.NoError(t, err)
	require.NoError(t, repo.Close())

	cfg.Amendments.Upvote = []string{"fixNFTokenDirV1"}
	table, err := buildTable(t.Context(), cfg.Amendments, repo, xrpllog.Discard())
	require.Error(t, err)
	require.Nil(t, table)
}

func TestAmendmentVoteWriteFailure(t *testing.T) {
	cfg := &config.Config{DatabasePath: t.TempDir()}
	_, repo, err := setupStorage(t.Context(), cfg, xrpllog.Discard(), nil)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	table := amendment.NewTable()
	svc, err := service.New(service.Config{Table: table, RelationalDB: repo})
	require.NoError(t, err)
	services := types.NewServiceContainer(newVoteLedger(svc))
	services.RPCDiagnostics = rpc.NewRPCDiagnostics()
	server := rpc.NewServer(rpc.ServerOptions{Services: types.NewTestServiceGraph(services), Timeout: rpcDispatchTimeout})

	_, loopback, err := net.ParseCIDR("127.0.0.1/32")
	require.NoError(t, err)
	ctx := rpc.WithPortContext(t.Context(), &rpc.PortContext{AdminNets: []net.IPNet{*loopback}})
	body := `{"method":"feature","params":[{"feature":"fixBatchV1_2","vetoed":true}]}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)

	var reply struct {
		Result map[string]any `json:"result"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &reply))
	require.Equal(t, "internal", reply.Result["error"])
	require.Equal(t, float64(73), reply.Result["error_code"])
	require.Equal(t, "Internal error.", reply.Result["error_message"])
	stats := services.RPCDiagnostics.Snapshot().Methods["feature"]
	require.Equal(t, uint64(1), stats.Errored)
	require.Zero(t, stats.Finished)
	require.True(t, table.IsVetoed(amendment.FeatureFixBatchV1_2))
}

type expectedVotes struct {
	historical, historicalVeto, supportedVeto bool
}

func checkFeatureVotes(t *testing.T, services *types.ServiceGraph, votes expectedVotes) {
	t.Helper()
	supported := amendment.SupportedFeatures()
	count := len(supported)
	if votes.historical {
		count++
	}
	method := &handlers.FeatureMethod{}
	for _, version := range []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3} {
		for _, role := range []types.Role{types.RoleGuest, types.RoleAdmin} {
			ctx := &types.RpcContext{Context: t.Context(), Services: services, Role: role, ApiVersion: version}
			result, rpcErr := method.Handle(ctx, json.RawMessage(`{}`))
			require.Nil(t, rpcErr)
			features := result.(map[string]any)["features"].(map[string]any)
			require.Equal(t, count, len(features), "version %d role %d", version, role)
			for _, feature := range supported {
				require.Contains(t, features, protocol.Hash256Hex(feature.ID))
			}
			for _, want := range []struct {
				id                        [32]byte
				listed, supported, vetoed bool
			}{
				{amendment.FeatureFixNFTokenDirV1, votes.historical, false, votes.historicalVeto},
				{amendment.FeatureFixBatchV1_2, true, true, votes.supportedVeto},
			} {
				name := amendment.FeatureByID(want.id).Name
				hash := protocol.Hash256Hex(want.id)
				info, ok := features[hash]
				require.Equal(t, want.listed, ok)
				expected := map[string]any{"name": name, "supported": want.supported, "enabled": false}
				if role == types.RoleAdmin {
					expected["vetoed"] = want.vetoed
				}
				if want.listed {
					require.Equal(t, expected, info)
				}
				for _, selector := range []string{name, hash} {
					params := json.RawMessage(fmt.Sprintf(`{"feature":%q}`, selector))
					single, rpcErr := method.Handle(ctx, params)
					if !want.listed {
						require.NotNil(t, rpcErr)
						require.Equal(t, "badFeature", rpcErr.ErrorString)
						require.Equal(t, 40, rpcErr.Code)
						continue
					}
					require.Nil(t, rpcErr)
					require.Equal(t, map[string]any{hash: expected}, single)
				}
			}
		}
	}
}
