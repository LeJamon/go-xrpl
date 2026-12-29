package rpcenv

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type openHeaderBackend struct {
	rpcadapter.Backend
	open *ledger.Ledger
}

func (b openHeaderBackend) GetOpenLedger() *ledger.Ledger                      { return b.open }
func (b openHeaderBackend) GetLedgerBySequence(uint32) (*ledger.Ledger, error) { return b.open, nil }
func (b openHeaderBackend) GetValidatedLedgerIndex() uint32                    { return b.open.Sequence() - 1 }
func (b openHeaderBackend) IsStandalone() bool                                 { return true }
func (b openHeaderBackend) GetServerInfo() query.ServerInfo {
	return query.ServerInfo{Standalone: true}
}

func TestOpenHeaderProjection(t *testing.T) {
	e := New(t)
	alice, gw := jtx.NewAccount("alice"), jtx.NewAccount("gw")
	e.Fund(alice, gw)
	e.Close()
	e.Trust(alice, jtx.USD(gw, 100))
	jtx.RequireTxSuccess(t, e.Submit(offer.OfferCreateXRP(alice, 2_000_000, jtx.USD(gw, 2), false).Build()))
	jtx.RequireTxSuccess(t, e.Submit(offer.OfferCreateXRP(gw, 2_000_000, jtx.USD(gw, 2), true).Build()))
	e.Close()
	parent := e.LastClosedLedger()
	trade, rpcErr := e.RPC("book_changes", map[string]any{"ledger_index": "closed"})
	require.Nil(t, rpcErr)
	require.NotEmpty(t, trade.(map[string]any)["changes"])
	immediate, err := ledger.NewOpen(parent, parent.CloseTime())
	require.NoError(t, err)
	delayed, err := ledger.NewOpen(parent, parent.CloseTime().Add(7*time.Second))
	require.NoError(t, err)
	estimated, err := ledger.NewOpen(parent, parent.CloseTime().Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, estimated.Close(parent.CloseTime().Add(time.Second), header.LCFNoConsensusTime))
	next, err := ledger.NewOpen(estimated, estimated.CloseTime().Add(4*time.Second))
	require.NoError(t, err)
	e.Noop(alice)
	for _, tc := range []struct {
		name       string
		base, open *ledger.Ledger
	}{
		{"immediate", parent, immediate},
		{"pending", parent, e.Ledger()},
		{"delayed", parent, delayed},
		{"estimated", estimated, next},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.Services().Ledger = rpcadapter.NewLedgerServiceAdapter(openHeaderBackend{open: tc.open})
			call := func(method string, args map[string]any) map[string]any {
				t.Helper()
				version := 2
				if method == "ledger_header" {
					version = 1
				}
				result, rpcErr := e.RPCAs(method, args, types.RoleAdmin, version)
				require.Nil(t, rpcErr)
				return result.(map[string]any)
			}
			want := tc.base.Header()
			want.LedgerIndex++
			want.ParentHash, want.ParentCloseTime = want.Hash, want.CloseTime
			response := call("ledger_header", map[string]any{"ledger_index": "current"})
			require.Equal(t, protocol.UpperHex(header.AddRaw(want, false)), response["ledger_data"])
			full := call("ledger", map[string]any{"ledger_index": "current", "full": true})["ledger"].(map[string]any)
			require.Equal(t, handlers.FormatLedgerHash(want.Hash), full["ledger_hash"])
			require.Equal(t, handlers.FormatLedgerHash(want.TxHash), full["transaction_hash"])
			require.Equal(t, handlers.FormatLedgerHash(want.AccountHash), full["account_hash"])
			require.Equal(t, want.CloseFlags, full["close_flags"])
			require.EqualValues(t, want.CloseTimeResolution, full["close_time_resolution"])
			require.Equal(t, protocol.RippleSeconds(want.CloseTime), full["close_time"])
			if want.CloseFlags != 0 {
				require.Equal(t, true, full["close_time_estimated"])
			}
			if tc.open.TxCount() != 0 {
				require.NotEmpty(t, full["transactions"])
			}
			for _, args := range []map[string]any{{"ledger_index": "current", "expand": true}, {"ledger_index": "current", "binary": true}} {
				brief := call("ledger", args)["ledger"].(map[string]any)
				require.Equal(t, false, brief["closed"])
				require.NotContains(t, brief, "ledger_hash")
			}
			for _, args := range []map[string]any{{}, {"ledger_index": "current"}, {"ledger_index": tc.open.Sequence()}} {
				changes := call("book_changes", args)
				require.Equal(t, handlers.FormatLedgerHash(want.Hash), changes["ledger_hash"])
				require.Equal(t, protocol.RippleSeconds(want.CloseTime), changes["ledger_time"])
				require.Equal(t, want.LedgerIndex, changes["ledger_index"])
				require.Equal(t, false, changes["validated"])
				require.Empty(t, changes["changes"])
			}
			args := map[string]any{"ledger_index": "current", "limit": 1, "binary": true}
			page := call("ledger_data", args)
			require.Equal(t, handlers.FormatLedgerHash(want.Hash), page["ledger_hash"])
			require.NotEmpty(t, page["marker"])
			args["marker"] = page["marker"]
			page = call("ledger_data", args)
			require.Equal(t, handlers.FormatLedgerHash(want.Hash), page["ledger_hash"])
			require.NotContains(t, page, "ledger")
		})
	}
}
