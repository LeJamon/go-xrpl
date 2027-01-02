package offer

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mpt"
	offertx "github.com/LeJamon/go-xrpl/internal/tx/offer"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

type tickSizeBook struct {
	*jtx.TestEnv
	t *testing.T
}

func newTickSizeBook(t *testing.T, v2 bool, accounts ...*jtx.Account) tickSizeBook {
	t.Helper()
	cfg := genesis.DefaultConfig()
	cfg.Fees.ReserveBase, cfg.Fees.ReserveIncrement = 200_000_000, 50_000_000
	cfg.Amendments = amendment.AllSupportedRules().EnabledIDs()
	if v2 {
		cfg.Amendments = append(cfg.Amendments, amendment.FeatureMPTokensV2)
	}
	slices.SortFunc(cfg.Amendments, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	env := jtx.NewTestEnvWithConfig(t, cfg)
	if v2 {
		env.EnableFeature("MPTokensV2")
	}
	env.SetVerifySignatures(true)
	for _, acct := range accounts {
		env.FundAmount(acct, 10_000_000_000)
	}
	env.CloseToParentCloseTime(835360800)
	env.EnableOpenLedgerReplay()
	return tickSizeBook{env, t}
}

func (b tickSizeBook) setup(tr tx.Transaction) {
	b.t.Helper()
	jtx.RequireTxSuccess(b.t, b.SubmitSignedBinary(tr))
	b.Close()
}

func (b tickSizeBook) issue(issuer *jtx.Account, fee uint16, holders ...*jtx.Account) [24]byte {
	b.t.Helper()
	id := keylet.MakeMPTID(b.Seq(issuer), issuer.ID)
	issue := mpt.NewMPTokenIssuanceCreate(issuer.Address)
	issue.SetFlags(mpt.MPTokenIssuanceCreateFlagCanTrade | mpt.MPTokenIssuanceCreateFlagCanTransfer)
	maximum := uint64(math.MaxInt64)
	issue.MaximumAmount = &maximum
	if fee > 0 {
		issue.TransferFee = &fee
	}
	b.setup(issue)
	for _, holder := range holders {
		b.setup(mpt.NewMPTokenAuthorize(holder.Address, fmt.Sprintf("%X", id)))
	}
	return id
}

func (b tickSizeBook) bid(buyer *jtx.Account, usd, tokens tx.Amount, code string) uint32 {
	b.t.Helper()
	seq, balance := b.Seq(buyer), b.Balance(buyer)
	result := b.SubmitSignedBinary(offertx.NewOfferCreate(buyer.Address, usd, tokens))
	require.Equal(b.t, code, result.Code)
	b.Close()
	if code == "temDISABLED" {
		require.Zero(b.t, result.Fee)
		require.Zero(b.t, b.LastClosedLedger().TxCount())
		jtx.RequireSequence(b.t, b.TestEnv, buyer, seq)
		jtx.RequireBalance(b.t, b.TestEnv, buyer, balance)
	} else {
		require.Equal(b.t, b.BaseFee(), result.Fee)
		require.NotNil(b.t, result.Metadata)
		jtx.RequireSequence(b.t, b.TestEnv, buyer, seq+1)
		jtx.RequireBalance(b.t, b.TestEnv, buyer, balance-b.BaseFee())
	}
	return seq
}

// The rippled 3.5.0 ledger hashes include both the state root and the
// transaction root, so the signed closes also check the full metadata.
func TestMPTTickSizeDivision(t *testing.T) {
	for _, tc := range []struct {
		tick                uint8
		quantity, milliUSD  int64
		fee                 uint16
		code, wantUSD, hash string
	}{
		{0, 1_000_000, 557_139, 0, "tesSUCCESS", "557.139", "AD122E0773932A228C77B0D1112588389C791595B06316F33B4CC22CAFA67308"},
		{5, 1_000_000, 557_139, 0, "tesSUCCESS", "557.1341021783943", "371AD8ADAB549CF9CA8EB30921B0F0010B139D738FB67471B2EE2D44D582D5D9"},
		{9, 1_000_000, 557_139, 0, "tesSUCCESS", "557.1389972042932", "F1410679C6EEB8D5DDD1A69C5DAD0D7471B1F98319BEAA717060D173F7BA2DE4"},
		{5, 1_000_000_000_000_000, 557_139, 0, "tesSUCCESS", "557.1341021783943", "E1A131C426D4E2CFE5D84D5239671DD8CBFABEF5B7BEB57F0043F9CADBB77038"},
		{9, 1_000_000_000_000_000, 557_139, 0, "tesSUCCESS", "557.1389972042932", "4DE32DEBB0D62BF9A6EE73930BA7FF976BAB8316456AF18C32D46D67EA42C1CF"},
		{0, 7_000_000_000_000_000_000, 500_000, 0, "tesSUCCESS", "500", "1775190D319858481DDD0C034C098732AE81B8FE9EE74C699FDBF54F321FC84E"},
		{0, 7_000_000_000_000_000_000, 500_000, 50000, "tecKILLED", "", "B5DA2A9F8ECD5F48390A3FB7A280F443337BC7176583D7C03D12A735C9D10A8A"},
		{3, 7_000_000_000_000_000_000, 500_000, 0, "tesSUCCESS", "500", "7D312E6D77825B500DC96C88800708395C0667D7DEE0E4C22FC62CB8E3B04FC4"},
		{3, 7_000_000_000_000_000_000, 500_000, 50000, "tecKILLED", "", "BCA0A7093D36A72B917D0477F33F6E4ECA9F9860C18C9625C5BCBAECD6552655"},
		{5, 7_000_000_000_000_000_000, 500_000, 0, "tesSUCCESS", "500", "1CA6C022374EB4D004F2F961A75B22877F99FAD0886BDE7083FC162F3A5BA1EF"},
		{5, 7_000_000_000_000_000_000, 500_000, 50000, "tecKILLED", "", "7AF3B9A9BA5CD25B4B4A9C5AAD4138490DCEB832F0609E7217AFCE8802F3B3D1"},
		{9, 7_000_000_000_000_000_000, 500_000, 0, "tesSUCCESS", "500", "4EF747F80A6C76E9B443A61C0EFDAC01AAA36F2A1277E42CE2830270323A7D96"},
		{9, 7_000_000_000_000_000_000, 500_000, 50000, "tecKILLED", "", "2B1B507A069200A4D45C4747811EA97B3EB7E04CB789EFDBB6CA8826ADC5136E"},
		{15, 7_000_000_000_000_000_000, 500_000, 0, "tesSUCCESS", "500", "65151BBCBAFB0ED3F2829AC78CE6B26BBB33B58077D8809059F9AD2D61934D70"},
		{15, 7_000_000_000_000_000_000, 500_000, 50000, "tecKILLED", "", "2398B9D1848E47F24BEB67C45DBCB38C6367B1CF9E64F32CFED690713448D609"},
		{5, 7_000_000_000_000_000_000, 500_000, 0, "temDISABLED", "", "EB3ACF58A25B0661FA0DD650CBD3414DE2DE46FF5E935065D132839E5DC4DF2A"},
	} {
		name := fmt.Sprintf("tick=%d/units=%d/fee=%d/%s", tc.tick, tc.quantity, tc.fee, tc.code)
		t.Run(name, func(t *testing.T) {
			alice, bob := jtx.NewAccount("alice"), jtx.NewAccount("bob")
			gw, mint := jtx.NewAccount("gw"), jtx.NewAccount("mint")
			book := newTickSizeBook(t, tc.code != "temDISABLED", alice, bob, gw, mint)
			if tc.tick > 0 {
				book.setup(accountset.AccountSet(gw).TickSize(tc.tick).Build())
			}
			usd := func(n int64) tx.Amount { return state.NewIssuedAmountFromValue(n, -3, "USD", gw.Address) }
			book.setup(trustset.TrustSet(alice, usd(2*tc.milliUSD)).Build())
			book.setup(payment.PayIssued(gw, alice, usd(2*tc.milliUSD)).Build())
			id := book.issue(mint, tc.fee, alice)
			tokens := state.NewMPTAmountWithIssuanceID(tc.quantity, mint.Address, fmt.Sprintf("%X", id))
			seq := book.bid(alice, usd(tc.milliUSD), tokens, tc.code)
			if tc.wantUSD == "" {
				RequireNoOfferInLedger(t, book.TestEnv, alice, seq)
			} else {
				order := GetOffer(book.TestEnv, alice, seq)
				require.NotNil(t, order)
				require.Equal(t, tc.wantUSD, order.TakerGets.Value())
				require.Equal(t, "USD", order.TakerGets.Currency)
				require.Equal(t, gw.Address, order.TakerGets.Issuer)
				require.Equal(t, tokens.Value(), order.TakerPays.Value())
				require.Equal(t, tokens.MPTIssuanceID(), order.TakerPays.MPTIssuanceID())
			}
			require.Equal(t, tc.hash, fmt.Sprintf("%X", book.LastClosedLedger().Hash()))
		})
	}
}

func TestMPTTickSizeDivisionRemainder(t *testing.T) {
	const quantity = 5_000_000_000_000_000_000
	const price = 5_000_000_000_000_000
	for _, tc := range []struct {
		tick uint8
		hash string
	}{
		{3, "480C4708B1A73827D3A2589882D4AA5BCA2D9988842B1ACE6BD88AF4B5504033"},
		{5, "F9831E31400609F6E70A36C133AB26E08DDAAB70C3234ECCA12460F5D69EE591"},
		{9, "4D89E10266E4DFF9BE94060DD558FE73ECCFA91986FAA3F3BC42829D71EA1399"},
		{15, "427253A1907E8243F4CA45906FB1BE9DE4A6D4AFBCC05D1CEA88EEF1CF8AD4C0"},
	} {
		t.Run(fmt.Sprintf("tick=%d", tc.tick), func(t *testing.T) {
			alice, bob := jtx.NewAccount("alice"), jtx.NewAccount("bob")
			gw, mint := jtx.NewAccount("gw"), jtx.NewAccount("mint")
			book := newTickSizeBook(t, true, alice, bob, gw, mint)
			book.setup(accountset.AccountSet(gw).TickSize(tc.tick).Build())
			usd := func(n int64) tx.Amount { return state.NewIssuedAmountFromValue(n, 0, "USD", gw.Address) }
			for _, who := range []*jtx.Account{alice, bob} {
				book.setup(trustset.TrustSet(who, usd(2*price)).Build())
			}
			book.setup(payment.PayIssued(gw, alice, usd(2*price)).Build())
			id := book.issue(gw, 0, alice, bob)
			tokens := func(n int64) tx.Amount { return state.NewMPTAmountWithIssuanceID(n, gw.Address, fmt.Sprintf("%X", id)) }
			book.setup(payment.PayIssued(gw, bob, tokens(1000)).Build())
			ask := book.Seq(bob)
			book.setup(offertx.NewOfferCreate(bob.Address, tokens(1000), usd(1)))
			bid := book.bid(alice, usd(price), tokens(quantity), "tesSUCCESS")
			RequireNoOfferInLedger(t, book.TestEnv, bob, ask)
			remainder := GetOffer(book.TestEnv, alice, bid)
			require.NotNil(t, remainder)
			require.Equal(t, tokens(quantity-1000).Value(), remainder.TakerPays.Value())
			require.Equal(t, usd(price-1).Value(), remainder.TakerGets.Value())
			require.Equal(t, tc.hash, fmt.Sprintf("%X", book.LastClosedLedger().Hash()))
		})
	}
}

func TestMPTTickSizeDivisionCross(t *testing.T) {
	for _, tc := range []struct {
		tick     uint8
		quantity int64
		hash     string
	}{
		{5, 500_000, "D04EEBB9AF2643BAA5F242FEF923BA5024F32CFBDDB56F8AF6743DF36168BC39"},
		{0, 5_000_000_000_000_000_000, "149954262BF39A0F674E119A5FF2946B167DBB10E4A326159EB0C77480E49E10"},
		{5, 5_000_000_000_000_000_000, "74B52E947506705387BA670994BB1F5FAA14154ED0119199F6B6358E28F85803"},
		{15, 5_000_000_000_000_000_000, "BFFFEF6E3612C27A0FD27A2595F21EF101F5645F8354D2459A641F71FE2E8BD8"},
	} {
		t.Run(fmt.Sprintf("tick=%d/units=%d", tc.tick, tc.quantity), func(t *testing.T) {
			alice, bob, gw := jtx.NewAccount("alice"), jtx.NewAccount("bob"), jtx.NewAccount("gateway")
			book := newTickSizeBook(t, true, alice, bob, gw)
			book.setup(trustset.TrustSet(alice, gw.IOU("USD", 1000)).Build())
			book.setup(payment.PayIssued(gw, alice, gw.IOU("USD", 100)).Build())
			if tc.tick > 0 {
				book.setup(accountset.AccountSet(gw).TickSize(tc.tick).Build())
			}
			id := book.issue(gw, 0, alice, bob)
			tokens := state.NewMPTAmountWithIssuanceID(tc.quantity, gw.Address, fmt.Sprintf("%X", id))
			book.setup(payment.PayIssued(gw, bob, tokens).Build())
			ask := book.Seq(bob)
			book.setup(offertx.NewOfferCreate(bob.Address, tokens, gw.IOU("USD", 1)))
			RequireOfferInLedger(t, book.TestEnv, bob, ask)
			bid := book.bid(alice, gw.IOU("USD", 1), tokens, "tesSUCCESS")
			RequireNoOfferInLedger(t, book.TestEnv, bob, ask)
			RequireNoOfferInLedger(t, book.TestEnv, alice, bid)
			raw, err := book.LedgerEntry(keylet.MPTokenByID(id, alice.ID))
			require.NoError(t, err)
			holding, err := state.ParseMPToken(raw)
			require.NoError(t, err)
			require.Equal(t, uint64(tc.quantity), holding.MPTAmount)
			require.Equal(t, tc.hash, fmt.Sprintf("%X", book.LastClosedLedger().Hash()))
		})
	}
}
