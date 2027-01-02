package amm_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/trustset"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

type withdrawReserveCase struct {
	name           string
	fee            uint64
	drops          int64
	atReserve      bool
	reverseAssets  bool
	reverseAmounts bool
	lpToken        bool
	withdrawAll    bool
	oneOwner       bool
	existingLine   bool
	disableFix     bool
	want           string
}

func setupWithdrawReserve(t *testing.T, tc withdrawReserveCase) *amm.AMMTestEnv {
	t.Helper()
	cfg := genesis.DefaultConfig()
	cfg.Fees.ReserveBase = 200_000_000
	cfg.Fees.ReserveIncrement = 50_000_000
	rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
	if tc.disableFix {
		rules.Disable(amendment.FeatureFixAMMv1_2)
	}
	cfg.Amendments = rules.Build().EnabledIDs()
	slices.SortFunc(cfg.Amendments, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	env := &amm.AMMTestEnv{
		TestEnv: jtx.NewTestEnvWithConfig(t, cfg),
		Alice:   jtx.NewAccount("ap-trader"),
		GW:      jtx.NewAccount("ap-bank"),
		Bob:     jtx.NewAccount("ap-other"),
	}
	env.USD = tx.Asset{Currency: "USD", Issuer: env.GW.Address}
	env.SetVerifySignatures(true)
	if tc.disableFix {
		env.DisableFeature("fixAMMv1_2")
	}
	for _, account := range []*jtx.Account{env.Alice, env.GW, env.Bob} {
		env.FundAmount(account, 3_500_000_000)
	}
	env.CloseToParentCloseTime(835360800)
	env.EnableOpenLedgerReplay()
	submit := func(txn tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(txn))
		env.Close()
	}
	submit(amm.AMMCreate(env.GW, amm.XRPAmount(100), env.GW.IOU("USD", 100_000_000)).Fee("50000000").Build())
	if tc.existingLine {
		submit(trustset.NewTrustSet(env.Alice.Address, env.GW.IOU("USD", 100)))
	} else if !tc.oneOwner {
		submit(trustset.NewTrustSet(env.Alice.Address, env.Bob.IOU("EUR", 1)))
	}
	deposit := amm.XRPAmount(10)
	if tc.withdrawAll {
		deposit = tx.NewXRPAmount(10)
	}
	submit(amm.AMMDeposit(env.Alice, amm.XRP(), env.USD).Amount(deposit).SingleAsset().Build())
	owners := uint32(2)
	if tc.oneOwner {
		owners = 1
	}
	require.Equal(t, owners, env.OwnerCount(env.Alice))
	target := env.ReserveBase() + uint64(owners+1)*env.ReserveIncrement()
	if !tc.atReserve {
		target--
	}
	submit(payment.Pay(env.Alice, env.Bob, env.Balance(env.Alice)-target-env.BaseFee()).Build())
	require.Equal(t, target, env.Balance(env.Alice))
	require.Equal(t, tc.existingLine, env.LedgerEntryExists(keylet.Line(env.Alice.ID, env.GW.ID, "USD")))
	return env
}

func TestAMMWithdrawReserveAfterXRPPayout(t *testing.T) {
	const insufficient = "tecINSUFFICIENT_RESERVE"
	for _, tc := range []withdrawReserveCase{
		{name: "FeeRestored", fee: 10, drops: 10, want: insufficient},
		{name: "OriginalBalanceAtReserve", fee: 25, drops: 10, atReserve: true, want: "tesSUCCESS"},
		{name: "CurrentBalanceAtReserve", fee: 10, drops: 11, want: "tesSUCCESS"},
		{name: "CurrentBalanceAboveReserve", fee: 10, drops: 12, want: "tesSUCCESS"},
		{name: "ReversedAssets", fee: 25, drops: 25, reverseAssets: true, want: insufficient},
		{name: "ReversedAssetsAtReserve", fee: 25, drops: 26, reverseAssets: true, want: "tesSUCCESS"},
		{name: "ReversedAssetsAboveReserve", fee: 25, drops: 27, reverseAssets: true, want: "tesSUCCESS"},
		{name: "USDFirst", fee: 10, drops: 12, reverseAmounts: true, want: insufficient},
		{name: "USDFirstReversedAssets", fee: 10, drops: 12, reverseAssets: true, reverseAmounts: true, want: insufficient},
		{name: "LPToken", fee: 10, lpToken: true, want: insufficient},
		{name: "LPTokenReversedAssets", fee: 25, lpToken: true, reverseAssets: true, want: insufficient},
		{name: "LPTokenAtReserve", fee: 10, lpToken: true, drops: 5, atReserve: true, want: "tesSUCCESS"},
		{name: "WithdrawAll", fee: 10, withdrawAll: true, want: insufficient},
		{name: "WithdrawAllReversedAssets", fee: 25, withdrawAll: true, reverseAssets: true, want: insufficient},
		{name: "WithdrawAllAtReserve", fee: 25, withdrawAll: true, drops: 5, atReserve: true, want: "tesSUCCESS"},
		{name: "ExistingLine", fee: 10, drops: 10, existingLine: true, want: "tesSUCCESS"},
		{name: "OneOwner", fee: 10, drops: 10, oneOwner: true, want: "tesSUCCESS"},
		{name: "BeforeFixAMMv1_2", fee: 10, drops: 10, disableFix: true, want: "tesSUCCESS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupWithdrawReserve(t, tc)
			user := env.Alice
			first, second := amm.XRP(), env.USD
			if tc.reverseAssets {
				first, second = second, first
			}
			builder := amm.AMMWithdraw(user, first, second)
			switch {
			case tc.lpToken:
				builder.LPToken().LPTokenIn(env.LPTokenAmountFromLedger(first, second, 5))
			case tc.withdrawAll:
				builder.WithdrawAll()
			default:
				a, b := tx.NewXRPAmount(tc.drops), env.GW.IOU("USD", 100)
				if tc.reverseAmounts {
					a, b = b, a
				}
				builder.TwoAsset().Amount(a).Amount2(b)
			}
			withdraw := builder.Build()
			withdraw.GetCommon().Fee = fmt.Sprint(tc.fee)
			pool := amm.AMMAccount(t, env, first, second)
			before := env.LastClosedLedger()
			balance, owners, seq := env.Balance(user), env.OwnerCount(user), env.Seq(user)
			poolBalance := env.Balance(pool)
			lp := env.ReadAMMData(first, second).LPTokenBalance
			result := env.SubmitSignedBinary(withdraw)
			env.Close()
			require.Equal(t, tc.want, result.Code)
			require.True(t, result.Applied)
			require.Equal(t, tc.fee, result.Fee)
			require.Equal(t, seq+1, env.Seq(user))
			usd := keylet.Line(user.ID, env.GW.ID, "USD")
			if result.Success {
				require.Equal(t, balance-tc.fee+uint64(tc.drops), env.Balance(user))
				require.Equal(t, poolBalance-uint64(tc.drops), env.Balance(pool))
				require.Positive(t, env.BalanceIOU(user, "USD", env.GW))
				require.NotEqual(t, lp, env.ReadAMMData(first, second).LPTokenBalance)
				require.Equal(t, !tc.withdrawAll, env.LedgerEntryExists(keylet.Line(user.ID, pool.ID, lp.Currency)))
				if !tc.existingLine && !tc.withdrawAll {
					owners++
				}
				require.Equal(t, owners, env.OwnerCount(user))
				return
			}
			require.Equal(t, balance-tc.fee, env.Balance(user))
			require.Equal(t, owners, env.OwnerCount(user))
			require.False(t, env.LedgerEntryExists(usd))
			require.Equal(t, lp, env.ReadAMMData(first, second).LPTokenBalance)
			for _, key := range []keylet.Keylet{
				keylet.Account(pool.ID), keylet.Account(env.GW.ID), keylet.Account(env.Bob.ID),
				keylet.Line(pool.ID, env.GW.ID, "USD"), keylet.Line(user.ID, pool.ID, lp.Currency),
				keylet.OwnerDir(user.ID), keylet.OwnerDir(pool.ID), keylet.OwnerDir(env.GW.ID),
			} {
				prev, err := before.Read(key)
				require.NoError(t, err)
				require.NotEmpty(t, prev)
				current, err := env.LastClosedLedger().Read(key)
				require.NoError(t, err)
				require.Equal(t, prev, current)
			}
			if tc.name == "FeeRestored" {
				requireWithdrawalFeeOnlyLedger(t, env, withdraw)
			}
		})
	}
}

func requireWithdrawalFeeOnlyLedger(t *testing.T, env *amm.AMMTestEnv, withdraw tx.Transaction) {
	t.Helper()
	id, err := tx.ComputeTransactionHash(withdraw)
	require.NoError(t, err)
	closed := env.LastClosedLedger()
	stored, found, err := closed.GetTransaction(id)
	require.NoError(t, err)
	require.True(t, found)
	_, meta, err := tx.SplitTxWithMetaBlobStrict(stored)
	require.NoError(t, err)
	// Signed five-transaction history closed by rippled 3.5.0.
	require.Equal(t, "2D6154D7FF154C7F274E097DD253150F6995D69124CA67D89118E62DEF21C7CE", fmt.Sprintf("%X", id))
	require.Len(t, meta, 151)
	require.Equal(t, "38F1C740E74AD6529F83408623B26627476C610FF9FBDDB1281995D9A5F9C9D0", fmt.Sprintf("%X", sha512half.Sum(meta)))
	const wantHeader = "00000007016345785A8F0F58" +
		"DDE11508C2B55E2B5F0EA47EC695880B808AD611909DD2815F61E9BB4B13343B" +
		"5E833A9C8BB46E6060201D80A69A905E3BF858AF6E8D70C3293C295B39B524B3" +
		"25B7520E8F2FD9BB087F10711B0F5AFC0BA34BE1C5E7BE82F67AA8DE7EDC6D73" +
		"31CA984831CA98520A00" +
		"02BC50F177D1648B55BF49EF5C25751CF4CD5C4D2BEEB0DC547D25E3EDF49427"
	require.Equal(t, wantHeader, fmt.Sprintf("%X", header.AddRaw(closed.Header(), true)))
}

func TestAMMWithdrawMPTReserveAfterXRPPayout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		units    int64
		drops    int64
		want     string
		received uint64
	}{
		{name: "ZeroRounded", units: 100, drops: 10, want: "tecINSUFFICIENT_RESERVE"},
		{name: "ZeroRoundedAtReserve", units: 100, drops: 11, want: "tesSUCCESS"},
		{name: "Positive", units: 137_500_000, drops: 10, want: "tecINSUFFICIENT_RESERVE"},
		{name: "PositiveAtReserve", units: 137_500_000, drops: 11, want: "tesSUCCESS", received: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupAMMWithdrawMPTFixture(t, tc.units)
			f.constrainReserve(t)
			env := f.env
			balance := env.Balance(env.Bob)
			w := amm.AMMWithdraw(env.Bob, amm.XRP(), f.asset).
				Amount(tx.NewXRPAmount(tc.drops)).Amount2(f.token.MPTAmount(2)).TwoAsset().Build()
			result := env.SubmitSignedBinary(w)
			env.Close()
			require.Equal(t, tc.want, result.Code)
			if result.Success {
				require.Equal(t, tc.received, f.holding(t).MPTAmount)
				require.Equal(t, uint32(3), env.OwnerCount(env.Bob))
				require.Equal(t, balance-env.BaseFee()+uint64(tc.drops), env.Balance(env.Bob))
				return
			}
			require.Equal(t, balance-env.BaseFee(), env.Balance(env.Bob))
			require.Equal(t, uint32(2), env.OwnerCount(env.Bob))
			id, err := mptutil.DecodeID(f.token.IssuanceID())
			require.NoError(t, err)
			require.False(t, env.LedgerEntryExists(keylet.MPTokenByID(id, env.Bob.ID)))
		})
	}
}
