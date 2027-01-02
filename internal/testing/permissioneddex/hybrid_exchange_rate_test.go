package permissioneddex

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/credential"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/permissioneddomain"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ledgerstatefix"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func setupHybridRateLedger(t *testing.T, cleanup bool) (*jtx.TestEnv, *PermissionedDEXEnv) {
	t.Helper()
	cfg := genesis.DefaultConfig()
	cfg.Fees.ReserveBase = 200_000_000
	cfg.Fees.ReserveIncrement = 50_000_000
	rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
	if !cleanup {
		rules.Disable(amendment.FeatureFixCleanup3_2_0)
	}
	cfg.Amendments = rules.Build().EnabledIDs()
	slices.SortFunc(cfg.Amendments, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	env := jtx.NewTestEnvWithConfig(t, cfg)
	if !cleanup {
		env.DisableFeature("fixCleanup3_2_0")
	}
	env.SetVerifySignatures(true)
	dex := &PermissionedDEXEnv{
		Alice:       jtx.NewAccount("permdex-alice"),
		Bob:         jtx.NewAccount("permdex-bob"),
		Carol:       jtx.NewAccount("permdex-carol"),
		GW:          jtx.NewAccount("permdex-gateway"),
		DomainOwner: jtx.NewAccount("permdex-domainOwner"),
	}
	owner := dex.DomainOwner
	for _, acc := range []*jtx.Account{dex.Alice, dex.Bob, dex.Carol, dex.GW, owner} {
		env.FundAmount(acc, uint64(jtx.XRP(100_000)))
	}
	env.CloseToParentCloseTime(835360800)
	env.EnableOpenLedgerReplay()
	submit := func(tr tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
		env.Close()
	}
	dex.DomainID = keylet.PermissionedDomain(owner.ID, env.Seq(owner)).Key
	credType := fmt.Sprintf("%x", "permdex-abcde")
	submit(permissioneddomain.DomainSet(owner).Credential(owner, credType).Build())
	for _, acc := range []*jtx.Account{dex.Alice, dex.Bob, dex.Carol, dex.GW} {
		submit(credential.CredentialCreateHex(owner, acc, credType).Build())
		submit(credential.CredentialAcceptHex(acc, owner, credType).Build())
	}
	for _, acc := range []*jtx.Account{dex.Alice, dex.Bob, dex.Carol, owner} {
		submit(trustset.TrustLine(acc, "USD", dex.GW, "1000").Build())
		submit(payment.PayIssued(dex.GW, acc, dex.USD(100)).Build())
	}
	return env, dex
}

func hybridRateDirectory(t *testing.T, env *jtx.TestEnv, key keylet.Keylet) *state.DirectoryNode {
	t.Helper()
	raw, err := env.LedgerEntry(key)
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	dir, err := state.ParseDirectoryNode(raw)
	require.NoError(t, err)
	return dir
}

func TestPermissionedDEX_HybridOfferCrossingQuality(t *testing.T) {
	const placement = uint64(5623825668291712342)
	const remainder = uint64(5623825668291712341)
	// The signed partial fills pin all affected nodes and both roots from rippled 3.5.0.
	for _, tc := range []struct {
		name        string
		makerUSD    float64
		cleanup     bool
		domainOnly  bool
		openQuality uint64
		metaHash    string
		txRoot      string
		stateRoot   string
	}{
		{
			name: "Legacy40", makerUSD: 40, openQuality: remainder,
			metaHash:  "1C7C9E67D722C3F13B3893D22023A508B63FF064B4DA39666C9839C3FEA2EC91",
			txRoot:    "D4ADE4CB82EC3CDABC90BC6BC56DC7D42BF1AC9091A6CDF52A7411BC42E5F395",
			stateRoot: "075ABD25DBF689C37CFD0308C8E3D8E9F5AD50676CC3AED8E03AB60807FEA62D",
		},
		{
			name: "Legacy50", makerUSD: 50, openQuality: remainder,
			metaHash:  "432D6988CAFC09A6D1CE4E70756E2344CEAE127F4BC9610C25583D4F516DEEAC",
			txRoot:    "6D35793B04572109ABB818B34B3CB79E3B107385E98149FCF65D4AF3CDDF5ED9",
			stateRoot: "8CF4D93AC2C5F81F594D019FDED359ACF1BCBEAA50161C75D01B77DD6BA3B825",
		},
		{
			name: "Cleanup40", makerUSD: 40, cleanup: true, openQuality: placement,
			metaHash:  "B1248760376E388CF076856E40CD0B8D9294116A3A66A8E4872F809A51FCB877",
			txRoot:    "16F2A38758077B0263AAE091C6C395E350D37CED9AF79D8F632436141DC63222",
			stateRoot: "929322937828A515BBB1B013D219A48771E20ECB271796505C34C39C74418F79",
		},
		{
			name: "Cleanup50", makerUSD: 50, cleanup: true, openQuality: placement,
			metaHash:  "4557EC66D5722381447E630351BEA34C4BF29AD09A8B549EDF00C3346EB7CEEF",
			txRoot:    "A5583F3BFA57BF05A6BA5B1EE0E6DF85C6AA314BEF3EE3ED9C43862AB7B63732",
			stateRoot: "5F3F5EA6A8D5F4C68F53F5CEAF6C59D3E69C957F635533BDD2596A9DB00B2A57",
		},
		{name: "NoCross", openQuality: placement},
		{name: "FullFill", makerUSD: 100},
		{name: "DomainOnly", makerUSD: 40, domainOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dex := setupHybridRateLedger(t, tc.cleanup)
			if tc.makerUSD > 0 {
				maker := offer.OfferCreate(dex.Bob, jtx.XRPTxAmountFromXRP(100), dex.USD(tc.makerUSD)).
					DomainID(dex.DomainID).Hybrid().Build()
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(maker))
				env.Close()
			}
			seq := env.Seq(dex.Alice)
			builder := offer.OfferCreate(dex.Alice, dex.USD(100), jtx.XRPTxAmountFromXRP(300)).DomainID(dex.DomainID)
			if !tc.domainOnly {
				builder.Hybrid()
			}
			taker := builder.Build()
			result := env.SubmitSignedBinary(taker)
			jtx.RequireTxSuccess(t, result)
			require.Equal(t, uint64(10), result.Fee)
			env.Close()

			usd := keylet.IssueSide(keylet.CurrencyBytes("USD"), dex.GW.ID)
			xrp := keylet.IssueSide([20]byte{}, [20]byte{})
			domain := keylet.Quality(keylet.BookBase(usd, xrp, &dex.DomainID), placement)
			openBase := keylet.BookBase(usd, xrp, nil)
			if tc.makerUSD == 100 {
				offer.RequireNoOfferInLedger(t, env, dex.Alice, seq)
				require.False(t, env.LedgerEntryExists(domain))
				require.False(t, env.LedgerEntryExists(keylet.Quality(openBase, placement)))
				return
			}
			stored := offer.GetOffer(env, dex.Alice, seq)
			require.NotNil(t, stored)
			require.Equal(t, domain.Key, stored.BookDirectory)
			domainDir := hybridRateDirectory(t, env, domain)
			require.Equal(t, dex.DomainID, domainDir.DomainID)
			require.Equal(t, placement, domainDir.ExchangeRate)
			if tc.domainOnly {
				require.Zero(t, stored.AdditionalBookDirectory)
				require.False(t, env.LedgerEntryExists(keylet.Quality(openBase, remainder)))
				require.False(t, env.LedgerEntryExists(keylet.Quality(openBase, placement)))
				return
			}
			open := keylet.Quality(openBase, tc.openQuality)
			require.Equal(t, open.Key, stored.AdditionalBookDirectory)
			openDir := hybridRateDirectory(t, env, open)
			require.Zero(t, openDir.DomainID)
			require.Equal(t, placement, openDir.ExchangeRate)
			offerKey := keylet.Offer(dex.Alice.ID, seq).Key
			require.Equal(t, [][32]byte{offerKey}, domainDir.Indexes)
			require.Equal(t, domainDir.Indexes, openDir.Indexes)
			if tc.metaHash == "" {
				return
			}
			closed := env.LastClosedLedger()
			id, err := tx.ComputeTransactionHash(taker)
			require.NoError(t, err)
			raw, found, err := closed.GetTransaction(id)
			require.NoError(t, err)
			require.True(t, found)
			_, meta, err := tx.SplitTxWithMetaBlobStrict(raw)
			require.NoError(t, err)
			require.Equal(t, tc.metaHash, protocol.Hash256Hex(sha512half.Sum(meta)))
			require.Equal(t, tc.txRoot, protocol.Hash256Hex(closed.Header().TxHash))
			require.Equal(t, tc.stateRoot, protocol.Hash256Hex(closed.Header().AccountHash))
			if tc.cleanup {
				return
			}

			// A later offer at the remainder rate must leave the existing directory's rate intact.
			seq = env.Seq(dex.Carol)
			appendOffer := offer.OfferCreate(dex.Carol, stored.TakerPays, stored.TakerGets).
				DomainID(dex.DomainID).Hybrid().Build()
			jtx.RequireTxSuccess(t, env.SubmitSignedBinary(appendOffer))
			env.Close()
			appended := hybridRateDirectory(t, env, open)
			require.Equal(t, [][32]byte{offerKey, keylet.Offer(dex.Carol.ID, seq).Key}, appended.Indexes)
			require.Equal(t, placement, appended.ExchangeRate)

			env.EnableFeature("fixCleanup3_2_0")
			env.Close()
			repair := func() jtx.TxResult {
				fix := ledgerstatefix.NewBookExchangeRateFix(dex.Carol.Address, protocol.Hash256Hex(open.Key))
				fix.Fee = fmt.Sprint(env.ReserveIncrement())
				return env.SubmitSignedBinary(fix)
			}
			jtx.RequireTxSuccess(t, repair())
			env.Close()
			require.Equal(t, remainder, hybridRateDirectory(t, env, open).ExchangeRate)
			require.Equal(t, placement, hybridRateDirectory(t, env, domain).ExchangeRate)
			require.Equal(t, "tecNO_PERMISSION", repair().Code)
		})
	}
}
