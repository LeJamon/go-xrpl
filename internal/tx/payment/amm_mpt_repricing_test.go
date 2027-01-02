package payment

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/stretchr/testify/require"
)

func TestAMMRepricesMPTAfterFill(t *testing.T) {
	issuer, pool, user := [20]byte{1}, [20]byte{2}, [20]byte{3}
	a, b := keylet.MakeMPTID(1, issuer), keylet.MakeMPTID(2, issuer)
	view := newPaymentMockLedgerView()
	view.rules = amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Enable(amendment.FeatureMPTokensV2).Build()
	putMPTIssuance(t, view, a, 10, 0)
	putMPTIssuance(t, view, b, 50, 0)
	putMPTHolding(t, view, a, pool, 10)
	putMPTHolding(t, view, b, pool, 50)
	sb := NewPaymentSandbox(view)
	ctx := NewAMMContext(user, false, sb.NumberContext())
	liquidity := NewAMMLiquidity(sb, pool, 0, NewMPTIssue(a), NewMPTIssue(b), ctx, true)
	quality := QualityFromAmountsWithNumberContext(NewMPTEitherAmount(10, a), NewMPTEitherAmount(10, b), sb.NumberContext())
	first := liquidity.GetOffer(sb, &quality)
	require.NotNil(t, first)
	require.Equal(t, "12", first.AmountIn().Value())
	require.Equal(t, "27", first.AmountOut().Value())
	require.NoError(t, first.Send(sb, issuer, pool, first.AmountIn()))
	require.NoError(t, first.Send(sb, pool, issuer, first.AmountOut()))
	first.Consume()

	next := NewChildSandbox(sb)
	spendable, result := mptutil.Funds(next, a, pool, true)
	require.Equal(t, ter.TesSUCCESS, result)
	require.Equal(t, int64(10), spendable)
	in, out := liquidity.fetchBalances(next)
	require.Equal(t, "22", in.Value())
	require.Equal(t, "23", out.Value())
	require.Nil(t, liquidity.GetOffer(next, &quality))
}

func TestAMMRepricingExcludesLockedMPT(t *testing.T) {
	pool := [20]byte{2}
	id := keylet.MakeMPTID(1, [20]byte{1})
	view := newPaymentMockLedgerView()
	view.rules = amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Enable(amendment.FeatureMPTokensV2).Build()
	putMPTIssuance(t, view, id, 10, 0)
	check := func() {
		t.Helper()
		amount := ammAccountHoldsFromPayment(NewPaymentSandbox(view), pool, NewMPTIssue(id))
		require.True(t, amount.IsMPT())
		require.True(t, amount.IsZero())
	}
	check()
	putMPTHolding(t, view, id, pool, 10)
	holding, key, result := mptutil.ReadHolding(view, id, pool)
	require.Equal(t, ter.TesSUCCESS, result)
	holding.Flags |= entry.LsfMPTLocked
	data, err := state.SerializeMPToken(holding)
	require.NoError(t, err)
	view.data[key.Key] = data
	check()
	putMPTHolding(t, view, id, pool, 10)
	issuance, key, result := mptutil.ReadIssuance(view, id)
	require.Equal(t, ter.TesSUCCESS, result)
	issuance.Flags |= entry.LsfMPTLocked
	data, err = state.SerializeMPTokenIssuance(issuance)
	require.NoError(t, err)
	view.data[key.Key] = data
	check()
}
