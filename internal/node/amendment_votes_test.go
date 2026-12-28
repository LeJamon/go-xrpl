package node

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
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

type voteLedger struct{ *adapter.LedgerServiceAdapter }

func (voteLedger) GetClosedLedgerView() (types.LedgerStateView, error) {
	return emptyAmendmentsView{}, nil
}

func (voteLedger) GetValidatedLedgerView() types.LedgerStateReader {
	return emptyAmendmentsView{}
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
	ledger := voteLedger{adapter.NewLedgerServiceAdapter(svc)}
	check(types.NewTestServiceGraph(types.NewServiceContainer(ledger)))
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
	require.NoError(t, svc.SetAmendmentVote(ctx, up, true))
	require.NoError(t, svc.SetAmendmentVote(ctx, down, false))
	table = load()
	require.NotContains(t, table.Desired(), up)
	require.Contains(t, table.Desired(), down)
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
		ledger := voteLedger{adapter.NewLedgerServiceAdapter(svc)}
		services := types.NewTestServiceGraph(types.NewServiceContainer(ledger))
		id := amendment.FeatureFixBatchV1_2
		done := make(chan error, 1)
		go func() { done <- svc.SetAmendmentVote(context.Background(), id, true) }()
		synctest.Wait()

		// Both RPCs see the veto before either can write the new vote.
		var rpcErrs [2]*rpcerrors.RpcError
		for i := range rpcErrs {
			go func() {
				ctx := &types.RpcContext{Context: context.Background(), Services: services, Role: types.RoleAdmin, ApiVersion: types.ApiVersion1}
				_, rpcErrs[i] = (&handlers.FeatureMethod{}).Handle(ctx, json.RawMessage(`{"feature":"fixBatchV1_2","vetoed":false}`))
			}()
		}
		synctest.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		canceled := make(chan error, 1)
		go func() { canceled <- svc.SetAmendmentVote(ctx, id, false) }()
		synctest.Wait()
		cancel()
		cancelErr := <-canceled
		stillVetoed := table.IsVetoed(id)
		close(store.release)
		synctest.Wait()

		require.NoError(t, <-done)
		for _, rpcErr := range rpcErrs {
			require.Nil(t, rpcErr)
		}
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
