package rpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestLedgerEntryDispatchesEverySelector(t *testing.T) {
	selectors := []string{"index", "account_root", "ripple_state"}
	for _, info := range protocol.LedgerEntryTypes() {
		if info.Deprecated {
			continue
		}
		require.NotEmpty(t, info.RPCName, "active ledger entry type %s must have an RPC selector", info.Name)
		selectors = append(selectors, info.RPCName)
	}

	for _, selector := range selectors {
		t.Run(selector, func(t *testing.T) {
			wantKey := [32]byte{1}
			value := any(hex.EncodeToString(wantKey[:]))

			account := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
			bridgeAccount := "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"

			switch selector {
			case "account", "account_root":
				value = account
				wantKey = keylet.Account(ledgerEntryTestAccountID(t, account)).Key
			case "did":
				value = account
				wantKey = keylet.DID(ledgerEntryTestAccountID(t, account)).Key
			case "mpt_issuance":
				mptID := [24]byte{1}
				value = hex.EncodeToString(mptID[:])
				wantKey = keylet.MPTIssuance(mptID).Key
			case "bridge":
				value = map[string]any{
					"LockingChainDoor":  bridgeAccount,
					"LockingChainIssue": map[string]any{"currency": "XRP"},
					"IssuingChainDoor":  account,
					"IssuingChainIssue": map[string]any{
						"currency": "USD",
						"issuer":   account,
					},
				}
				wantKey = keylet.Bridge(ledgerEntryTestAccountID(t, bridgeAccount), keylet.CurrencyBytes("XRP")).Key
			}

			mock := newMockLedgerEntryService()
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion2,
				Services:   newLedgerEntryTestServices(mock),
			}
			request := map[string]any{
				selector:       value,
				"ledger_index": "validated",
			}
			if selector == "bridge" {
				request["bridge_account"] = bridgeAccount
			}
			params, err := json.Marshal(request)
			require.NoError(t, err)
			response, rpcErr := (&handlers.LedgerEntryMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr)
			require.NotNil(t, response)
			require.Equal(t, wantKey, mock.lastRequestedKey)
		})
	}
}
