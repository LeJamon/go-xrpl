package payment

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestRippleCalculateRemovableOffers(t *testing.T) {
	env := jtx.NewTestEnv(t)
	gw := jtx.NewAccount("gw")
	src := jtx.NewAccount("src")
	dst := jtx.NewAccount("dst")
	stale := jtx.NewAccount("stale")
	maker := jtx.NewAccount("maker")
	env.Fund(gw, src, dst, stale, maker)
	env.Close()
	for _, holder := range []*jtx.Account{dst, stale, maker} {
		env.Trust(holder, jtx.USD(gw, 100))
	}
	env.Close()
	usd := jtx.USD(gw, 10)
	for _, owner := range []*jtx.Account{stale, maker} {
		jtx.RequireTxSuccess(t, env.Submit(PayIssued(gw, owner, usd).Build()))
	}
	env.Close()
	staleKey := keylet.Offer(stale.ID, env.Seq(stale))
	makerKey := keylet.Offer(maker.ID, env.Seq(maker))
	jtx.RequireTxSuccess(t, env.CreateOffer(stale, usd, jtx.XRPTxAmountFromXRP(5)))
	jtx.RequireTxSuccess(t, env.CreateOffer(maker, usd, jtx.XRPTxAmountFromXRP(10)))
	jtx.RequireTxSuccess(t, env.Submit(PayIssued(stale, gw, usd).Build()))
	env.Close()
	jtx.RequireLedgerEntryExists(t, env, staleKey)
	jtx.RequireLedgerEntryExists(t, env, makerKey)

	for _, tc := range []struct {
		name    string
		deliver float64
		want    ter.Result
	}{
		{"filled", 10, ter.TesSUCCESS},
		{"insufficient liquidity", 11, ter.TecPATH_PARTIAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := payment.NewPaymentSandbox(env.Ledger())
			sendMax := jtx.XRPTxAmountFromXRP(20)
			rc := payment.RippleCalculate(sb, src.ID, dst.ID, jtx.USD(gw, tc.deliver),
				&sendMax, nil, true, false, false, [32]byte{1}, env.LedgerSeq())
			require.Equal(t, tc.want, rc.Result)
			for _, key := range []keylet.Keylet{staleKey, makerKey} {
				exists, err := sb.Exists(key)
				require.NoError(t, err)
				require.Equal(t, tc.want != ter.TesSUCCESS, exists)
			}
			if tc.want == ter.TesSUCCESS {
				require.Empty(t, rc.RemovableOffers)
			} else {
				require.Equal(t, map[[32]byte]bool{staleKey.Key: true}, rc.RemovableOffers)
			}
		})
	}
}
