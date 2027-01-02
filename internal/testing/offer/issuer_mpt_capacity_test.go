package offer

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mpt"
	offertx "github.com/LeJamon/go-xrpl/internal/tx/offer"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestIssuerMPTOfferCapacity(t *testing.T) {
	const (
		ioc = offertx.OfferCreateFlagImmediateOrCancel
		fok = offertx.OfferCreateFlagFillOrKill
	)
	// The rippled 3.5.0 hashes cover each signed close, including metadata and directories.
	// MPTokensV2 is explicitly enabled except in the supported-only control.
	for _, tc := range []struct {
		name                   string
		max                    uint64
		fee                    uint16
		existing               bool
		buy                    int64
		flags                  uint32
		result                 string
		fill, askLeft, bidLeft int64
		hash                   string
	}{
		{"supported", 110, 25000, false, 100, 0, "temDISABLED", 0, 0, 0, "1AC4821A61CA2E308A436FE980731F517E371F96419AFD17B723C3670B1F1F85"},
		{"no fee", 110, 0, false, 100, 0, "tesSUCCESS", 10, 0, 90, "8A2CB6C74565B8058356C6B7274FF9CCF976EF92FC7EC9D35C9D6555BCEE161F"},
		{"partial", 110, 25000, false, 7, 0, "tesSUCCESS", 7, 93, 0, "91FD09191351B8DA0BDBF726B240D5DAFE162F0437487D45A6DC439766586D33"},
		{"exact", 110, 25000, false, 8, 0, "tesSUCCESS", 8, 0, 0, "0E4091BFB5D294AECE6A025C079371B2878647E8E277998ABBE12F58CB71F5F2"},
		{"new holding", 110, 25000, false, 100, 0, "tesSUCCESS", 8, 0, 92, "4E7D211D6C5E5037143265A96FA6D4D53BF1019B88F674F7695011C265ABA26B"},
		{"existing holding", 110, 25000, true, 100, 0, "tesSUCCESS", 8, 0, 92, "A829FE53A72D7C297BB7F95BDC9C572E275100A37C09BC522CF932BD6A056465"},
		{"rollback", 210, 25000, false, 100, fok, "tecKILLED", 0, 100, 0, "FFB8C159EE97D6DADEDBD75DA29946B08CCAFC1859CE215F8327D77059C59FA7"},
		{"25 percent clipped", 224, 25000, false, 100, ioc, "tesSUCCESS", 99, 0, 0, "FF1A2880C56AE443BD57C4477CCFB91B259940867744DAC30AF60903087F0C90"},
		{"25 percent funded", 225, 25000, false, 100, fok, "tesSUCCESS", 100, 0, 0, "88C3153D01490A12D38F2FFA7AF0CFD19DA9D07E4E9570953CB6896BA7D7ABC8"},
		{"50 percent clipped", 249, 50000, false, 100, ioc, "tesSUCCESS", 99, 0, 0, "54C1296480BDF7D51713DD83533771A614210F1A7C85C1E5E2CA9CCD80186973"},
		{"50 percent funded", 250, 50000, false, 100, fok, "tesSUCCESS", 100, 0, 0, "5BA67F9AA6D97A67FB528A846AC7BB8F70EA5C069F94D72B84990719896FA6E5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v2 := tc.result != "temDISABLED"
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
			issuer, holder, buyer := jtx.NewAccount("ask"), jtx.NewAccount("holder"), jtx.NewAccount("buyer")
			for _, acct := range []*jtx.Account{issuer, holder, buyer} {
				env.FundAmount(acct, 10_000_000_000)
			}
			env.CloseToParentCloseTime(835360800)
			env.EnableOpenLedgerReplay()
			submit := func(tr tx.Transaction, code string) jtx.TxResult {
				t.Helper()
				res := env.SubmitSignedBinary(tr)
				require.Equal(t, code, res.Code)
				env.Close()
				return res
			}
			id := keylet.MakeMPTID(env.Seq(issuer), issuer.ID)
			idHex := fmt.Sprintf("%X", id)
			amount := func(n int64) tx.Amount { return state.NewMPTAmountWithIssuanceID(n, issuer.Address, idHex) }
			issue := mpt.NewMPTokenIssuanceCreate(issuer.Address)
			issue.SetFlags(mpt.MPTokenIssuanceCreateFlagCanTrade | mpt.MPTokenIssuanceCreateFlagCanTransfer)
			issue.MaximumAmount = &tc.max
			if tc.fee > 0 {
				issue.TransferFee = &tc.fee
			}
			submit(issue, "tesSUCCESS")
			submit(mpt.NewMPTokenAuthorize(holder.Address, idHex), "tesSUCCESS")
			submit(payment.PayIssued(issuer, holder, amount(100)).Build(), "tesSUCCESS")
			if tc.existing {
				submit(mpt.NewMPTokenAuthorize(buyer.Address, idHex), "tesSUCCESS")
			}
			askSeq := env.Seq(issuer)
			ask := offertx.NewOfferCreate(issuer.Address, amount(100), tx.NewXRPAmount(100_000_000))
			if v2 {
				submit(ask, "tesSUCCESS")
			} else {
				submit(ask, "temDISABLED")
			}

			issuerBefore, buyerBefore := env.Balance(issuer), env.Balance(buyer)
			bidSeq := env.Seq(buyer)
			bid := offertx.NewOfferCreate(buyer.Address, tx.NewXRPAmount(1_100_000*tc.buy), amount(tc.buy))
			if tc.flags != 0 {
				bid.SetFlags(tc.flags)
			}
			res := submit(bid, tc.result)
			if v2 {
				require.Equal(t, env.BaseFee(), res.Fee)
			} else {
				require.Zero(t, res.Fee)
			}
			drops := uint64(tc.fill) * 1_000_000
			jtx.RequireBalance(t, env, issuer, issuerBefore+drops)
			jtx.RequireBalance(t, env, buyer, buyerBefore-drops-res.Fee)
			data, err := env.LedgerEntry(keylet.MPTIssuance(id))
			require.NoError(t, err)
			issuance, err := state.ParseMPTokenIssuance(data)
			require.NoError(t, err)
			require.Equal(t, uint64(100+tc.fill), issuance.OutstandingAmount)
			var buyerOwners uint32
			holding := keylet.MPTokenByID(id, buyer.ID)
			if tc.fill > 0 {
				raw, err := env.LedgerEntry(holding)
				require.NoError(t, err)
				token, err := state.ParseMPToken(raw)
				require.NoError(t, err)
				require.Equal(t, uint64(tc.fill), token.MPTAmount)
				buyerOwners++
			} else {
				require.False(t, env.LedgerEntryExists(holding))
			}
			if tc.askLeft > 0 {
				jtx.RequireOwnerCount(t, env, issuer, 2)
				offers := OffersOnAccount(env, issuer)
				require.Len(t, offers, 1)
				require.Equal(t, tc.askLeft*1_000_000, offers[0].TakerPays.Drops())
				qty, ok := offers[0].TakerGets.MPTRaw()
				require.True(t, ok)
				require.Equal(t, tc.askLeft, qty)
			} else {
				jtx.RequireOwnerCount(t, env, issuer, 1)
				RequireNoOfferInLedger(t, env, issuer, askSeq)
				RequireOfferCount(t, env, issuer, 0)
			}
			if tc.bidLeft > 0 {
				buyerOwners++
				offers := OffersOnAccount(env, buyer)
				require.Len(t, offers, 1)
				require.Equal(t, tc.bidLeft*1_100_000, offers[0].TakerGets.Drops())
				qty, ok := offers[0].TakerPays.MPTRaw()
				require.True(t, ok)
				require.Equal(t, tc.bidLeft, qty)
			} else {
				RequireNoOfferInLedger(t, env, buyer, bidSeq)
				RequireOfferCount(t, env, buyer, 0)
			}
			jtx.RequireOwnerCount(t, env, buyer, buyerOwners)
			if tc.fill > 0 {
				require.NotNil(t, res.Metadata)
				askIndex := fmt.Sprintf("%X", keylet.Offer(issuer.ID, askSeq).Key)
				wantNode := "DeletedNode"
				if tc.askLeft > 0 {
					wantNode = "ModifiedNode"
				}
				var askNode string
				for _, node := range res.Metadata.AffectedNodes {
					if node.LedgerIndex == askIndex {
						askNode = node.NodeType
					}
				}
				require.Equal(t, wantNode, askNode)
			}
			require.Equal(t, tc.hash, fmt.Sprintf("%X", env.LastClosedLedger().Hash()))
		})
	}
}
