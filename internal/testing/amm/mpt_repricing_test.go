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
	offertest "github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/rpcenv"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/amm"
	"github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/offer"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

type repricingMarket struct {
	*jtx.TestEnv
	user, maker, dest *jtx.Account
	a, b              [24]byte
	pool              [20]byte
}

func newRepricingMarket(t *testing.T) repricingMarket {
	t.Helper()
	cfg := genesis.DefaultConfig()
	cfg.Fees.ReserveBase, cfg.Fees.ReserveIncrement = 200_000_000, 50_000_000
	cfg.Amendments = append(amendment.AllSupportedRules().EnabledIDs(), amendment.FeatureMPTokensV2)
	slices.SortFunc(cfg.Amendments, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	env := jtx.NewTestEnvWithConfig(t, cfg)
	env.EnableFeature("MPTokensV2")
	env.SetVerifySignatures(true)
	env.EnableOpenLedgerReplay()
	env.SetOpenLedger(false)
	env.Close()
	issuer, user := jtx.NewAccount("indigo"), jtx.NewAccount("yellow")
	maker, dest := jtx.NewAccount("gold"), jtx.NewAccount("violet")
	for _, acct := range []*jtx.Account{issuer, user, maker, dest} {
		env.FundAmount(acct, 10_000_000_000)
	}
	env.Close()
	setup := func(tr tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
		env.Close()
	}
	create := func() [24]byte {
		t.Helper()
		id := keylet.MakeMPTID(env.Seq(issuer), issuer.ID)
		issue := mpt.NewMPTokenIssuanceCreate(issuer.Address)
		issue.SetFlags(mpt.MPTokenIssuanceCreateFlagCanTrade | mpt.MPTokenIssuanceCreateFlagCanTransfer)
		maximum := uint64(100_000)
		issue.MaximumAmount = &maximum
		setup(issue)
		for _, acct := range []*jtx.Account{dest, maker, user} {
			setup(mpt.NewMPTokenAuthorize(acct.Address, fmt.Sprintf("%X", id)))
			if acct != dest {
				setup(payment.NewPayment(issuer.Address, acct.Address, repricingToken(id, 1000)))
			}
		}
		return id
	}
	a, b := create(), create()
	pool := amm.NewAMMCreate(maker.Address, repricingToken(a, 10), repricingToken(b, 50), 0)
	pool.Fee = "50000000"
	setup(pool)
	setup(offer.NewOfferCreate(maker.Address, repricingToken(b, 10), repricingToken(a, 10)))
	raw, err := env.LedgerEntry(keylet.AMMAsset(keylet.MPTSide(a), keylet.MPTSide(b)))
	require.NoError(t, err)
	entry, err := amm.ParseAMMData(raw)
	require.NoError(t, err)
	require.Equal(t, "0EFE853DB412423976D947E1341CB136ABF7BD727E9BD3052D5321C6A9ED5965", fmt.Sprintf("%X", env.LastClosedLedger().Hash()))
	return repricingMarket{env, user, maker, dest, a, b, entry.Account}
}

func repricingToken(id [24]byte, n int64) tx.Amount {
	return state.NewMPTAmountWithIssuanceID(n, state.EncodeAccountIDSafe(mptutil.Issuer(id)), fmt.Sprintf("%X", id))
}

func (m repricingMarket) requireBalance(t *testing.T, acct [20]byte, id [24]byte, expected uint64) {
	t.Helper()
	raw, err := m.LedgerEntry(keylet.MPTokenByID(id, acct))
	require.NoError(t, err)
	holding, err := state.ParseMPToken(raw)
	require.NoError(t, err)
	require.Equal(t, expected, holding.MPTAmount)
}

func (m repricingMarket) requireOffer(t *testing.T, owner *jtx.Account, pays, gets int64) {
	t.Helper()
	orders := offertest.OffersOnAccount(m.TestEnv, owner)
	if pays == 0 {
		require.Empty(t, orders)
		return
	}
	require.Len(t, orders, 1)
	require.Equal(t, fmt.Sprint(pays), orders[0].TakerPays.Value())
	require.Equal(t, fmt.Sprint(gets), orders[0].TakerGets.Value())
}

func TestAMMRepricingSettlement(t *testing.T) {
	const (
		passive = offer.OfferCreateFlagPassive
		ioc     = offer.OfferCreateFlagImmediateOrCancel
		fok     = offer.OfferCreateFlagFillOrKill
		sell    = offer.OfferCreateFlagSell
	)
	// The rippled 3.5.0 close hashes include all directory changes and serialized metadata.
	for _, tc := range []struct {
		name                         string
		cross                        bool
		want, limit                  int64
		flags                        uint32
		code                         string
		paid, received, poolA, poolB uint64
		makerLeft, bidPays, bidGets  int64
		hash                         string
	}{
		{
			name: "first fill", want: 27, limit: 12, code: "tesSUCCESS",
			paid: 12, received: 27, poolA: 22, poolB: 23, makerLeft: 10,
			hash: "B3B306C64B70B6887F0AF8A40C218562BD2BFFB5A51A39ADA0D2F37562DD8414",
		},
		{
			name: "one extra unit", want: 28, limit: 13, code: "tesSUCCESS",
			paid: 13, received: 28, poolA: 22, poolB: 23, makerLeft: 9,
			hash: "D2604E4C353F2A51B5376FCA36E873B690D84B85721477C5D653B5A849D45E68",
		},
		{
			name: "short", want: 30, limit: 14, code: "tecPATH_PARTIAL",
			paid: 0, received: 0, poolA: 10, poolB: 50, makerLeft: 10,
			hash: "CC56EB2C8CEAC73323610480B55F7D4F751006021600F1C4CF4EB4C059894473",
		},
		{
			name: "exact", want: 30, limit: 15, code: "tesSUCCESS",
			paid: 15, received: 30, poolA: 22, poolB: 23, makerLeft: 7,
			hash: "883C005C5432FDBC3ED4A1847868B27B13D38799DC4F4A452244F0470960127B",
		},
		{
			name: "explicit path", want: 30, limit: 100, flags: payment.PaymentFlagNoDirectRipple, code: "tesSUCCESS",
			paid: 15, received: 30, poolA: 22, poolB: 23, makerLeft: 7,
			hash: "5F8A6ECECB5D224B3240DEF75AAAE0D502C0B237EA318B1683535CE9A8B78FE3",
		},
		{
			name: "partial delivery", want: 100, limit: 15, flags: payment.PaymentFlagPartialPayment, code: "tesSUCCESS",
			paid: 15, received: 30, poolA: 22, poolB: 23, makerLeft: 7,
			hash: "B4A3AA45459C386011F589604529E6DBC9B656B31CEE5BBDB9F87FDE8F8793E0",
		},
		{
			name: "buy", cross: true, want: 50, limit: 90, code: "tesSUCCESS",
			paid: 39, received: 47, poolA: 39, poolB: 13, bidPays: 3, bidGets: 6,
			hash: "52FC1A5B1B10B0A3EBB378FBDDE1100507D278C30766FF9B60DEAD6C41851B65",
		},
		{
			name: "passive", cross: true, want: 50, limit: 90, flags: passive, code: "tesSUCCESS",
			paid: 39, received: 47, poolA: 39, poolB: 13, bidPays: 3, bidGets: 6,
			hash: "87825A0B9D7E5EBA23B94E55F8D0573FA6653B31BCC9DCF8BCBF7D8E87EA63C5",
		},
		{
			name: "immediate", cross: true, want: 50, limit: 90, flags: ioc, code: "tesSUCCESS",
			paid: 39, received: 47, poolA: 39, poolB: 13,
			hash: "7C8D8B25A90D3C5F3150DA993F7380F8580B22AC76513600F2A0913A9BFC483A",
		},
		{
			name: "kill", cross: true, want: 50, limit: 90, flags: fok, code: "tecKILLED",
			paid: 0, received: 0, poolA: 10, poolB: 50, makerLeft: 10,
			hash: "92B7C8DBD377C591E5E65EE46DE9A3B0F5A37FFC1ADEF6468850E462BB14A41E",
		},
		{
			name: "sell", cross: true, want: 50, limit: 90, flags: sell, code: "tesSUCCESS",
			paid: 39, received: 47, poolA: 39, poolB: 13, bidPays: 28, bidGets: 51,
			hash: "34A947BF398A170531C2F7238C3A96FC6DBFC88AC9435223567A7D73BAC2B034",
		},
		{
			name: "sell immediate", cross: true, want: 30, limit: 30, flags: sell | ioc, code: "tesSUCCESS",
			paid: 23, received: 38, poolA: 23, poolB: 22,
			hash: "30521121C2E0A22D944899562261978267108E2723B0C5F1BEC8F272BD6AECE0",
		},
		{
			name: "sell kill", cross: true, want: 30, limit: 30, flags: sell | fok, code: "tecKILLED",
			paid: 0, received: 0, poolA: 10, poolB: 50, makerLeft: 10,
			hash: "5FED1214C5A16AA3F7F05FCF6F8CB77301263653B183BC81FC9785DEB5BBCD3C",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newRepricingMarket(t)
			seq, balance := m.Seq(m.user), m.Balance(m.user)
			makerOwners := m.OwnerCount(m.maker)
			var tr tx.Transaction
			out, limit := repricingToken(m.b, tc.want), repricingToken(m.a, tc.limit)
			if tc.cross {
				bid := offer.NewOfferCreate(m.user.Address, limit, out)
				bid.SetFlags(tc.flags)
				tr = bid
			} else {
				pay := payment.NewPayment(m.user.Address, m.dest.Address, out)
				pay.SendMax = &limit
				if tc.flags != 0 {
					pay.SetFlags(tc.flags)
				}
				if tc.flags == payment.PaymentFlagNoDirectRipple {
					pay.Paths = [][]payment.PathStep{{{MPTIssuanceID: out.MPTIssuanceID()}}}
				}
				tr = pay
			}
			result := m.SubmitSignedBinary(tr)
			require.Equal(t, tc.code, result.Code)
			m.Close()
			require.Equal(t, uint64(10), result.Fee)
			jtx.RequireBalance(t, m.TestEnv, m.user, balance-10)
			jtx.RequireSequence(t, m.TestEnv, m.user, seq+1)
			m.requireBalance(t, m.user.ID, m.a, 1000-tc.paid)
			if tc.cross {
				m.requireBalance(t, m.user.ID, m.b, 1000+tc.received)
			} else {
				m.requireBalance(t, m.dest.ID, m.b, tc.received)
				if tc.flags == payment.PaymentFlagPartialPayment {
					require.NotNil(t, result.Metadata)
					require.NotNil(t, result.Metadata.DeliveredAmount)
					require.Equal(t, fmt.Sprint(tc.received), result.Metadata.DeliveredAmount.Value())
				}
			}
			m.requireBalance(t, m.pool, m.a, tc.poolA)
			m.requireBalance(t, m.pool, m.b, tc.poolB)
			makerSold := uint64(10 - tc.makerLeft)
			m.requireBalance(t, m.maker.ID, m.a, 990+makerSold)
			m.requireBalance(t, m.maker.ID, m.b, 950-makerSold)
			m.requireOffer(t, m.maker, tc.makerLeft, tc.makerLeft)
			m.requireOffer(t, m.user, tc.bidPays, tc.bidGets)
			if tc.makerLeft == 0 {
				makerOwners--
			}
			userOwners := uint32(2)
			if tc.bidPays != 0 {
				userOwners++
			}
			jtx.RequireOwnerCount(t, m.TestEnv, m.maker, makerOwners)
			jtx.RequireOwnerCount(t, m.TestEnv, m.user, userOwners)
			require.Equal(t, tc.hash, fmt.Sprintf("%X", m.LastClosedLedger().Hash()))
		})
	}
}

func TestAMMRepricingQuotes(t *testing.T) {
	m := newRepricingMarket(t)
	rpc := rpcenv.Wrap(t, m.TestEnv)
	type object = map[string]any
	source, destination := fmt.Sprintf("%X", m.a), fmt.Sprintf("%X", m.b)
	for _, tc := range []struct{ out, limit, paid, received string }{
		{"27", "", "12", ""},
		{"30", "", "15", ""},
		{"50", "", "51", ""},
		{"-1", "12", "12", "27"},
		{"-1", "13", "13", "28"},
		{"-1", "15", "15", "30"},
	} {
		t.Run("out="+tc.out+"/limit="+tc.limit, func(t *testing.T) {
			req := object{
				"ledger_index":        "closed",
				"source_account":      m.user.Address,
				"destination_account": m.dest.Address,
				"destination_amount":  object{"mpt_issuance_id": destination, "value": tc.out},
				"source_currencies":   []object{{"mpt_issuance_id": source}},
			}
			if tc.limit != "" {
				req["send_max"] = object{"mpt_issuance_id": source, "value": tc.limit}
			}
			reply, err := rpc.RPC("ripple_path_find", req)
			require.Nil(t, err)
			alternatives := reply.(object)["alternatives"].([]any)
			require.Len(t, alternatives, 1)
			alt := alternatives[0].(object)
			require.Equal(t, object{"mpt_issuance_id": source, "value": tc.paid}, alt["source_amount"])
			if tc.limit != "" {
				require.Equal(t, object{"mpt_issuance_id": destination, "value": tc.received}, alt["destination_amount"])
			}
		})
	}
}
