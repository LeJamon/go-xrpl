package payment

import (
	"encoding/binary"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

// insertBookOffer writes a single offer SLE into the mock view and returns its key.
// The offer sells XRP (TakerGets) for USD (TakerPays); the Out side is XRP so the
// funding check reads the owner's XRP balance/reserve.
func insertBookOffer(t *testing.T, view *paymentMockLedgerView, owner [20]byte, gwStr string, seq, expiration uint32, bookDir [32]byte) [32]byte {
	t.Helper()
	key := keylet.Offer(owner, seq).Key
	ownerDirKey := keylet.OwnerDir(owner).Key
	ownerDir := &state.DirectoryNode{RootIndex: ownerDirKey, Owner: owner}
	if existing := view.data[ownerDirKey]; existing != nil {
		var err error
		ownerDir, err = state.ParseDirectoryNode(existing)
		require.NoError(t, err)
	}
	ownerDir.Indexes = append(ownerDir.Indexes, key)
	ownerDirData, err := state.SerializeDirectoryNode(ownerDir, false)
	require.NoError(t, err)
	view.data[ownerDirKey] = ownerDirData

	offer := &state.LedgerOffer{
		Account:       state.EncodeAccountIDSafe(owner),
		Sequence:      seq,
		TakerPays:     tx.NewIssuedAmountFromFloat64(100, "USD", gwStr),
		TakerGets:     tx.NewXRPAmount(100_000_000),
		BookDirectory: bookDir,
		Expiration:    expiration,
	}
	data, err := state.SerializeLedgerOffer(offer)
	require.NoError(t, err)
	view.data[key] = data
	return key
}

// TestBookStep_OffersUsed_CountsEveryWalkedOffer proves the unified step counter
// counts every CLOB offer the book walk advances past — expired offers removed
// inside getNextOfferSkipVisited and unfunded offers removed in the consumption
// loop — exactly once, mirroring rippled's OfferStream::step where counter_.step()
// runs before the expiry/funding/removal checks.
//
// Before the fix, expired/missing/domain-removed offers were skipped without
// being counted (under-count), so offersUsed reported only the unfunded offers.
//
// Reference: rippled OfferStream.cpp step() counter_.step() placement (line 245),
// before the expiry (256), unfunded (315) and removal checks.
func TestBookStep_OffersUsed_CountsEveryWalkedOffer(t *testing.T) {
	var gw, owner [20]byte
	copy(gw[:], []byte("gateway123456789012"))
	copy(owner[:], []byte("owner1234567890123456")[:20])
	gwStr := state.EncodeAccountIDSafe(gw)

	view := newPaymentMockLedgerView()
	// Owner holds less XRP than the base reserve, so every offer that reaches the
	// funding check is unfunded on the XRP (TakerGets) side.
	view.createAccount(owner, 5_000_000, 0)

	inIssue := Issue{Currency: "USD", Issuer: gw}
	outIssue := Issue{Currency: "XRP"}
	var strandSrc, strandDst [20]byte
	copy(strandSrc[:], []byte("src12345678901234567"))
	copy(strandDst[:], []byte("dst12345678901234567"))

	step := NewBookStep(inIssue, outIssue, strandSrc, strandDst, nil, false)
	step.parentCloseTime = 1000

	// Single book directory at one quality level holding all offers.
	dirKey := step.bookBaseKey()
	binary.BigEndian.PutUint64(dirKey[24:], 0x5500000000000000)

	const expiredCount = 3
	const unfundedCount = 3
	indexes := make([][32]byte, 0, expiredCount+unfundedCount)
	seq := uint32(1)
	// Expired offers: Expiration <= parentCloseTime, removed during the walk.
	for range expiredCount {
		indexes = append(indexes, insertBookOffer(t, view, owner, gwStr, seq, step.parentCloseTime-1, dirKey))
		seq++
	}
	// Unfunded offers: no expiration, removed by the funding check in the loop.
	for range unfundedCount {
		indexes = append(indexes, insertBookOffer(t, view, owner, gwStr, seq, 0, dirKey))
		seq++
	}

	dirNode := &state.DirectoryNode{
		RootIndex:         dirKey,
		Indexes:           indexes,
		TakerPaysCurrency: keylet.CurrencyBytes("USD"),
		TakerPaysIssuer:   gw,
	}
	dirData, err := state.SerializeDirectoryNode(dirNode, true)
	require.NoError(t, err)
	view.data[dirKey] = dirData

	sandbox := NewPaymentSandbox(view)
	sandbox.SetTransactionContext([32]byte{}, 1)

	// Request a large output. No offer is funded, so nothing is consumed; the walk
	// removes every offer and exhausts the book.
	out := NewXRPEitherAmount(1_000_000_000)
	ofrsToRm := make(map[[32]byte]bool)
	gotIn, gotOut := step.Rev(sandbox, sandbox, ofrsToRm, out)

	require.True(t, gotOut.IsZero(), "no funded liquidity, so output must be zero")
	require.True(t, gotIn.IsZero(), "no funded liquidity, so input must be zero")
	require.Equal(t, uint32(expiredCount+unfundedCount), step.OffersUsed(),
		"every offer the book walk advances past (expired + unfunded) must be counted exactly once")
}

// TestBookStep_ErasesDanglingDirectoryEntry proves the book walk removes a
// dangling sfIndexes entry — a directory index whose offer SLE no longer exists
// — from the book directory page in both the execution sandbox and the cancel
// view, mirroring rippled's OfferStream::step. Before the fix the stale index
// was skipped but left in place, diverging from rippled's defensive cleanup.
func TestBookStep_ErasesDanglingDirectoryEntry(t *testing.T) {
	var gw, owner [20]byte
	copy(gw[:], []byte("gateway123456789012"))
	copy(owner[:], []byte("owner1234567890123456")[:20])
	gwStr := state.EncodeAccountIDSafe(gw)

	view := newPaymentMockLedgerView()
	// Fund the owner above the reserve so the real offer is a funded survivor the
	// walk yields — getNextOfferSkipVisited now applies the funded/groom rule and
	// would otherwise groom an unfunded owner's offer, leaving nothing to return.
	view.createAccount(owner, 1_000_000_000, 1)

	inIssue := Issue{Currency: "USD", Issuer: gw}
	outIssue := Issue{Currency: "XRP"}
	var strandSrc, strandDst [20]byte
	copy(strandSrc[:], []byte("src12345678901234567"))
	copy(strandDst[:], []byte("dst12345678901234567"))

	step := NewBookStep(inIssue, outIssue, strandSrc, strandDst, nil, false)
	step.parentCloseTime = 1000

	dirKey := step.bookBaseKey()
	binary.BigEndian.PutUint64(dirKey[24:], 0x5500000000000000)

	// A dangling index (no corresponding offer SLE) listed ahead of a real,
	// existing offer so the walk encounters the stale entry first.
	var dangling [32]byte
	copy(dangling[:], []byte("dangling-offer-key-32-bytes-xxxx")[:32])
	realKey := insertBookOffer(t, view, owner, gwStr, 1, 0, dirKey)

	dirNode := &state.DirectoryNode{
		RootIndex:         dirKey,
		Indexes:           [][32]byte{dangling, realKey},
		TakerPaysCurrency: keylet.CurrencyBytes("USD"),
		TakerPaysIssuer:   gw,
	}
	dirData, err := state.SerializeDirectoryNode(dirNode, true)
	require.NoError(t, err)
	view.data[dirKey] = dirData

	// Distinct cancel view (parent) and execution sandbox (child) so both erase
	// paths are exercised, mirroring rippled's view_/cancelView_ split.
	afView := NewPaymentSandbox(view)
	sb := NewChildSandbox(afView)
	sb.SetTransactionContext([32]byte{}, 1)

	offer, offerKey, err := step.getNextOfferSkipVisited(sb, afView, make(map[[32]byte]bool), make(map[[32]byte]bool), true, &bookOfferCursor{root: step.bookBaseKey()})
	require.NoError(t, err)
	require.NotNil(t, offer, "walk must skip the dangling entry and return the real offer")
	require.Equal(t, realKey, offerKey)

	// The dangling index must be erased from the directory page in both views,
	// with the real offer's index retained.
	for name, v := range map[string]*PaymentSandbox{"sb": sb, "afView": afView} {
		pageData, err := v.Read(keylet.DirPage(dirKey, 0))
		require.NoError(t, err)
		require.NotNil(t, pageData, "%s: directory page must still exist", name)
		page, err := state.ParseDirectoryNode(pageData)
		require.NoError(t, err)
		require.Equal(t, [][32]byte{realKey}, page.Indexes,
			"%s: dangling index must be erased, real offer index retained", name)
	}
}

func newBeyondQualityCounterFixture(t testing.TB, offerCount int) (*BookStep, *bookCursorView, [][32]byte) {
	t.Helper()

	step, view, keys := newBookCursorFixture(t, offerCount, offerCount-1)
	step.strandSrc = [20]byte{3}
	step.strandDst = [20]byte{4}
	step.parentCloseTime = 100

	first, err := state.ParseLedgerOffer(view.data[keys[0]])
	require.NoError(t, err)
	qualityLimit := step.offerQuality(first)
	step.qualityLimit = &qualityLimit

	for _, key := range keys[:offerCount-1] {
		offer, err := state.ParseLedgerOffer(view.data[key])
		require.NoError(t, err)
		offer.Expiration = step.parentCloseTime
		view.data[key], err = state.SerializeLedgerOffer(offer)
		require.NoError(t, err)
	}

	tip, err := state.ParseLedgerOffer(view.data[keys[offerCount-1]])
	require.NoError(t, err)
	tipQuality := step.offerQuality(tip)
	require.True(t, qualityLimit.BetterThan(tipQuality))
	owner, err := state.DecodeAccountID(tip.Account)
	require.NoError(t, err)
	require.NotEqual(t, step.strandSrc, owner)

	return step, view, keys
}

func TestBookStep_OfferCounterCountsBeyondQualityTip(t *testing.T) {
	step, view, keys := newBeyondQualityCounterFixture(t, 1000)
	tipKey := keys[len(keys)-1]
	tipBefore := append([]byte(nil), view.data[tipKey]...)
	tipOffer, err := state.ParseLedgerOffer(tipBefore)
	require.NoError(t, err)
	tipPageKey := keylet.DirPage(tipOffer.BookDirectory, tipOffer.BookNode)
	tipPageBefore := append([]byte(nil), view.data[tipPageKey.Key]...)

	sb := NewPaymentSandbox(view)
	sb.SetTransactionContext([32]byte{}, 1)
	ofrsToRm := make(map[[32]byte]bool)
	gotIn, gotOut := step.Rev(sb, sb, ofrsToRm, NewXRPEitherAmount(1))

	require.True(t, gotIn.IsZero())
	require.True(t, gotOut.IsZero())
	require.Equal(t, uint32(1000), step.OffersUsed())
	require.True(t, step.Inactive())
	require.False(t, ofrsToRm[tipKey])

	tipAfter, err := sb.Read(keylet.Keylet{Key: tipKey})
	require.NoError(t, err)
	require.Equal(t, tipBefore, tipAfter, "a counted quality-rejected tip must remain unchanged")
	tipPageAfter, err := sb.Read(tipPageKey)
	require.NoError(t, err)
	require.Equal(t, tipPageBefore, tipPageAfter, "a counted quality-rejected tip must remain in its directory")
}

func TestBookStep_OfferCounterKeepsQualityRejectedTipForAMMProbe(t *testing.T) {
	step, view, keys := newBeyondQualityCounterFixture(t, 1000)
	tipKey := keys[len(keys)-1]
	tip, err := state.ParseLedgerOffer(view.data[tipKey])
	require.NoError(t, err)
	wantQuality := step.offerQuality(tip)

	sb := NewPaymentSandbox(view)
	visited := make(map[[32]byte]bool)
	ofrsToRm := make(map[[32]byte]bool)
	for _, key := range keys[:len(keys)-1] {
		visited[key] = true
		ofrsToRm[key] = true
	}

	step.maxOffersToConsume = maxOffersToConsume()
	step.offersUsed = maxOffersToConsume() - 1
	cursor := &bookOfferCursor{root: step.bookBaseKey()}
	offer, offerKey, err := step.getNextOfferSkipVisited(
		sb, sb, ofrsToRm, visited, true, cursor,
	)
	require.NoError(t, err)
	require.Nil(t, offer)
	require.Zero(t, offerKey)
	require.Equal(t, maxOffersToConsume(), step.OffersUsed())
	require.False(t, visited[tipKey], "quality rejection must leave the tip visible to the AMM probe")

	gotQuality, err := step.firstCrossableTipQuality(sb, ofrsToRm, visited)
	require.NoError(t, err)
	require.NotNil(t, gotQuality)
	require.Equal(t, wantQuality, *gotQuality)

	tipBefore := append([]byte(nil), view.data[tipKey]...)
	step.offersUsed = maxOffersToConsume()
	cursor = &bookOfferCursor{root: step.bookBaseKey()}
	offer, offerKey, err = step.getNextOfferSkipVisited(
		sb, sb, ofrsToRm, visited, true, cursor,
	)
	require.NoError(t, err)
	require.Nil(t, offer)
	require.Zero(t, offerKey)
	require.Equal(t, maxOffersToConsume(), step.OffersUsed())
	require.False(t, visited[tipKey])
	tipAfter, err := sb.Read(keylet.Keylet{Key: tipKey})
	require.NoError(t, err)
	require.Equal(t, tipBefore, tipAfter)
}

func TestBookStepAMMIgnoresOffersBeyondStepLimit(t *testing.T) {
	step, view, keys := newBeyondQualityCounterFixture(t, 1001)
	step.defaultPath = false
	step.qualityLimit = nil
	step.maxOffersToConsume = maxOffersToConsume()

	// The pool sells XRP for 3 USD. The first funded offer sells it for
	// 2 USD, but the 1,000 expired offers ahead of it exhaust the walk.
	pool := [20]byte{5}
	view.createAccount(step.book.In.Issuer, 100_000_000, 0)
	view.createAccount(pool, 100_000_000, 1)
	view.createTrustLine(step.book.In.Issuer, pool, "USD", -300, 0, 1000)
	base := NewPaymentSandbox(view)
	ctx := NewAMMContext(step.strandSrc, false, base.NumberContext())
	step.ammLiquidity = NewAMMLiquidity(base, pool, 0, step.book.In, step.book.Out, ctx, true)

	removals := make(map[[32]byte]bool)
	var offered bool
	step.forEachOffer(NewChildSandbox(base), NewChildSandbox(base), removals, QualityOne, QualityOne,
		func() bool { return false }, func(e offerExec) bool {
			require.True(t, e.isAMM)
			offered = true
			return false
		})
	require.True(t, offered)
	require.Equal(t, uint32(1000), step.OffersUsed())
	require.Len(t, removals, 1000)
	require.NotContains(t, removals, keys[1000])
}
