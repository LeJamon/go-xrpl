package fieldpresence_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	batchjtx "github.com/LeJamon/go-xrpl/internal/testing/batch"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	accounttx "github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	batchtx "github.com/LeJamon/go-xrpl/internal/tx/batch"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

type commonAccountVariant struct {
	name    string
	value   string
	present bool
}

func commonAccountVariants(ordinary string) []commonAccountVariant {
	return []commonAccountVariant{
		{name: "absent"},
		{name: "present empty", present: true},
		{name: "account zero", value: accountZero, present: true},
		{name: "ordinary", value: ordinary, present: true},
	}
}

func (v commonAccountVariant) apply(common *txcore.Common, field string) {
	switch field {
	case "Delegate":
		common.Delegate = v.value
	case "Sponsor":
		common.Sponsor = v.value
	}
	if v.present {
		common.SetPresentFields(map[string]bool{field: true})
	}
}

func commonAccount(common *txcore.Common, field string) (string, bool) {
	if field == "Delegate" {
		return common.DelegateAccount()
	}
	return common.SponsorAccount()
}

// parseWire encodes a transaction and parses the bytes back as a peer or a
// replayed ledger would deliver them.
func parseWire(t *testing.T, transaction txcore.Transaction) ([]byte, txcore.Transaction) {
	t.Helper()
	flat, err := transaction.Flatten()
	require.NoError(t, err)
	blob, err := binarycodec.EncodeBytes(flat)
	require.NoError(t, err)
	parsed, err := txcore.ParseFromBinary(blob)
	require.NoError(t, err)
	return blob, parsed
}

// submitWire applies the parsed bytes unchanged, as an agreed transaction set
// or a replayed ledger would.
func submitWire(env *jtx.TestEnv, transaction txcore.Transaction) jtx.TxResult {
	return env.SubmitWithOptions(transaction, jtx.SubmitOptions{
		SkipFee: true, SkipSequence: true, SkipNetworkID: true, SkipSignature: true,
	})
}

func firstInner(transaction txcore.Transaction) txcore.Transaction {
	return transaction.(*batchtx.Batch).RawTransactions[0].RawTransaction.InnerTx
}

func TestCommonAccountFieldWireRoundTrip(t *testing.T) {
	all.RegisterAll()
	alice := jtx.NewAccount("common-account-alice")

	build := func(batch bool, field string, variant commonAccountVariant) txcore.Transaction {
		if !batch {
			transaction := accounttx.NewAccountSet(alice.Address)
			prepareWire(transaction, alice.PublicKeyHex())
			variant.apply(transaction.GetCommon(), field)
			return transaction
		}
		inner := batchjtx.MakeInnerAccountSet(alice, 2)
		variant.apply(inner.GetCommon(), field)
		transaction := batchjtx.NewBatchBuilder(alice, 1, 40, batchtx.BatchFlagAllOrNothing).
			AddInnerTx(inner).
			AddInnerTx(batchjtx.MakeInnerAccountSet(alice, 3)).
			MustBuild()
		transaction.SigningPubKey = alice.PublicKeyHex()
		return transaction
	}

	for _, field := range []string{"Delegate", "Sponsor"} {
		for _, batch := range []bool{false, true} {
			name := field + " standalone"
			if batch {
				name = field + " batch inner"
			}
			t.Run(name, func(t *testing.T) {
				blobs := map[string][]byte{}
				for _, variant := range commonAccountVariants(iouIssuer) {
					t.Run(variant.name, func(t *testing.T) {
						blob, parsed := parseWire(t, build(batch, field, variant))
						blobs[variant.name] = blob
						require.Equal(t, blob, parsed.GetRawBytes())
						id, err := txcore.ComputeTransactionHash(parsed)
						require.NoError(t, err)
						require.Equal(t, sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), blob), id)

						current, err := txcore.CurrentTransactionFields(parsed)
						require.NoError(t, err)
						reencoded, err := binarycodec.EncodeDecodedFields(current)
						require.NoError(t, err)
						require.Equal(t, blob, reencoded)

						carrier := parsed
						if batch {
							carrier = firstInner(parsed)
						}
						account, present := commonAccount(carrier.GetCommon(), field)
						require.Equal(t, variant.present, present)
						if variant.present && variant.value == "" {
							require.Equal(t, accountZero, account)
							require.Equal(t, "An account field is invalid.", txcore.TransactionLocalChecksFailureReason(parsed))
						} else {
							require.Equal(t, variant.value, account)
							require.Empty(t, txcore.TransactionLocalChecksFailureReason(parsed))
						}
					})
				}
				require.Len(t, blobs["account zero"], len(blobs["present empty"])+20)
			})
		}
	}
}

func TestDelegatePresentEmptyEngineResults(t *testing.T) {
	bob := jtx.NewAccount("delegate-presence-bob")
	for _, variant := range commonAccountVariants(bob.Address) {
		want := "terNO_DELEGATE_PERMISSION"
		if !variant.present {
			want = "tesSUCCESS"
		}
		t.Run(variant.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeatureNow("PermissionDelegationV1_1")
			alice := jtx.NewAccount("delegate-presence-alice")
			env.Fund(alice, bob)
			env.Close()

			transaction := accounttx.NewAccountSet(alice.Address)
			prepareWire(transaction, alice.PublicKeyHex())
			transaction.SetSequence(env.Seq(alice))
			variant.apply(transaction.GetCommon(), "Delegate")
			_, parsed := parseWire(t, transaction)
			require.Equal(t, want, submitWire(env, parsed).Code)
		})
	}
}

func TestDelegatePresentEmptyBatchInnerRequiresZeroSigner(t *testing.T) {
	bob := jtx.NewAccount("batch-delegate-bob")
	for _, variant := range commonAccountVariants(bob.Address) {
		want := "temBAD_SIGNER"
		if !variant.present {
			want = "tesSUCCESS"
		}
		t.Run(variant.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeatureNow("BatchV1_1")
			env.EnableFeatureNow("PermissionDelegationV1_1")
			alice := jtx.NewAccount("batch-delegate-alice")
			env.Fund(alice, bob)
			env.Close()

			seq := env.Seq(alice)
			inner := batchjtx.MakeInnerAccountSet(alice, seq+1)
			variant.apply(inner.GetCommon(), "Delegate")
			batch := batchjtx.NewBatchBuilder(alice, seq, batchjtx.CalcBatchFeeFromEnv(env, 0, 2), batchtx.BatchFlagAllOrNothing).
				AddInnerTx(inner).
				AddInnerTx(batchjtx.MakeInnerAccountSet(alice, seq+2)).
				MustBuild()
			batch.SigningPubKey = alice.PublicKeyHex()
			_, parsed := parseWire(t, batch)
			require.Equal(t, want, submitWire(env, parsed).Code)
		})
	}
}

func TestSponsorPresentEmptyEngineResults(t *testing.T) {
	bob := jtx.NewAccount("sponsor-presence-bob")
	for _, tc := range []struct {
		variant     commonAccountVariant
		zeroExists  bool
		want        string
		disableFlag bool
	}{
		{variant: commonAccountVariant{name: "absent"}, want: "tesSUCCESS", disableFlag: true},
		{variant: commonAccountVariant{name: "present empty", present: true}, want: "terNO_ACCOUNT"},
		{variant: commonAccountVariant{name: "present empty", present: true}, zeroExists: true, want: "terNO_PERMISSION"},
		{variant: commonAccountVariant{name: "account zero", value: accountZero, present: true}, want: "terNO_ACCOUNT"},
		{variant: commonAccountVariant{name: "account zero", value: accountZero, present: true}, zeroExists: true, want: "terNO_PERMISSION"},
		{variant: commonAccountVariant{name: "ordinary", value: bob.Address, present: true}, want: "terNO_PERMISSION"},
	} {
		name := tc.variant.name
		if tc.zeroExists {
			name += " with zero account"
		}
		t.Run(name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("sponsor-presence-alice")
			env.Fund(alice, bob)
			env.Close()
			if tc.zeroExists {
				data, err := state.SerializeAccountRoot(&state.AccountRoot{Account: accountZero, Balance: 1, Sequence: 1})
				require.NoError(t, err)
				require.NoError(t, env.Ledger().Insert(keylet.Account([20]byte{}), data))
			}

			transaction := accounttx.NewAccountSet(alice.Address)
			prepareWire(transaction, alice.PublicKeyHex())
			transaction.SetSequence(env.Seq(alice))
			if !tc.disableFlag {
				flags := txcore.SpfSponsorFee
				transaction.SponsorFlags = &flags
			}
			tc.variant.apply(transaction.GetCommon(), "Sponsor")
			_, parsed := parseWire(t, transaction)
			require.Equal(t, tc.want, submitWire(env, parsed).Code)
		})
	}
}
