package pathfinder

import (
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/stretchr/testify/require"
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

func TestGetBestPathsKeepsPathCoveringExactIOURemainder(t *testing.T) {
	usd := func(mantissa int64, exponent int) tx.Amount {
		return state.NewIssuedAmountFromValue(mantissa, exponent, "USD", "rIssuer")
	}
	destination := usd(1, 0)
	pf := Pathfinder{
		srcIssue:        payment.Issue{Currency: "XRP"},
		dstAmount:       destination,
		remainingAmount: payment.ToEitherAmount(destination),
		calculation:     newFlowCalculationSettings(newMockLedger(), 0),
		completePaths:   [][]payment.PathStep{{{Account: "first"}}, {{Account: "second"}}},
		pathRanks: []PathRank{
			{Index: 0, Liquidity: payment.ToEitherAmount(usd(6_000_000_000_000_009, -16))},
			{Index: 1, Liquidity: payment.ToEitherAmount(usd(3_999_999_999_999_991, -16))},
		},
	}
	paths, _ := pf.GetBestPaths(2, nil, [20]byte{})
	if len(paths) != 2 {
		t.Fatalf("got %d paths, want both paths covering exactly 1 USD", len(paths))
	}
}

func TestRankMinAmountRoundsToDestinationAsset(t *testing.T) {
	const issuance = "000000010101010101010101010101010101010101010101"
	mpt := func(n int64) tx.Amount { return state.NewMPTAmountWithIssuanceID(n, "rIssuer", issuance) }
	usd := func(m int64, e int) tx.Amount { return state.NewIssuedAmountFromValue(m, e, "USD", "rIssuer") }
	for _, tt := range []struct {
		name string
		dst  tx.Amount
		want tx.Amount
	}{
		{"XRP", tx.NewXRPAmount(4), tx.NewXRPAmount(1)},
		{"XRP below half a drop", tx.NewXRPAmount(2), tx.NewXRPAmount(0)},
		{"XRP half a drop", tx.NewXRPAmount(3), tx.NewXRPAmount(1)},
		{"MPT tie to zero", mpt(3), mpt(0)},
		{"MPT tie to two", mpt(9), mpt(2)},
		{"MPT above half", mpt(4), mpt(1)},
		{"IOU", usd(4, 0), usd(6_666_666_666_666_667, -16)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pf := Pathfinder{dstAmount: tt.dst, calculation: newFlowCalculationSettings(newMockLedger(), 0)}
			got := pf.rankMinAmount(4)
			if got.Compare(tt.want) != 0 || got.Issuer != tt.want.Issuer {
				t.Fatalf("minimum probe = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExactMaximumDestinationUsesConvertAllRanking(t *testing.T) {
	ledger := newMockLedger()
	src, dst := testAccountID(1), testAccountID(2)
	for _, asset := range []tx.Amount{
		tx.NewXRPAmount(1),
		state.NewIssuedAmountFromValue(1, 0, "USD", testAccountAddress(dst)),
		state.NewMPTAmountWithIssuanceID(1, testAccountAddress(dst), "000000010101010101010101010101010101010101010101"),
	} {
		maximum := largestAmount(asset)
		pf := NewPathfinderForIssue(ledger, NewRippleLineCache(ledger), src, dst, maximum,
			tx.NewXRPAmount(1), payment.Issue{Currency: "XRP"}, false)
		if !pf.convertAll || pf.rankMinAmount(4).Compare(maximum) != 0 {
			t.Errorf("expected full-liquidity ranking for %v", maximum)
		}
	}
}

func TestGetBestPathsSaturatesIntegralLiquidity(t *testing.T) {
	id := "000000010101010101010101010101010101010101010101"
	dst := state.NewMPTAmountWithIssuanceID(1, "rIssuer", id)
	liquidity := payment.ToEitherAmount(state.NewMPTAmountWithIssuanceID(math.MaxInt64, "rIssuer", id))
	pf := Pathfinder{
		srcIssue:        payment.Issue{Currency: "XRP"},
		dstAmount:       dst,
		remainingAmount: payment.ToEitherAmount(dst),
		calculation:     newFlowCalculationSettings(newMockLedger(), 0),
		completePaths:   [][]payment.PathStep{{{Account: "first"}}, {{Account: "second"}}, {{Account: "third"}}},
		pathRanks:       []PathRank{{Index: 0, Liquidity: liquidity}, {Index: 1, Liquidity: liquidity}, {Index: 2, Liquidity: liquidity}},
	}
	best, full := pf.GetBestPaths(2, nil, [20]byte{})
	require.Equal(t, pf.completePaths[:2], best)
	require.Equal(t, pf.completePaths[2], full)
}
