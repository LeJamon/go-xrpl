package vault_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	txsign "github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/stretchr/testify/require"
)

type latePaymentVault struct {
	env            *jtx.TestEnv
	issuer, holder *jtx.Account
	key            keylet.Keylet
	id             string
	redemption     uint32
}

func newLatePaymentVault(t *testing.T, fixed bool, days uint32) latePaymentVault {
	t.Helper()
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	if fixed {
		env.EnableFeature("LendingProtocolV1_2")
	} else {
		env.DisableFeature("LendingProtocolV1_2")
	}
	owner := jtx.NewAccount("owner")
	issuer := jtx.NewAccount("issuer")
	holder := jtx.NewAccount("holder")
	env.Fund(owner, issuer, holder)
	env.Close()
	submit := func(tr tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
		env.Close()
	}
	submit(accountset.AccountSet(issuer).AllowClawback().Build())
	for _, account := range []*jtx.Account{owner, holder} {
		submit(trustset.NewTrustSet(account.Address, issuer.IOU("USD", 30_000_000)))
	}
	submit(payment.NewPayment(issuer.Address, holder.Address, issuer.IOU("USD", 10_000_000)))

	key := keylet.Vault(owner.ID, env.Seq(owner))
	id := fmt.Sprintf("%X", key.Key)
	start := env.NowRipple() + 60
	end := start + 15*365*86400
	create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "USD", Issuer: issuer.Address})
	create.Common.Fee = createFee
	create.VaultKind = new(vault.VaultKindClosedEnded)
	create.SubscriptionDate, create.RedemptionDate = &start, &end
	create.Scale = new(uint8(10))
	submit(create)
	submit(vault.NewVaultDeposit(holder.Address, id, issuer.IOU("USD", 899_999)))
	env.CloseToParentCloseTime(start + 1)

	broker := keylet.LoanBroker(owner.ID, env.Seq(owner))
	submit(lending.NewLoanBrokerSet(owner.Address, id))
	loan := lending.NewLoanSet(holder.Address, fmt.Sprintf("%X", broker.Key), "700000")
	loan.InterestRate = new(uint32(0))
	loan.PaymentTotal = new(uint32(5))
	loan.PaymentInterval = new(uint32(86400))
	loan.GracePeriod = new(uint32(60))
	loan.LateInterestRate = new(uint32(100_000))
	loan.Counterparty = owner.Address
	loan.GetCommon().Fee = "20"
	loan.GetCommon().SetSequence(env.Seq(holder))
	loan.GetCommon().SigningPubKey = holder.PublicKeyHex()
	sig, err := txsign.SignCounterpartyWithRules(loan,
		strings.ToUpper(owner.PublicKeyHex()), "00"+strings.ToUpper(owner.PrivateKeyHex()), env.Rules())
	require.NoError(t, err)
	loan.GetCommon().CounterpartySignature = sig
	submit(loan)

	loanKey := keylet.Loan(broker.Key, 1)
	raw, err := env.LedgerEntry(loanKey)
	require.NoError(t, err)
	var stored entry.Loan
	require.NoError(t, stored.Decode(raw))
	env.CloseToParentCloseTime(stored.NextPaymentDueDate + 60 + days*86400)
	pay := lending.NewLoanPay(holder.Address, fmt.Sprintf("%X", loanKey.Key), issuer.IOU("USD", 7_000_000))
	pay.SetFlags(lending.TfLoanLatePayment)
	submit(pay)
	env.EnableOpenLedgerReplay()
	return latePaymentVault{env: env, issuer: issuer, holder: holder, key: key, id: id, redemption: end}
}

func TestVaultDebitAfterLatePayment(t *testing.T) {
	const initialShares = 8_999_990_000_000_000
	for _, tc := range []struct {
		fixed                           bool
		days                            uint32
		request, code, total, available string
		shares                          uint64
	}{
		{true, 200, "0.0000000001", "tecPRECISION_LOSS", "1283561.975646879", "723561.9756468798", initialShares},
		{true, 200, "0.0000000002", "tesSUCCESS", "1283561.975646879", "723561.9756468797", initialShares - 1},
		{true, 200, "0.0000000003", "tesSUCCESS", "1283561.975646879", "723561.9756468796", initialShares - 2},
		{true, 200, "0.000000001", "tesSUCCESS", "1283561.975646878", "723561.9756468789", initialShares - 7},
		{true, 200, "283561", "tesSUCCESS", "1000000.975646879", "440000.9756468799", 7_011_736_832_011_101},
		{true, 200, "283562", "tesSUCCESS", "999999.9756468799", "439999.9756468799", 7_011_729_820_281_110},
		{true, 200, "600000", "tesSUCCESS", "683561.9756468799", "123561.9756468799", 4_792_952_005_376_833},
		{false, 200, "0.0000000002", "tecPRECISION_LOSS", "1283561.97564688", "723561.9756468798", initialShares},
		{false, 200, "600000", "tesSUCCESS", "683561.9756468801", "123561.9756468799", 4_792_952_005_376_834},
		{true, 1, "0.0000000002", "tesSUCCESS", "901918.1400304413", "341918.1400304413", initialShares - 1},
		{false, 1, "0.0000000002", "tesSUCCESS", "901918.1400304413", "341918.1400304413", initialShares - 1},
	} {
		for _, kind := range []string{"withdraw", "clawback"} {
			t.Run(fmt.Sprintf("%s/fixed=%t/days=%d/%s", kind, tc.fixed, tc.days, tc.request), func(t *testing.T) {
				f := newLatePaymentVault(t, tc.fixed, tc.days)
				env := f.env
				env.CloseToParentCloseTime(f.redemption + 1)
				amount, err := state.NewIssuedAmountFromDecimalString(tc.request, "USD", f.issuer.Address)
				require.NoError(t, err)
				sender := f.holder
				var tr tx.Transaction
				if kind == "clawback" {
					sender = f.issuer
					claw := vault.NewVaultClawback(sender.Address, f.id, f.holder.Address)
					claw.Amount = &amount
					tr = claw
				} else {
					tr = vault.NewVaultWithdraw(sender.Address, f.id, amount)
				}
				balance, seq, owners := env.Balance(sender), env.Seq(sender), env.OwnerCount(sender)
				holderBalance := env.IOUBalance(f.holder, f.issuer, "USD").Value()
				result := env.SubmitSignedBinary(tr)
				require.Equal(t, tc.code, result.Code)
				require.True(t, result.Applied)
				require.Equal(t, uint64(10), result.Fee)
				env.Close()
				requireAccountMetadata(t, result, balance, seq, owners, env, sender)
				after, err := vault.ReadVaultLending(env.Ledger(), f.key)
				require.NoError(t, err)
				require.NotNil(t, after)
				require.Equal(t, tc.fixed, after.LEVersion == vault.VaultVersionFixedPrecision)
				require.Equal(t, tc.total, after.AssetsTotal)
				require.Equal(t, tc.available, after.AssetsAvailable)
				require.Equal(t, tc.available, env.IOUBalance(&jtx.Account{ID: after.Account}, f.issuer, "USD").Value())
				require.Equal(t, tc.shares, vaultShareBalance(t, env, after.ShareMPTID, f.holder))
				require.Equal(t, tc.shares, vaultShareIssuance(t, env, after.ShareMPTID).OutstandingAmount)
				if kind == "clawback" || !result.Success {
					require.Equal(t, holderBalance, env.IOUBalance(f.holder, f.issuer, "USD").Value())
				}
				if result.Success {
					requireMetadataEntries(t, result.Metadata, "Vault", "MPTokenIssuance", "MPToken", "RippleState")
					raw, err := env.LedgerEntry(f.key)
					require.NoError(t, err)
					var stored entry.Vault
					require.NoError(t, stored.Decode(raw))
					require.Equal(t, env.LastClosedLedger().Sequence(), stored.PreviousTxnLgrSeq)
					id, err := stored.GetPreviousTxnID()
					require.NoError(t, err)
					_, found, err := env.LastClosedLedger().GetTransaction(id)
					require.NoError(t, err)
					require.True(t, found)
				} else {
					require.Len(t, result.Metadata.AffectedNodes, 1)
				}
			})
		}
	}
}

func TestVaultDepositAfterLatePaymentDuringInvestment(t *testing.T) {
	f := newLatePaymentVault(t, true, 200)
	amount := state.NewIssuedAmountFromValue(2, -10, "USD", f.issuer.Address)
	result := f.env.SubmitSignedBinary(vault.NewVaultDeposit(f.holder.Address, f.id, amount))
	jtx.RequireTxClaimed(t, result, jtx.TecEXPIRED)
}
