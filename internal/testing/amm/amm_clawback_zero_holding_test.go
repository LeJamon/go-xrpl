package amm_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	ammtest "github.com/LeJamon/go-xrpl/internal/testing/amm"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

type zeroClawbackCase struct {
	name                      string
	xrp, returnBoth           bool
	removeFirst, removeSecond bool
	cleanup, disableRounding  bool
	legacy                    bool
	balance                   uint64
	result                    ter.Result
	metaBytes                 int
	ledgerHash                string
}

func TestAMMClawbackZeroHolding(t *testing.T) {
	// Closed ledger hashes from rippled 3.5.0 cover the pool, LP supply and exact transaction metadata.
	for _, tc := range []zeroClawbackCase{
		{name: "existing holdings", result: ter.TesSUCCESS, metaBytes: 1174, ledgerHash: "389B6E4BABE4360557721C78356D42E3B6BC39CC0640A431A7F328E487E5D7DE"},
		{name: "first leg", xrp: true, removeFirst: true, result: ter.TesSUCCESS, metaBytes: 1381, ledgerHash: "654C46F6D4DD41512AD8D2B79C348F6B953120A49D851B9B34D16F85DD430C85"},
		{name: "both missing", removeFirst: true, removeSecond: true, result: ter.TesSUCCESS, metaBytes: 1619, ledgerHash: "53EAB1D3F1C02B4A2240D37C56F12154211E7F6FBB29F5DD25C8BDE7BED9C4F0"},
		{name: "return both", removeSecond: true, returnBoth: true, result: ter.TesSUCCESS, metaBytes: 1531, ledgerHash: "C20C3741F7F338D946879968AE6FE1EC49996E83BC5BE3339534F8724FEBBD8A"},
		{name: "cleanup without rounding fix", cleanup: true, disableRounding: true, removeSecond: true, result: ter.TesSUCCESS, metaBytes: 1531, ledgerHash: "99C0572515C565859C0C9CA5811B29931317AC6A8F33DEE63518BB3C7FF49796"},
		{name: "reject before creating", cleanup: true, removeFirst: true, removeSecond: true, result: ter.TecAMM_FAILED, metaBytes: 151, ledgerHash: "36E2053111DBF455B7BF507FC88DF69388E68D8CDE1ADD2F255C8B31E24E2F05"},
		{name: "exact reserve", balance: 350_000_000, removeSecond: true, result: ter.TesSUCCESS, metaBytes: 1531, ledgerHash: "163C0C4332D1F6427BE76A0495FE7EC2C10DB2246503F28D028FFEC18100410E"},
		{name: "one drop short", balance: 349_999_999, removeSecond: true, result: ter.TecINSUFFICIENT_RESERVE, metaBytes: 151, ledgerHash: "3FCA732DE34C044923EB85B72A28DED6074C6E215893FA9DCE0040049B3BB01D"},
		{name: "nine drops short", balance: 349_999_991, removeSecond: true, result: ter.TecINSUFFICIENT_RESERVE, metaBytes: 151, ledgerHash: "6BC268BB5DC0C43138C1EC7BCAA6AADB3702EF2D3EC64005ECBB6DA6D0AE76B0"},
	} {
		t.Run(tc.name, tc.run)
	}
}

func TestAMMClawbackZeroReturn(t *testing.T) {
	for _, tc := range []zeroClawbackCase{
		{name: "missing first", xrp: true, removeFirst: true, result: ter.TecNO_AUTH, metaBytes: 151, ledgerHash: "CA3059230A662FAFEB6C9AAFC8B834EF59D9417CD673C523756457D5E62B1851"},
		{name: "existing first", xrp: true, result: ter.TesSUCCESS, metaBytes: 1150, ledgerHash: "FDB9B51BF1868FA5D0824CD8CCD7A2973DCE1FC2727B91803E6B616910C92185"},
		{name: "missing second", returnBoth: true, removeSecond: true, result: ter.TecNO_AUTH, metaBytes: 151, ledgerHash: "271EA03597AEC0E446526E92D4F0796846EFD0BA7ECD20EF156A8AF9DEEA947E"},
		{name: "existing second", returnBoth: true, result: ter.TesSUCCESS, metaBytes: 1174, ledgerHash: "59D738685AF08382075F6B7D02B7774B247FA1137BBAA74E9F7932EAEA5D33AE"},
		{name: "no second return", removeSecond: true, result: ter.TesSUCCESS, metaBytes: 1174, ledgerHash: "B3FB1BA49D2C9E46F435670A915CAF32A5D1B664786487E378A6643DEFC6CB32"},
		{name: "reject rounded first", cleanup: true, xrp: true, removeFirst: true, result: ter.TecAMM_FAILED, metaBytes: 151, ledgerHash: "CE39F05892CDE705743AE9DF1775A6D68399BB9C447C132F69584713D70603E3"},
		{name: "reject rounded second", cleanup: true, returnBoth: true, removeSecond: true, result: ter.TecAMM_FAILED, metaBytes: 151, ledgerHash: "EB00010A3D8451894EBA778C5F345F298BD4F91F25AF367AC9D9E60FDE40EAF8"},
	} {
		tc.legacy = true
		t.Run(tc.name, tc.run)
	}
}

func (tc zeroClawbackCase) run(t *testing.T) {
	cfg := genesis.DefaultConfig()
	cfg.Fees.ReserveBase = 200_000_000
	cfg.Fees.ReserveIncrement = 50_000_000
	cfg.Amendments = amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Build().EnabledIDs()
	cfg.Amendments = append(cfg.Amendments, amendment.FeatureMPTokensV2)
	var disabled []string
	if tc.legacy {
		disabled = append(disabled, "fixAMMv1_2")
	}
	if !tc.cleanup {
		disabled = append(disabled, "fixCleanup3_4_0")
	}
	if tc.disableRounding {
		disabled = append(disabled, "fixAMMClawbackRounding")
	}
	for _, name := range disabled {
		cfg.Amendments = slices.DeleteFunc(cfg.Amendments, func(id [32]byte) bool { return id == amendment.FeatureID(name) })
	}
	slices.SortFunc(cfg.Amendments, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	env := jtx.NewTestEnvWithConfig(t, cfg)
	env.EnableFeature("MPTokensV2")
	for _, name := range disabled {
		env.DisableFeature(name)
	}
	env.SetVerifySignatures(true)
	issuer, holder, other := jtx.NewAccount("az-issuer"), jtx.NewAccount("az-first"), jtx.NewAccount("az-second")
	for _, acc := range []*jtx.Account{issuer, holder, other} {
		env.FundAmount(acc, 10_000_000_000_000)
	}
	env.CloseToParentCloseTime(835360800)
	env.EnableOpenLedgerReplay()
	submit := func(tr tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
		env.Close()
	}
	var holdings []keylet.Keylet
	issue := func(n int64) (tx.Amount, tx.Asset) {
		t.Helper()
		id := keylet.MakeMPTID(env.Seq(issuer), issuer.ID)
		holdings = append(holdings, keylet.MPTokenByID(id, holder.ID))
		asset := tx.Asset{MPTIssuanceID: fmt.Sprintf("%X", id)}
		create := mpt.NewMPTokenIssuanceCreate(issuer.Address)
		create.SetFlags(mpt.MPTokenIssuanceCreateFlagCanTrade | mpt.MPTokenIssuanceCreateFlagCanTransfer | mpt.MPTokenIssuanceCreateFlagCanClawback)
		submit(create)
		amount := state.NewMPTAmountWithIssuanceID(n, issuer.Address, asset.MPTIssuanceID)
		for _, acc := range []*jtx.Account{holder, other} {
			submit(mpt.NewMPTokenAuthorize(acc.Address, asset.MPTIssuanceID))
			submit(payment.PayIssued(issuer, acc, amount).Build())
		}
		return amount, asset
	}
	size, request := int64(3000), int64(500)
	if tc.xrp {
		size, request = 3, 1
	}
	x, first := issue(size)
	y, second := ammtest.XRPAmount(333000), ammtest.XRP()
	if !tc.xrp {
		y, second = issue(3)
	}
	submit(ammtest.AMMCreate(holder, x, y).Fee("50000000").Build())
	submit(ammtest.AMMDeposit(other, first, second).Amount(x).Amount2(y).TwoAsset().Build())
	removed := [2]bool{tc.removeFirst, tc.removeSecond}
	for i, key := range holdings {
		if removed[i] {
			del := mpt.NewMPTokenAuthorize(holder.Address, [2]tx.Asset{first, second}[i].MPTIssuanceID)
			del.SetFlags(mpt.MPTokenAuthorizeFlagUnauthorize)
			submit(del)
			require.False(t, env.LedgerEntryExists(key))
		}
	}
	if tc.balance != 0 {
		for _, acc := range []*jtx.Account{holder, issuer} {
			submit(payment.Pay(acc, other, env.Balance(acc)-tc.balance-env.BaseFee()).Build())
			require.Equal(t, tc.balance, env.Balance(acc))
		}
	}
	claw := ammtest.AMMClawback(issuer, holder.Address, first, second).Amount(state.NewMPTAmountWithIssuanceID(request, issuer.Address, first.MPTIssuanceID))
	if tc.returnBoth {
		claw.ClawTwoAssets()
	}
	tr := claw.Build()
	balance, seq := env.Balance(issuer), env.Seq(issuer)
	result := env.SubmitSignedBinary(tr)
	require.Equal(t, tc.result.String(), result.Code)
	require.True(t, result.Applied)
	env.Close()
	require.Equal(t, balance-10, env.Balance(issuer))
	require.Equal(t, seq+1, env.Seq(issuer))
	owners := uint32(1) // LP token trust line
	for i, key := range holdings {
		present := !removed[i] || (!tc.legacy && tc.result == ter.TesSUCCESS)
		jtx.RequireOwnerDirectoryContains(t, env, holder, key.Key, present)
		require.Equal(t, present, env.LedgerEntryExists(key))
		if present {
			owners++
			raw, err := env.LedgerEntry(key)
			require.NoError(t, err)
			token, err := state.ParseMPToken(raw)
			require.NoError(t, err)
			require.Zero(t, token.Flags)
			require.Zero(t, token.MPTAmount)
		}
	}
	require.Equal(t, owners, env.OwnerCount(holder))
	id, err := tx.ComputeTransactionHash(tr)
	require.NoError(t, err)
	closed := env.LastClosedLedger()
	blob, found, err := closed.GetTransaction(id)
	require.NoError(t, err)
	require.True(t, found)
	_, meta, err := tx.SplitTxWithMetaBlobStrict(blob)
	require.NoError(t, err)
	require.Equal(t, tc.metaBytes, len(meta))
	require.Equal(t, tc.ledgerHash, fmt.Sprintf("%X", closed.Hash()))
}
