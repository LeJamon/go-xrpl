package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	ledgerservice "github.com/LeJamon/go-xrpl/internal/ledger/service"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

type closedLedgerViewService struct {
	*rpcadapter.LedgerServiceAdapter
}

func (s *closedLedgerViewService) GetLedgerByHash([32]byte) (types.LedgerReader, error) {
	return nil, errors.New("closed ledger hash lookup should not be used")
}

func (s *closedLedgerViewService) GetLedgerByHashContext(_ context.Context, _ [32]byte) (types.LedgerReader, error) {
	return nil, errors.New("closed ledger hash lookup should not be used")
}

func TestClosedLedgerSelectorsUseDirectClosedView(t *testing.T) {
	backend, err := ledgerservice.New(ledgerservice.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, backend.Start())
	t.Cleanup(backend.Stop)
	base := rpcadapter.NewLedgerServiceAdapter(backend)
	_, err = backend.AcceptLedger(t.Context())
	require.NoError(t, err)
	closed, err := base.GetClosedLedgerView()
	require.NoError(t, err)

	service := &closedLedgerViewService{LedgerServiceAdapter: base}
	ctx := &types.RpcContext{
		Context:    t.Context(),
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: service}),
	}

	response, rpcErr := (&LedgerClosedMethod{}).Handle(ctx, nil)
	require.Nil(t, rpcErr)
	closedResponse := response.(map[string]any)
	require.Equal(t, closed.(*ledger.Ledger).Sequence(), closedResponse["ledger_index"])

	response, rpcErr = (&LedgerMethod{}).Handle(ctx, json.RawMessage(`{"ledger_index":"closed"}`))
	require.Nil(t, rpcErr)
	ledgerResponse := response.(map[string]any)
	require.Equal(t, closed.(*ledger.Ledger).Sequence(), ledgerResponse["ledger_index"])

	view, meta, rpcErr := resolvePathFindLedger(ctx, types.LedgerSpecifier{LedgerIndex: "closed"}, true)
	require.Nil(t, rpcErr)
	require.Same(t, closed, view)
	require.Equal(t, closed.(*ledger.Ledger).Hash(), meta.hash)
}
