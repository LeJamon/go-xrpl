package handlers_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestBuildPathAssetValidation(t *testing.T) {
	const source = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const dest = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
	gen := genesis.DefaultConfig()
	gen.Amendments = [][32]byte{amendment.FeatureMPTokensV1, amendment.FeatureMPTokensV2}
	gen.InitialAccounts = []genesis.InitialAccount{{Address: dest, Balance: 10_000_000_000, Sequence: 1}}
	svc, err := service.New(service.Config{Standalone: true, Startup: service.StartupConfig{Mode: service.StartupFresh}, GenesisConfig: gen})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	require.True(t, svc.TransactionRules().MPTokensV2Enabled())
	ctx := &types.RpcContext{
		Context: t.Context(), Role: types.RoleAdmin, ApiVersion: types.ApiVersion1,
		Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter.NewLedgerServiceAdapter(svc)}),
	}
	payment := func(amount, sendMax any) json.RawMessage {
		t.Helper()
		tx := map[string]any{"TransactionType": "Payment", "Account": source, "Destination": dest, "Amount": amount}
		if sendMax != nil {
			tx["SendMax"] = sendMax
		}
		raw, err := json.Marshal(map[string]any{"secret": "masterpassphrase", "build_path": true, "tx_json": tx})
		require.NoError(t, err)
		return raw
	}
	iou := func(currency, issuer string) map[string]string {
		return map[string]string{"currency": currency, "issuer": issuer, "value": "1"}
	}
	mpt := func(id string) map[string]string {
		return map[string]string{"mpt_issuance_id": id, "value": "1"}
	}
	usd := iou("USD", source)
	zero := strings.Repeat("0", 40)
	for name, asset := range map[string]any{
		"zero issuer":                           iou("USD", "rrrrrrrrrrrrrrrrrrrrrhoLvTp"),
		"hex zero issuer":                       iou("USD", zero),
		"nonstandard currency with zero issuer": iou("0158415500000000C1F76FF6ECB0BAC600000000", "rrrrrrrrrrrrrrrrrrrrrhoLvTp"),
		"zero currency":                         iou(zero, source),
		"reserved currency":                     iou("0000000000000000000000005852500000000000", source),
		"zero MPT ID":                           mpt("00000000" + zero),
		"zero MPT issuer":                       mpt("00000001" + zero),
		"zero MPT issuer at maximum sequence":   mpt("FFFFFFFF" + zero),
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				amount, sendMax any
				field           string
			}{
				{asset, nil, "Amount"}, {usd, asset, "SendMax"}, {asset, asset, "Amount"},
			} {
				params := payment(tc.amount, tc.sendMax)
				for _, handle := range []func(*types.RpcContext, json.RawMessage) (any, *rpcerrors.RpcError){
					(&handlers.SignMethod{}).Handle, (&handlers.SubmitMethod{}).Handle,
				} {
					_, rpcErr := handle(ctx, params)
					require.NotNil(t, rpcErr)
					require.Equal(t, "invalidParams", rpcErr.ErrorString)
					require.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
					require.Equal(t, "Invalid field 'tx_json."+tc.field+"'.", rpcErr.Message)
				}
			}
		})
	}
	token := mpt("00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8")
	for _, tc := range []struct{ amount, sendMax any }{
		{usd, nil}, {token, nil}, {usd, token}, {"1", usd}, {usd, "1"}, {"1", token},
	} {
		result, rpcErr := (&handlers.SignMethod{}).Handle(ctx, payment(tc.amount, tc.sendMax))
		require.Nil(t, rpcErr, "Amount %v, SendMax %v", tc.amount, tc.sendMax)
		require.NotEmpty(t, result.(map[string]any)["tx_blob"])
	}
}
