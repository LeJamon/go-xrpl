package sign_test

import (
	"math"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/batch"
	"github.com/LeJamon/go-xrpl/internal/tx/escrow"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

const feeTestAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

func requireTefException(t *testing.T, fee uint64, err error) {
	t.Helper()
	var result *ter.ResultError
	require.ErrorAs(t, err, &result)
	require.Equal(t, ter.TefEXCEPTION, result.Code)
	require.Zero(t, fee)
}

func TestFeeDrops(t *testing.T) {
	on := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_2_0, amendment.FeatureFixCleanup3_5_0})
	off := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_2_0})
	negativeOne := uint64(math.MaxUint64)
	minInt64 := uint64(1) << 63

	for _, tc := range []struct {
		name     string
		mul      bool
		a, b     uint64
		want     uint64
		overflow bool
	}{
		{name: "mul_max", mul: true, a: math.MaxInt64, b: 1, want: math.MaxInt64},
		{name: "mul_past_max", mul: true, a: math.MaxInt64/2 + 1, b: 2, want: minInt64, overflow: true},
		{name: "mul_negative_base", mul: true, a: 3, b: negativeOne, want: math.MaxUint64 - 2},
		{name: "mul_min_by_negative_one", mul: true, a: negativeOne, b: minInt64, want: minInt64, overflow: true},
		{name: "mul_negative_one_by_min", mul: true, a: minInt64, b: negativeOne, want: minInt64, overflow: true},
		{name: "add_max", a: math.MaxInt64 - 1, b: 1, want: math.MaxInt64},
		{name: "add_past_max", a: math.MaxInt64, b: 1, want: minInt64, overflow: true},
		{name: "add_negative_base", a: negativeOne, b: 0, want: negativeOne},
		{name: "add_past_min", a: minInt64, b: negativeOne, want: math.MaxInt64, overflow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := sign.AddFeeDrops
			if tc.mul {
				op = sign.MulFeeDrops
			}
			got, err := op(tc.a, tc.b, off)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			for _, rules := range []*amendment.Rules{on, nil} {
				got, err = op(tc.a, tc.b, rules)
				if tc.overflow {
					requireTefException(t, got, err)
				} else {
					require.NoError(t, err)
					require.Equal(t, tc.want, got)
				}
			}
		})
	}
}

// TestCalculateBaseFeeOverflow drives each base fee calculator to the largest
// base fee whose total fits in int64 and to the next one. Without
// fixCleanup3_5_0 the overflowing total wraps, as rippled's int64 drops do,
// although Go then reads the wrapped bits as an unsigned fee.
func TestCalculateBaseFeeOverflow(t *testing.T) {
	signers := func(n int) []txcore.SignerWrapper { return make([]txcore.SignerWrapper, n) }

	multisigned := txcore.NewBaseTx(txcore.TypeAccountSet, feeTestAccount)
	multisigned.Common.Signers = signers(2)

	sponsored := txcore.NewBaseTx(txcore.TypeAccountSet, feeTestAccount)
	sponsored.Common.Signers = signers(1)
	sponsored.Common.SponsorSignature = &txcore.SponsorSignature{Signers: signers(2)}

	confidential := txcore.NewBaseTx(txcore.TypeConfidentialMPTSend, feeTestAccount)
	multisignedConfidential := txcore.NewBaseTx(txcore.TypeConfidentialMPTSend, feeTestAccount)
	multisignedConfidential.Common.Signers = signers(2)

	escrowFinish := escrow.NewEscrowFinish(feeTestAccount, feeTestAccount, 1)
	fulfillment := strings.Repeat("AB", 40)
	escrowFinish.Fulfillment = &fulfillment

	counterparty := lending.NewLoanSet(feeTestAccount, strings.Repeat("0", 64), "1000")
	counterparty.Common.CounterpartySignature = &txcore.CounterpartySignature{SigningPubKey: "ED01", TxnSignature: "AA"}

	multisignedCounterparty := lending.NewLoanSet(feeTestAccount, strings.Repeat("0", 64), "1000")
	multisignedCounterparty.Common.Signers = signers(1)
	multisignedCounterparty.Common.CounterpartySignature = &txcore.CounterpartySignature{Signers: signers(3)}

	fullPayment := lending.NewLoanPay(feeTestAccount, strings.Repeat("0", 64), txcore.NewXRPAmount(1000))
	fullPayment.Common.SetFlags(lending.TfLoanFullPayment)
	fullPayment.Common.Signers = signers(2)

	for _, tc := range []struct {
		name       string
		tx         txcore.Transaction
		units      uint64
		needsRules bool
	}{
		{name: "multisigned", tx: multisigned, units: 3},
		{name: "sponsor_multisigned", tx: sponsored, units: 4},
		{name: "confidential", tx: confidential, units: 10},
		{name: "confidential_multisigned", tx: multisignedConfidential, units: 12},
		{name: "escrow_finish_fulfillment", tx: escrowFinish, units: 35},
		{name: "loan_set_counterparty", tx: counterparty, units: 2},
		{name: "loan_set_counterparty_multisigned", tx: multisignedCounterparty, units: 5},
		{name: "loan_pay_multisigned", tx: fullPayment, units: 3, needsRules: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fits := uint64(math.MaxInt64) / tc.units
			overflows := fits + 1
			type ruleSet struct {
				name  string
				rules *amendment.Rules
			}
			ruleSets := []ruleSet{
				{"fixCleanup3_5_0_on", amendment.NewRules([][32]byte{
					amendment.FeatureLendingProtocol, amendment.FeatureFixCleanup3_5_0,
				})},
				{"fixCleanup3_5_0_off", amendment.NewRules([][32]byte{amendment.FeatureLendingProtocol})},
			}
			if !tc.needsRules {
				ruleSets = append(ruleSets, ruleSet{"no_rules", nil})
			}
			for _, set := range ruleSets {
				name, rules := set.name, set.rules
				t.Run(name, func(t *testing.T) {
					fee, err := sign.CalculateBaseFee(tc.tx, nil, txcore.EngineConfig{BaseFee: fits, Rules: rules})
					require.NoError(t, err)
					require.Equal(t, tc.units*fits, fee)

					fee, err = sign.CalculateBaseFee(tc.tx, nil, txcore.EngineConfig{BaseFee: overflows, Rules: rules})
					if name == "fixCleanup3_5_0_off" {
						require.NoError(t, err)
						require.Equal(t, tc.units*overflows, fee)
						return
					}
					requireTefException(t, fee, err)
				})
			}
		})
	}
}

// TestCalculateBaseFeeBatchOverflow covers the batch's own ordinary fee, which
// is computed before the bounded batch sums. Without fixCleanup3_5_0 Go keeps
// its base fee placeholder rather than rippled's wrapped int64 fee. An inner
// transaction's overflow keeps the placeholder that preclaim rejects with
// tecINSUFF_FEE.
func TestCalculateBaseFeeBatchOverflow(t *testing.T) {
	outer := batch.NewBatch(feeTestAccount)
	outer.Common.Signers = make([]txcore.SignerWrapper, 2)
	on := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_2_0, amendment.FeatureFixCleanup3_5_0})
	off := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_2_0})

	fits := uint64(math.MaxInt64) / 4
	for _, rules := range []*amendment.Rules{on, off} {
		fee, err := sign.CalculateBaseFee(outer, nil, txcore.EngineConfig{BaseFee: fits, Rules: rules})
		require.NoError(t, err)
		require.Equal(t, 4*fits, fee)
	}

	overflows := uint64(math.MaxInt64)/3 + 1
	fee, err := sign.CalculateBaseFee(outer, nil, txcore.EngineConfig{BaseFee: overflows, Rules: on})
	requireTefException(t, fee, err)
	fee, err = sign.CalculateBaseFee(outer, nil, txcore.EngineConfig{BaseFee: overflows, Rules: off})
	require.NoError(t, err)
	require.Equal(t, overflows, fee)

	inner := txcore.NewBaseTx(txcore.TypeAccountSet, feeTestAccount)
	inner.Common.Signers = make([]txcore.SignerWrapper, 2)
	fee, err = sign.CalculateBaseFee(inner, nil, txcore.EngineConfig{BaseFee: overflows, Rules: on})
	requireTefException(t, fee, err)
	withInner := batch.NewBatch(feeTestAccount)
	withInner.AddInnerTransaction(inner)
	for _, rules := range []*amendment.Rules{on, off} {
		config := txcore.EngineConfig{BaseFee: overflows, Rules: rules}
		fee, err = sign.CalculateBaseFee(withInner, nil, config)
		require.NoError(t, err)
		require.Equal(t, overflows, fee)
		require.Equal(t, ter.TecINSUFF_FEE, withInner.Preclaim(nil, config))
	}
}
