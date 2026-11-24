package pathfinder

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
)

func TestFlowCalculationSettingsUseUniversalDefaultNumberContext(t *testing.T) {
	ledger := &configuredPathfinderLedger{
		mockLedgerView: newMockLedger(),
		rules:          amendment.NewRules(nil),
	}
	settings := newFlowCalculationSettings(ledger, 0)
	want := tx.NumberContextForRules(nil)
	if settings.numberContext != want {
		t.Fatalf(
			"number context = (scale %d, universal %t), want (scale %d, universal %t)",
			settings.numberContext.Scale(),
			settings.numberContext.UniversalNumberEnabled(),
			want.Scale(),
			want.UniversalNumberEnabled(),
		)
	}
}

func TestComputeQualityUsesLedgerNumberContext(t *testing.T) {
	out := payment.ToEitherAmount(state.NewXRPAmountFromInt(3))
	in := payment.ToEitherAmount(state.NewXRPAmountFromInt(1))
	legacy := state.NewNumberContext(state.MantissaScaleSmall, false)
	universal := state.NewNumberContext(state.MantissaScaleSmall, true)

	gotLegacy := computeQuality(out, in, legacy)
	gotUniversal := computeQuality(out, in, universal)
	wantLegacy := state.GetRateWithNumberContext(
		state.NewXRPAmountFromInt(3),
		state.NewXRPAmountFromInt(1),
		legacy,
	)
	wantUniversal := state.GetRateWithNumberContext(
		state.NewXRPAmountFromInt(3),
		state.NewXRPAmountFromInt(1),
		universal,
	)
	if gotLegacy != wantLegacy {
		t.Fatalf("legacy quality = %#x, want %#x", gotLegacy, wantLegacy)
	}
	if gotUniversal != wantUniversal {
		t.Fatalf("universal quality = %#x, want %#x", gotUniversal, wantUniversal)
	}
	if gotLegacy == gotUniversal {
		t.Fatalf("quality ignored number context: both regimes returned %#x", gotLegacy)
	}
}

func TestLargestAmountUsesExactMaximumIOU(t *testing.T) {
	got := largestAmount(state.NewIssuedAmountFromValue(
		state.MinMantissa,
		-15,
		"USD",
		"rIssuer",
	))
	if got.Mantissa() != state.MaxMantissa || got.Exponent() != state.MaxExponent {
		t.Fatalf(
			"largest IOU = (%d, %d), want (%d, %d)",
			got.Mantissa(),
			got.Exponent(),
			state.MaxMantissa,
			state.MaxExponent,
		)
	}
}

func TestRankMinAmountDividesMPTWithNumber(t *testing.T) {
	const mptID = "00000001AE123A8556F3CF91154711376AFB0F894F832B3D"
	for _, test := range []struct {
		amount, want int64
	}{
		{amount: 100, want: 17},
		{amount: 9_000_000_000_000_000_000, want: 1_500_000_000_000_000_000},
		{amount: 9_223_372_036_854_775_807, want: 1_537_228_672_809_129_301},
	} {
		pf := &Pathfinder{
			dstAmount:   state.NewMPTAmountWithIssuanceID(test.amount, "rIssuer", mptID),
			calculation: flowCalculationSettings{numberContext: tx.NumberContextForRules(nil)},
		}
		got, ok := pf.rankMinAmount(4).MPTRaw()
		if !ok || got != test.want {
			t.Fatalf("rankMinAmount(%d MPT) = %d, want %d", test.amount, got, test.want)
		}
	}
}
