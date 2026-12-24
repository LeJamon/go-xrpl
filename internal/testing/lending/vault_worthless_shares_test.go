package lending_test

import (
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestVaultWithdrawWorthlessXRPShares(t *testing.T) {
	for version, name := range vaultVersionNames {
		for _, toOther := range []bool{false, true} {
			destination := "to self"
			if toOther {
				destination = "to another account"
			}
			t.Run(name+"/"+destination, func(t *testing.T) {
				f := newXRPVaultFixture(t, version, nil, 1_000, 1_000)
				grace := uint32(60)
				jtx.RequireTxSuccess(t, f.submitLoan("2000", func(set *lending.LoanSet) { set.GracePeriod = &grace }))
				f.closePastDue(grace + 1)
				manage := lending.NewLoanManage(f.owner.Address, f.loanID())
				flags := lending.TfLoanDefault
				manage.GetCommon().Flags = &flags
				jtx.RequireTxSuccess(t, f.env.Submit(manage))
				require.Empty(t, f.vault().AssetsTotal)
				if version != vaultVersionLegacy {
					f.env.CloseToParentCloseTime(f.redemption + 1)
				}

				shareID := f.vault().ShareMPTID
				for _, holder := range f.holders {
					withdraw := vault.NewVaultWithdraw(holder.Address, f.vaultID,
						state.NewMPTAmountWithIssuanceID(1_000, "", hex.EncodeToString(shareID[:])))
					if toOther {
						withdraw.Destination = f.borrower.Address
					}
					balance, received := f.env.Balance(holder), f.env.Balance(f.borrower)
					result := f.env.Submit(withdraw)
					jtx.RequireTxSuccess(t, result)
					require.Equal(t, balance-result.Fee, f.env.Balance(holder))
					require.Equal(t, received, f.env.Balance(f.borrower))
					require.False(t, f.env.LedgerEntryExists(keylet.MPTokenByID(shareID, holder.AccountID())))
					require.Nil(t, loanSetMetadataNode(result, keylet.Account(f.vault().Account)))
				}
			})
		}
	}
}
