package lending_test

import (
	"encoding/hex"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestLoanPayBorrowerFreezeOutcomes(t *testing.T) {
	const deepFreeze = trustset.TrustSetFlagSetFreeze | trustset.TrustSetFlagSetDeepFreeze
	cases := []struct {
		name   string
		freeze func(*testing.T, *loanSetAssetFixture)
		want   string
	}{
		{
			name: "borrower freeze",
			freeze: func(t *testing.T, f *loanSetAssetFixture) {
				setHolderIOUFreeze(t, f, f.borrower, trustset.TrustSetFlagSetFreeze)
			},
			want: jtx.TesSUCCESS,
		},
		{
			name:   "borrower deep freeze",
			freeze: func(t *testing.T, f *loanSetAssetFixture) { setHolderIOUFreeze(t, f, f.borrower, deepFreeze) },
			want:   jtx.TecINSUFFICIENT_FUNDS,
		},
		{
			name:   "issuer deep freeze",
			freeze: func(t *testing.T, f *loanSetAssetFixture) { setIOUFreeze(t, f, f.borrower.AccountID(), deepFreeze) },
			want:   jtx.TecFROZEN,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newCoverWithdrawFreezeFixture(t, "IOU", false)
			jtx.RequireTxSuccess(t, submitLoanSet(t, f, f.borrower, f.owner, false))
			test.freeze(t, f)
			f.env.Close()

			loanKey := keylet.Loan(f.brokerKey, 1)
			result := f.env.Submit(lending.NewLoanPay(f.borrower.Address, hex.EncodeToString(loanKey.Key[:]), f.amount(1_000)))
			if test.want == jtx.TesSUCCESS {
				jtx.RequireTxSuccess(t, result)
				return
			}
			jtx.RequireTxClaimed(t, result, test.want)
		})
	}
}
