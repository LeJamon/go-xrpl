package lending_test

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending"
	"github.com/LeJamon/go-xrpl/internal/tx/mpt"
	txsign "github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

// Amounts are in units of the vault's base grid (drops, MPT units or 10^-Scale).
const openLimitUnits int64 = 9_000_000_000_000_000

type openLimitFixture struct {
	env                   *jtx.TestEnv
	owner, borrower, bank *jtx.Account
	vaultKey, brokerKey   keylet.Keylet
	vaultID, brokerID     string
	amount                func(int64) tx.Amount
	mptID                 [24]byte
	subscription          uint32
}

func newOpenLimitFixture(t *testing.T, asset string, scale uint8, funds int64, fixed bool) *openLimitFixture {
	t.Helper()
	env := jtx.NewTestEnv(t)
	if fixed {
		env.EnableFeature("LendingProtocolV1_2")
	} else {
		env.DisableFeature("LendingProtocolV1_2")
	}
	env.SetVerifySignatures(true)
	f := &openLimitFixture{
		env:      env,
		owner:    jtx.NewAccount("owner"),
		borrower: jtx.NewAccount("borrower"),
		bank:     jtx.NewAccount("bank"),
	}
	env.FundAmount(f.bank, 10_000_000_000)
	env.FundAmount(f.borrower, 10_000_000_000)
	env.FundAmount(f.owner, 9_100_000_000_000_000)
	env.CloseToParentCloseTime(835360800)
	env.EnableOpenLedgerReplay()
	var issue tx.Asset
	switch asset {
	case "USD":
		issue = tx.Asset{Currency: asset, Issuer: f.bank.Address}
		f.amount = func(n int64) tx.Amount {
			return state.NewIssuedAmountFromValue(n, -int(scale), asset, f.bank.Address)
		}
		for _, holder := range []*jtx.Account{f.owner, f.borrower} {
			f.setup(t, trustset.TrustSet(holder, f.amount(30_000_000_000_000_000)).Build())
		}
	case "MPT":
		f.mptID = keylet.MakeMPTID(env.Seq(f.bank), f.bank.ID)
		id := fmt.Sprintf("%X", f.mptID)
		issue = tx.Asset{MPTIssuanceID: id}
		f.amount = func(n int64) tx.Amount { return state.NewMPTAmountWithIssuanceID(n, f.bank.Address, id) }
		create := mpt.NewMPTokenIssuanceCreate(f.bank.Address)
		create.SetFlags(mpt.MPTokenIssuanceCreateFlagCanTrade | mpt.MPTokenIssuanceCreateFlagCanTransfer)
		f.setup(t, create)
		for _, holder := range []*jtx.Account{f.owner, f.borrower} {
			f.setup(t, mpt.NewMPTokenAuthorize(holder.Address, id))
		}
	case "XRP":
		issue = tx.Asset{Currency: asset}
		f.amount = tx.NewXRPAmount
	}
	if asset != "XRP" {
		f.setup(t, payment.PayIssued(f.bank, f.owner, f.amount(funds)).Build())
	}

	f.vaultKey = keylet.Vault(f.owner.ID, env.Seq(f.owner))
	f.vaultID = vaultID(f.owner, env.Seq(f.owner))
	create := vault.NewVaultCreate(f.owner.Address, issue)
	create.Fee = reserveIncrement
	if asset == "USD" {
		create.Scale = &scale
	}
	f.subscription = env.NowRipple() + 300
	create.VaultKind = new(vault.VaultKindClosedEnded)
	create.SubscriptionDate = &f.subscription
	create.RedemptionDate = new(f.subscription + 63_072_000)
	f.setup(t, create)
	require.Equal(t, fixed, f.vault(t).FixedPrecision())
	return f
}

func (f *openLimitFixture) setup(t *testing.T, txn tx.Transaction) {
	t.Helper()
	jtx.RequireTxSuccess(t, f.env.SubmitSignedBinary(txn))
	f.env.Close()
}

func (f *openLimitFixture) createBroker(t *testing.T) {
	t.Helper()
	f.brokerKey = keylet.LoanBroker(f.owner.ID, f.env.Seq(f.owner))
	f.brokerID = brokerID(f.owner, f.env.Seq(f.owner))
	set := lending.NewLoanBrokerSet(f.owner.Address, f.vaultID)
	set.Fee = reserveIncrement
	f.setup(t, set)
}

func (f *openLimitFixture) vault(t *testing.T) *vault.VaultLending {
	t.Helper()
	v, err := vault.ReadVaultLending(f.env.Ledger(), f.vaultKey)
	require.NoError(t, err)
	require.NotNil(t, v)
	return v
}

func (f *openLimitFixture) requireFeeOnly(t *testing.T, signer *jtx.Account, txn tx.Transaction, want ter.Result, fee uint64) {
	t.Helper()
	before := loanSetLedgerState(t, f.env)
	balance, seq, owners := f.env.Balance(signer), f.env.Seq(signer), f.env.OwnerCount(signer)
	result := f.env.SubmitSignedBinary(txn)
	jtx.RequireTxClaimed(t, result, want.String())
	require.True(t, result.Applied)
	_, cover := txn.(*lending.LoanBrokerCoverDeposit)
	require.Equal(t, !cover, result.ApplyInvoked)
	require.Equal(t, fee, result.Fee)
	require.NotNil(t, result.Metadata)
	require.Equal(t, want, result.Metadata.TransactionResult)
	require.Len(t, result.Metadata.AffectedNodes, 1)
	node := result.Metadata.AffectedNodes[0]
	require.Equal(t, "ModifiedNode", node.NodeType)
	require.Equal(t, "AccountRoot", node.LedgerEntryType)
	require.Equal(t, signer.Address, node.FinalFields()["Account"])
	after := loanSetLedgerState(t, f.env)
	delete(before, keylet.Account(signer.ID).Key)
	delete(after, keylet.Account(signer.ID).Key)
	assertLoanSetLedgerUnchanged(t, before, after, result.Code)
	f.env.Close()
	require.Equal(t, balance-fee, f.env.Balance(signer))
	require.Equal(t, seq+1, f.env.Seq(signer))
	require.Equal(t, owners, f.env.OwnerCount(signer))
}

func requireOpenLimitHolding(t *testing.T, env *jtx.TestEnv, id [24]byte, holder *jtx.Account, want int64) {
	t.Helper()
	raw, err := env.LedgerEntry(keylet.MPTokenByID(id, holder.ID))
	require.NoError(t, err)
	token, err := state.ParseMPToken(raw)
	require.NoError(t, err)
	require.Equal(t, uint64(want), token.MPTAmount)
}

func TestFixedPrecisionDepositOpenLimit(t *testing.T) {
	const funds = 10_000_000_000_000_000
	for _, asset := range []string{"USD", "MPT", "XRP"} {
		for _, cover := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cover=%t", asset, cover), func(t *testing.T) {
				f := newOpenLimitFixture(t, asset, 6, funds, true)
				if cover {
					f.createBroker(t)
				}
				deposit := func(n int64) tx.Transaction {
					if cover {
						return lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, f.amount(n))
					}
					return vault.NewVaultDeposit(f.owner.Address, f.vaultID, f.amount(n))
				}
				start := f.env.Balance(f.owner)
				f.setup(t, deposit(openLimitUnits-1))
				f.setup(t, deposit(1))
				for _, excess := range []int64{1, 1_000_000} {
					f.requireFeeOnly(t, f.owner, deposit(excess), ter.TecLIMIT_EXCEEDED, 10)
				}
				switch asset {
				case "USD":
					require.Equal(t, f.amount(funds-openLimitUnits).Value(), f.env.IOUBalance(f.owner, f.bank, asset).Value())
				case "MPT":
					requireOpenLimitHolding(t, f.env, f.mptID, f.owner, funds-openLimitUnits)
				case "XRP":
					require.Equal(t, start-uint64(openLimitUnits)-40, f.env.Balance(f.owner))
				}
				want := "9e15"
				if asset == "USD" {
					want = "9000000000"
				}
				if cover {
					broker := decodeLendingEntry(t, f.env, f.brokerKey)
					require.Equal(t, want, broker["CoverAvailable"])
					return
				}
				v := f.vault(t)
				require.Equal(t, want, v.AssetsAvailable)
				require.Equal(t, v.AssetsAvailable, v.AssetsTotal)
				requireOpenLimitHolding(t, f.env, v.ShareMPTID, f.owner, openLimitUnits)
				raw, err := f.env.LedgerEntry(keylet.MPTIssuance(v.ShareMPTID))
				require.NoError(t, err)
				shares, err := state.ParseMPTokenIssuance(raw)
				require.NoError(t, err)
				require.Equal(t, uint64(openLimitUnits), shares.OutstandingAmount)
			})
		}
	}
}

func TestBrokerOpenLimitBeforeFunding(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("fixed=%t", fixed), func(t *testing.T) {
			f := newOpenLimitFixture(t, "USD", 6, 1_000_000_000, fixed)
			f.createBroker(t)
			deposit := func(n int64) tx.Transaction {
				return lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, f.amount(n))
			}
			f.setup(t, deposit(10_000_000))
			f.requireFeeOnly(t, f.owner, deposit(openLimitUnits-10_000_000), ter.TecINSUFFICIENT_FUNDS, 10)
			want := ter.TecINSUFFICIENT_FUNDS
			if fixed {
				want = ter.TecLIMIT_EXCEEDED
			}
			f.requireFeeOnly(t, f.owner, deposit(openLimitUnits), want, 10)
		})
	}
}

func TestCashBasisVaultOpenLimit(t *testing.T) {
	f := newOpenLimitFixture(t, "USD", 6, 20_000_000_000_000_000, false)
	amount := f.amount(openLimitUnits + 1)
	f.setup(t, vault.NewVaultDeposit(f.owner.Address, f.vaultID, amount))
	f.createBroker(t)
	f.setup(t, lending.NewLoanBrokerCoverDeposit(f.owner.Address, f.brokerID, amount))
	require.Equal(t, amount.Value(), f.vault(t).AssetsAvailable)
	require.Equal(t, amount.Value(), decodeLendingEntry(t, f.env, f.brokerKey)["CoverAvailable"])
}

func TestFixedPrecisionLoanOpenLimit(t *testing.T) {
	const annualDeposit = 8_999_990_000_000_000
	const dollar = 10_000_000_000
	for _, tc := range []struct {
		name, asset                  string
		scale                        uint8
		deposit, principal, interest int64
		payments                     uint32
		exceeds                      bool
	}{
		{"annual below", "USD", 10, annualDeposit, dollar - 1, dollar - 1, 1, false},
		{"annual at", "USD", 10, annualDeposit, dollar, dollar, 1, false},
		{"annual above", "USD", 10, annualDeposit, dollar + 1, dollar + 1, 1, true},
		{"no interest", "USD", 10, openLimitUnits, 2 * dollar, 0, 1, false},
		{"daily below", "USD", 6, openLimitUnits - 411_148, 100_000_000, 411_147, 2, false},
		{"daily at", "USD", 6, openLimitUnits - 411_147, 100_000_000, 411_147, 2, false},
		{"daily above", "USD", 6, openLimitUnits - 411_146, 100_000_000, 411_147, 2, true},
		{"XRP at", "XRP", 0, openLimitUnits - 1, 1, 1, 1, false},
		{"XRP above", "XRP", 0, openLimitUnits - 1, 2, 2, 1, true},
		{"MPT at", "MPT", 0, openLimitUnits - 1, 1, 1, 1, false},
		{"MPT above", "MPT", 0, openLimitUnits - 1, 2, 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpenLimitFixture(t, tc.asset, tc.scale, openLimitUnits, true)
			f.setup(t, vault.NewVaultDeposit(f.owner.Address, f.vaultID, f.amount(tc.deposit)))
			f.env.CloseToParentCloseTime(f.subscription + 1)
			f.createBroker(t)
			principal := f.amount(tc.principal).Value()
			loan := lending.NewLoanSet(f.borrower.Address, f.brokerID, principal)
			loan.PaymentTotal = &tc.payments
			loan.PaymentInterval = new(uint32(31_536_000))
			if tc.payments == 2 {
				loan.PaymentInterval = new(uint32(86_400))
			}
			loan.GracePeriod = new(uint32(60))
			if tc.interest != 0 {
				loan.InterestRate = new(uint32(100_000))
			}
			loan.Fee = "20"
			loan.Counterparty = f.owner.Address
			loan.SigningPubKey = f.borrower.PublicKeyHex()
			loan.SetSequence(f.env.Seq(f.borrower))
			sig, err := txsign.SignCounterpartyWithRules(loan, f.owner.PublicKeyHex(), "00"+f.owner.PrivateKeyHex(), f.env.Rules())
			require.NoError(t, err)
			loan.CounterpartySignature = sig

			key := keylet.Loan(f.brokerKey.Key, 1)
			if tc.exceeds {
				f.requireFeeOnly(t, f.borrower, loan, ter.TecLIMIT_EXCEEDED, 20)
				require.False(t, f.env.LedgerEntryExists(key))
				return
			}
			before := f.env.Balance(f.borrower)
			f.setup(t, loan)
			switch tc.asset {
			case "USD":
				require.Equal(t, principal, f.env.IOUBalance(f.borrower, f.bank, tc.asset).Value())
			case "MPT":
				requireOpenLimitHolding(t, f.env, f.mptID, f.borrower, tc.principal)
			case "XRP":
				require.Equal(t, before-20+uint64(tc.principal), f.env.Balance(f.borrower))
			}
			entry := decodeLendingEntry(t, f.env, key)
			require.Equal(t, f.amount(tc.principal+tc.interest).Value(), entry["TotalValueOutstanding"])
			broker := decodeLendingEntry(t, f.env, f.brokerKey)
			require.Equal(t, principal, broker["DebtTotal"])
			v := f.vault(t)
			require.Equal(t, principal, v.AssetsDeployed)
			if tc.interest == 0 {
				require.Empty(t, v.YieldUnrealized)
			} else {
				require.Equal(t, f.amount(tc.interest).Value(), v.YieldUnrealized)
			}
			require.Equal(t, f.amount(tc.deposit).Value(), v.AssetsTotal)
			require.Equal(t, f.amount(tc.deposit-tc.principal).Value(), v.AssetsAvailable)
		})
	}
}
