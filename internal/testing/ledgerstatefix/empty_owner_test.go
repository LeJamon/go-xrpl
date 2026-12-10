package ledgerstatefix

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	lsfpkg "github.com/LeJamon/go-xrpl/internal/tx/ledgerstatefix"
)

func TestLedgerStateFixPresentEmptyOwner(t *testing.T) {
	bookDirectory := strings.Repeat("AB", 32)
	for _, test := range []struct {
		name     string
		present  bool
		build    func(*jtx.Account) tx.Transaction
		wantCode string
		claimed  bool
	}{
		{name: "page link present empty", present: true, wantCode: "tecOBJECT_NOT_FOUND", claimed: true,
			build: func(alice *jtx.Account) tx.Transaction { return lsfpkg.NewNFTokenPageLinkFix(alice.Address, "") }},
		{name: "page link absent", wantCode: "temINVALID",
			build: func(alice *jtx.Account) tx.Transaction { return lsfpkg.NewNFTokenPageLinkFix(alice.Address, "") }},
		{name: "exchange rate present empty", present: true, wantCode: "temINVALID",
			build: func(alice *jtx.Account) tx.Transaction {
				return lsfpkg.NewBookExchangeRateFix(alice.Address, bookDirectory)
			}},
		{name: "exchange rate absent", wantCode: "tecOBJECT_NOT_FOUND", claimed: true,
			build: func(alice *jtx.Account) tx.Transaction {
				return lsfpkg.NewBookExchangeRateFix(alice.Address, bookDirectory)
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			env.Fund(alice)
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

			transaction := test.build(alice)
			if test.present {
				transaction.GetCommon().SetPresentFields(map[string]bool{"Owner": true})
			}
			result := env.SubmitSignedBinary(transaction)

			if test.claimed {
				jtx.RequireTxClaimed(t, result, test.wantCode)
				require.Equal(t, beforeSequence+1, env.Seq(alice))
				require.Equal(t, beforeBalance-env.ReserveIncrement(), env.Balance(alice))
				return
			}
			jtx.RequireTxFail(t, result, test.wantCode)
			require.Equal(t, beforeSequence, env.Seq(alice))
			require.Equal(t, beforeBalance, env.Balance(alice))
		})
	}
}

func TestLedgerStateFixPresentEmptyOwnerFundedZeroAccount(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.InsertZeroAccount()
	env.Close()
	beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

	fix := lsfpkg.NewNFTokenPageLinkFix(alice.Address, "")
	fix.SetPresentFields(map[string]bool{"Owner": true})
	jtx.RequireTxClaimed(t, env.SubmitSignedBinary(fix), "tecFAILED_PROCESSING")
	require.Equal(t, beforeSequence+1, env.Seq(alice))
	require.Equal(t, beforeBalance-env.ReserveIncrement(), env.Balance(alice))
}
