package handlers

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestSubmitTrustSetLimitAmount(t *testing.T) {
	all.RegisterAll()
	alice := jtx.NewAccount("alice")
	gateway := jtx.NewAccount("gateway")
	for _, tc := range []struct {
		name              string
		fields            map[string]any
		disableDeepFreeze bool
		want              ter.Result
	}{
		{name: "absent", want: ter.TemBAD_LIMIT},
		{name: "quality in", fields: map[string]any{"QualityIn": uint32(1)}, want: ter.TemBAD_LIMIT},
		{name: "zero quality out", fields: map[string]any{"QualityOut": uint32(0)}, want: ter.TemBAD_LIMIT},
		{name: "invalid flag", fields: map[string]any{"Flags": uint32(1)}, want: ter.TemINVALID_FLAG},
		{name: "no ripple", fields: map[string]any{"Flags": trustset.TrustSetFlagSetNoRipple}, want: ter.TemBAD_LIMIT},
		{name: "before DeepFreeze", fields: map[string]any{"Flags": trustset.TrustSetFlagSetDeepFreeze}, disableDeepFreeze: true, want: ter.TemINVALID_FLAG},
		{name: "after DeepFreeze", fields: map[string]any{"Flags": trustset.TrustSetFlagSetDeepFreeze}, want: ter.TemBAD_LIMIT},
		{name: "clear before DeepFreeze", fields: map[string]any{"Flags": trustset.TrustSetFlagClearDeepFreeze}, disableDeepFreeze: true, want: ter.TemINVALID_FLAG},
		{name: "clear after DeepFreeze", fields: map[string]any{"Flags": trustset.TrustSetFlagClearDeepFreeze}, want: ter.TemBAD_LIMIT},
		{name: "native zero", fields: map[string]any{"LimitAmount": "0"}, want: ter.TemBAD_LIMIT},
		{name: "native one", fields: map[string]any{"LimitAmount": "1"}, want: ter.TemBAD_LIMIT},
		{name: "negative issued", fields: map[string]any{"LimitAmount": map[string]any{
			"currency": "USD", "issuer": gateway.Address, "value": "-1",
		}}, want: ter.TemBAD_LIMIT},
		{name: "no account issuer", fields: map[string]any{"LimitAmount": map[string]any{
			"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrBZbvji", "value": "100",
		}}, want: ter.TemDST_NEEDED},
		{name: "issued", fields: map[string]any{"Flags": uint32(0), "LimitAmount": map[string]any{
			"currency": "USD", "issuer": gateway.Address, "value": "1",
		}}, want: ter.TesSUCCESS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]any{
				"TransactionType": "TrustSet", "Account": alice.Address, "Fee": "10", "Sequence": uint32(4),
				"SigningPubKey": protocol.UpperHex(alice.PublicKey),
			}
			maps.Copy(fields, tc.fields)
			signingHex, err := binarycodec.EncodeForSigning(fields)
			require.NoError(t, err)
			signingBytes, err := hex.DecodeString(signingHex)
			require.NoError(t, err)
			signature, err := (secp256k1.Algorithm{}).SignBytes(signingBytes, alice.PrivateKey)
			require.NoError(t, err)
			fields["TxnSignature"] = protocol.UpperHex(signature)
			raw, err := binarycodec.EncodeBytes(fields)
			require.NoError(t, err)
			hash := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), raw)
			if tc.fields == nil {
				require.Equal(t, "7FD2FB36DDDEBCAB9B583CED50DE800621CA5ADC65B35EC65FB70CDA3ACDF0ED", protocol.Hash256Hex(hash))
			}
			builder := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
			if tc.disableDeepFreeze {
				builder.Disable(amendment.FeatureDeepFreeze)
			}
			rules := builder.Build()
			limit, present := tc.fields["LimitAmount"]
			t.Run("wire", func(t *testing.T) {
				parsed, err := tx.ParseFromBinary(raw)
				require.NoError(t, err)
				require.Equal(t, present, parsed.GetCommon().HasField("LimitAmount"))
				current, err := tx.CurrentTransactionFields(parsed)
				require.NoError(t, err)
				if present {
					require.Equal(t, limit, current["LimitAmount"])
				} else {
					require.NotContains(t, current, "LimitAmount")
				}
				encoded, err := binarycodec.EncodeDecodedFields(current)
				require.NoError(t, err)
				require.Equal(t, raw, encoded)
				got, matches, err := tx.CurrentFieldsIdentity(parsed)
				require.NoError(t, err)
				require.True(t, matches)
				require.Equal(t, hash, got)
				require.Equal(t, tc.want, engine.NewEngine(nil, tx.EngineConfig{Rules: rules}).Preflight(parsed))
			})
			for _, version := range []int{types.ApiVersion1, types.ApiVersion2} {
				t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
					cfg := genesis.DefaultConfig()
					cfg.Amendments = rules.EnabledIDs()
					cfg.InitialAccounts = []genesis.InitialAccount{
						{Address: alice.Address, Balance: 10_000_000_000, Sequence: 4},
						{Address: gateway.Address, Balance: 10_000_000_000, Sequence: 4},
					}
					svc, err := service.New(service.Config{
						Standalone:    true,
						Startup:       service.StartupConfig{Mode: service.StartupFresh},
						GenesisConfig: cfg,
					})
					require.NoError(t, err)
					require.NoError(t, svc.Start())
					t.Cleanup(svc.Stop)
					require.Equal(t, !tc.disableDeepFreeze, svc.TransactionRules().DeepFreezeEnabled())
					backend := adapter.NewLedgerServiceAdapter(svc)
					backend.SetTxBroadcaster(func(id [32]byte, blob []byte, queued bool) bool {
						require.Equal(t, hash, id)
						require.Equal(t, raw, blob)
						require.False(t, queued)
						return true
					})
					ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleUser, ApiVersion: version,
						Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: backend})}
					params, err := json.Marshal(map[string]string{"tx_blob": protocol.UpperHex(raw)})
					require.NoError(t, err)
					response, rpcErr := (&SubmitMethod{}).Handle(ctx, params)
					require.Nil(t, rpcErr)
					result := response.(map[string]any)
					require.Equal(t, tc.want.String(), result["engine_result"])
					require.Equal(t, int(tc.want), result["engine_result_code"])
					require.Equal(t, tc.want.Message(), result["engine_result_message"])
					require.Equal(t, protocol.UpperHex(raw), result["tx_blob"])
					echo := result["tx_json"].(map[string]any)
					require.Equal(t, protocol.Hash256Hex(hash), echo["hash"])
					if present {
						require.Equal(t, limit, echo["LimitAmount"])
					} else {
						require.NotContains(t, echo, "LimitAmount")
					}
					for _, field := range []string{"accepted", "applied", "broadcast", "kept"} {
						require.Equal(t, tc.want == ter.TesSUCCESS, result[field], field)
					}
					require.Equal(t, false, result["queued"])
					account, err := backend.GetAccountInfo(t.Context(), alice.Address, "current")
					require.NoError(t, err)
					if tc.want == ter.TesSUCCESS {
						require.Equal(t, uint32(5), account.Sequence)
						require.Equal(t, "9999999990", account.Balance)
					} else {
						require.Equal(t, uint32(4), account.Sequence)
						require.Equal(t, "10000000000", account.Balance)
					}
				})
			}
		})
	}
}
