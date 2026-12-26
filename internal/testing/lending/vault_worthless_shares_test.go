package lending_test

import (
	"encoding/hex"
	"strconv"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	txsign "github.com/LeJamon/go-xrpl/internal/tx/sign"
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

func TestVaultWithdrawWorthlessXRPSharesWithSponsoredFee(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		name := "cleanup-off"
		if cleanup {
			name = "cleanup-on"
		}
		t.Run(name, func(t *testing.T) {
			f := newXRPVaultFixture(t, vault.VaultVersionCashBasis, nil, 2, 8)
			f.env.EnableFeature("Sponsor")
			if !cleanup {
				f.env.DisableFeature("fixCleanup3_4_0")
			}
			f.env.Close()
			sponsor := jtx.NewAccount("sponsor")
			f.env.FundAmount(sponsor, 10_000_000_000)

			interest, grace, interval, payments := uint32(0), uint32(60), uint32(120), uint32(10)
			jtx.RequireTxSuccess(t, f.submitLoan("10", func(set *lending.LoanSet) {
				set.InterestRate = &interest
				set.GracePeriod = &grace
				set.PaymentInterval = &interval
				set.PaymentTotal = &payments
			}))
			f.closePastDue(1)

			manage := lending.NewLoanManage(f.owner.Address, f.loanID())
			flags := lending.TfLoanImpair
			manage.GetCommon().Flags = &flags
			jtx.RequireTxSuccess(t, f.env.Submit(manage))

			vaultBefore := f.vault()
			require.Equal(t, vaultBefore.AssetsTotal, vaultBefore.LossUnrealized)
			require.Empty(t, vaultBefore.AssetsAvailable)
			shareID := vaultBefore.ShareMPTID

			f.env.CloseToParentCloseTime(f.redemption + 1)
			holder := f.holders[0]
			holderBalance, sponsorBalance := f.env.Balance(holder), f.env.Balance(sponsor)
			withdraw := vault.NewVaultWithdraw(holder.Address, f.vaultID,
				state.NewMPTAmountWithIssuanceID(1, "", hex.EncodeToString(shareID[:])))
			withdraw.Sponsor = sponsor.Address
			sponsorFlags := tx.SpfSponsorFee
			withdraw.SponsorFlags = &sponsorFlags
			common := withdraw.GetCommon()
			sequence := f.env.Seq(holder)
			common.Sequence = &sequence
			common.Fee = strconv.FormatUint(f.env.BaseFee(), 10)
			common.SigningPubKey = holder.PublicKeyHex()
			signature, err := txsign.SignSponsorWithRules(
				withdraw, sponsor.PublicKeyHex(), "00"+sponsor.PrivateKeyHex(), f.env.Rules())
			require.NoError(t, err)
			common.SponsorSignature = signature
			result := f.env.SubmitSigned(withdraw)

			if cleanup {
				jtx.RequireTxSuccess(t, result)
			} else {
				jtx.RequireTxClaimed(t, result, jtx.TecINVARIANT_FAILED)
			}
			require.True(t, result.Applied)
			require.Equal(t, f.env.BaseFee(), result.Fee)
			require.Equal(t, holderBalance, f.env.Balance(holder))
			require.Equal(t, sponsorBalance-f.env.BaseFee(), f.env.Balance(sponsor))

			vaultAfter := f.vault()
			require.Equal(t, vaultBefore.AssetsTotal, vaultAfter.AssetsTotal)
			require.Equal(t, vaultBefore.AssetsAvailable, vaultAfter.AssetsAvailable)
			require.Equal(t, vaultBefore.LossUnrealized, vaultAfter.LossUnrealized)

			wantShares := "1"
			if !cleanup {
				wantShares = "2"
			}
			shareAfter := decodeLendingEntry(t, f.env, keylet.MPTokenByID(shareID, holder.AccountID()))
			require.Equal(t, wantShares, shareAfter["MPTAmount"])
		})
	}
}
