package accountset

import (
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	accounttx "github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestAccountSetPresentEmptyNFTokenMinter(t *testing.T) {
	for _, test := range []struct {
		name       string
		setFlag    bool
		present    bool
		wantCode   string
		wantMinter func(bob *jtx.Account) string
	}{
		{name: "set present empty", setFlag: true, present: true, wantCode: "tesSUCCESS",
			wantMinter: func(*jtx.Account) string { return protocol.ZeroAccount }},
		{name: "set absent", setFlag: true, wantCode: "temMALFORMED",
			wantMinter: func(bob *jtx.Account) string { return bob.Address }},
		{name: "clear present empty", present: true, wantCode: "temMALFORMED",
			wantMinter: func(bob *jtx.Account) string { return bob.Address }},
		{name: "clear absent", wantCode: "tesSUCCESS",
			wantMinter: func(*jtx.Account) string { return "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			env.Fund(alice, bob)
			jtx.RequireTxSuccess(t, env.Submit(AccountSet(alice).AuthorizedMinter(bob).Build()))
			env.Close()
			before := env.AccountInfo(alice)
			require.Equal(t, bob.Address, before.NFTokenMinter)

			builder := AccountSet(alice)
			if test.setFlag {
				builder = builder.SetFlag(accounttx.AccountSetFlagAuthorizedNFTokenMinter)
			} else {
				builder = builder.ClearFlag(accounttx.AccountSetFlagAuthorizedNFTokenMinter)
			}
			accountSet := builder.Build()
			if test.present {
				accountSet.SetPresentFields(map[string]bool{"NFTokenMinter": true})
			}
			result := env.SubmitSignedBinary(accountSet)

			after := env.AccountInfo(alice)
			require.Equal(t, test.wantMinter(bob), after.NFTokenMinter)
			if test.wantCode != "tesSUCCESS" {
				jtx.RequireTxFail(t, result, test.wantCode)
				require.Equal(t, before.Sequence, after.Sequence)
				require.Equal(t, before.Balance, after.Balance)
				return
			}
			jtx.RequireTxSuccess(t, result)
			require.Equal(t, before.Sequence+1, after.Sequence)
			require.Equal(t, before.Balance-env.BaseFee(), after.Balance)
		})
	}
}
