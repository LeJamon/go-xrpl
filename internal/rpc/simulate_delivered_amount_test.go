package rpc

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/check"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestSimulateDeliveredAmount(t *testing.T) {
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	gw, alice, bob := jtx.MasterAccount(), jtx.NewAccount("preview-alice"), jtx.NewAccount("preview-bob")
	sequence := func(account *jtx.Account) uint32 {
		t.Helper()
		seq, err := svc.GetAutofillSequence(account.Address, false)
		require.NoError(t, err)
		return seq
	}
	submit := func(account *jtx.Account, txn tx.Transaction) uint32 {
		t.Helper()
		seq := sequence(account)
		txn.GetCommon().SetSequence(seq)
		txn.GetCommon().Fee = "10"
		env.SignWith(txn, account)
		obj, err := txn.Flatten()
		require.NoError(t, err)
		blob, err := binarycodec.EncodeBytes(obj)
		require.NoError(t, err)
		out, err := svc.SubmitTransaction(txn, blob, false)
		require.NoError(t, err)
		require.Equal(t, ter.TesSUCCESS, out.Result)
		return seq
	}
	closeLedger := func() {
		t.Helper()
		_, err := svc.AcceptLedger(t.Context())
		require.NoError(t, err)
	}
	submit(gw, accountset.AccountSet(gw).DefaultRipple().Build())
	for _, account := range []*jtx.Account{alice, bob} {
		submit(gw, payment.Pay(gw, account, 10_000_000_000).Build())
	}
	closeLedger()
	for _, account := range []*jtx.Account{alice, bob} {
		submit(account, trustset.TrustUSD(account, gw, "300").Build())
	}
	closeLedger()
	submit(gw, payment.PayIssued(gw, alice, jtx.USD(gw, 100)).Build())
	xrp := check.GetCheckID(alice, submit(alice, check.CheckCreate(alice, bob, jtx.XRPTxAmount(145)).Build()))
	usd := check.GetCheckID(alice, submit(alice, check.CheckCreate(alice, bob, jtx.USD(gw, 25)).Build()))
	closeLedger()

	graph := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter.NewLedgerServiceAdapter(svc)})
	before, err := svc.GetOpenLedger().StateMapHash()
	require.NoError(t, err)
	amount := func(value string) map[string]any {
		return map[string]any{"currency": "USD", "issuer": gw.Address, "value": value}
	}
	partial := func(to *jtx.Account) *payment.PaymentBuilder {
		return payment.PayIssued(alice, to, jtx.USD(gw, 101)).PartialPayment()
	}
	for _, tc := range []struct {
		name      string
		from      *jtx.Account
		txn       tx.Transaction
		delivered any
		recorded  bool
	}{
		{"XRP minimum", bob, check.CheckCashDeliverMin(bob, xrp, jtx.XRPTxAmount(130)).Build(), "145", true},
		{"XRP exact", bob, check.CheckCashAmount(bob, xrp, jtx.XRPTxAmount(140)).Build(), "140", false},
		{"USD minimum", bob, check.CheckCashDeliverMin(bob, usd, jtx.USD(gw, 10)).Build(), amount("25"), true},
		{"USD exact", bob, check.CheckCashAmount(bob, usd, jtx.USD(gw, 10)).Build(), amount("10"), true},
		{"transfer", alice, partial(bob).Build(), amount("100"), true},
		{"transfer minimum", alice, partial(bob).DeliverMin(jtx.USD(gw, 100)).Build(), amount("100"), true},
		{"redemption", alice, partial(gw).Build(), amount("100"), true},
		{"redemption minimum", alice, partial(gw).DeliverMin(jtx.USD(gw, 100)).Build(), amount("100"), true},
		{"exact payment", alice, payment.PayIssued(alice, bob, jtx.USD(gw, 100)).Build(), amount("100"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seq := sequence(tc.from)
			tc.txn.GetCommon().SetSequence(seq)
			tc.txn.GetCommon().Fee = "10"
			fields, err := tc.txn.Flatten()
			require.NoError(t, err)
			fields["SigningPubKey"], fields["TxnSignature"] = "", ""
			blob, err := binarycodec.EncodeBytes(fields)
			require.NoError(t, err)
			parsed, err := tx.ParseFromBinary(blob)
			require.NoError(t, err)
			preview, err := svc.SimulateTransaction(parsed)
			require.NoError(t, err)
			require.Equal(t, ter.TesSUCCESS, preview.Result)
			raw, err := tx.SerializeMetadata(preview.Metadata)
			require.NoError(t, err)
			want, err := binarycodec.DecodeLedgerFields(raw)
			require.NoError(t, err)
			if tc.recorded {
				require.Equal(t, tc.delivered, want["DeliveredAmount"])
			} else {
				require.NotContains(t, want, "DeliveredAmount")
			}
			want["delivered_amount"] = tc.delivered
			want = resultToMap(t, want)
			for _, version := range []int{1, 2, 3} {
				ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: version, Services: graph}
				for _, key := range []string{"tx_json", "tx_blob"} {
					for _, binary := range []bool{false, true} {
						t.Run(fmt.Sprintf("v%d/%s/binary=%t", version, key, binary), func(t *testing.T) {
							args := map[string]any{key: fields, "binary": binary}
							if key == "tx_blob" {
								args[key] = protocol.UpperHex(blob)
							}
							result := resultToMap(t, handleSuccess(t, &handlers.SimulateMethod{}, ctx, args))
							require.Equal(t, "tesSUCCESS", result["engine_result"])
							after, err := svc.GetOpenLedger().StateMapHash()
							require.NoError(t, err)
							require.Equal(t, before, after)
							require.Zero(t, svc.GetOpenLedger().TxCount())
							require.Equal(t, seq, sequence(tc.from))
							require.Empty(t, svc.QueueAllTxs())
							if binary {
								require.Equal(t, protocol.UpperHex(blob), result["tx_blob"])
								require.Equal(t, protocol.UpperHex(raw), result["meta_blob"])
								require.NotContains(t, result, "meta")
							} else {
								require.Equal(t, want, result["meta"])
							}
						})
					}
				}
			}
		})
	}
}
