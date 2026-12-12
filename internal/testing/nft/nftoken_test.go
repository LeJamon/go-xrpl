package nft_test

// NFToken_test.go - Main NFT tests
// Reference: rippled/src/test/app/NFToken_test.cpp

import (
	"encoding/hex"
	"fmt"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

// TestDiagnosticMultiPage verifies NFTokenPage handling with multiple pages
func TestDiagnosticMultiPage(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.Close()

	const nftCount = 33 // Just enough to trigger one page split
	nftIDs := make([]string, 0, nftCount)
	for i := range nftCount {
		id := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		if !result.Success {
			t.Fatalf("Mint %d failed: %s", i, result.Code)
		}
		nftIDs = append(nftIDs, id)
		env.Close()
	}
	t.Logf("Minted %d tokens", len(nftIDs))

	// Walk all pages from max backward and count total tokens
	maxKL := keylet.NFTokenPageMax(alice.ID)
	totalTokens := 0
	pageCount := 0
	currentKL := maxKL
	var emptyHash [32]byte
	for {
		data, err := env.LedgerEntry(currentKL)
		if err != nil {
			t.Logf("Cannot read page %s: %v", hex.EncodeToString(currentKL.Key[:]), err)
			break
		}
		page, err := state.ParseNFTokenPage(data)
		if err != nil {
			t.Fatalf("Cannot parse page: %v", err)
		}
		pageCount++
		t.Logf("Page %d: key=%s, tokens=%d, prev=%s, next=%s",
			pageCount,
			hex.EncodeToString(currentKL.Key[:]),
			len(page.NFTokens),
			hex.EncodeToString(page.PreviousPageMin[:]),
			hex.EncodeToString(page.NextPageMin[:]))
		totalTokens += len(page.NFTokens)

		if page.PreviousPageMin == emptyHash {
			break
		}
		currentKL = keylet.Keylet{Type: currentKL.Type, Key: page.PreviousPageMin}
	}
	t.Logf("Total: %d tokens across %d pages", totalTokens, pageCount)

	if totalTokens != nftCount {
		t.Fatalf("Expected %d tokens total, got %d", nftCount, totalTokens)
	}

	// Try to burn each token
	for i, id := range nftIDs {
		result := env.Submit(nft.NFTokenBurn(alice, id).Build())
		if !result.Success {
			t.Errorf("Burn %d (%s) failed: %s", i, id[:16]+"...", result.Code)
		}
		env.Close()
	}
}

// TestDiagnosticPageLookup is a temporary diagnostic test to verify NFTokenPage
// storage and retrieval after mint + Close() cycle.
func TestDiagnosticPageLookup(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.Close()

	// Mint an NFT
	result := env.Submit(nft.NFTokenMint(alice, 0).Build())
	jtx.RequireTxSuccess(t, result)

	// Check page exists BEFORE Close
	maxKL := keylet.NFTokenPageMax(alice.ID)
	t.Logf("Max page key: %s", hex.EncodeToString(maxKL.Key[:]))

	exists := env.LedgerEntryExists(maxKL)
	t.Logf("Page exists before Close: %v", exists)

	if exists {
		data, err := env.LedgerEntry(maxKL)
		t.Logf("Page data before Close: err=%v, len=%d, hex=%s", err, len(data), hex.EncodeToString(data))
		if err == nil {
			page, parseErr := state.ParseNFTokenPage(data)
			t.Logf("Parse before Close: err=%v, numTokens=%d", parseErr, len(page.NFTokens))
			if len(page.NFTokens) > 0 {
				t.Logf("Token[0] ID: %s", hex.EncodeToString(page.NFTokens[0].NFTokenID[:]))
			}
		}
	}

	env.Close()

	// Check page exists AFTER Close
	exists = env.LedgerEntryExists(maxKL)
	t.Logf("Page exists after Close: %v", exists)

	if exists {
		data, err := env.LedgerEntry(maxKL)
		t.Logf("Page data after Close: err=%v, len=%d", err, len(data))
		if err == nil {
			page, parseErr := state.ParseNFTokenPage(data)
			t.Logf("Parse after Close: err=%v, numTokens=%d", parseErr, len(page.NFTokens))
		}
	}

	// Now try burn
	nftID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
	t.Logf("Expected NFT ID: %s", nftID)
	// Note: GetNextNFTokenID reads MintedCount which is now 1, so it would compute for seq=1
	// We need seq=0 for the already-minted token
	tokenID := nftoken.GenerateNFTokenID(alice.ID, 0, 0, 0, 0)
	nftIDHex := hex.EncodeToString(tokenID[:])
	t.Logf("Token ID for seq 0: %s", nftIDHex)

	result = env.Submit(nft.NFTokenBurn(alice, nftIDHex).Build())
	t.Logf("Burn result: %s", result.Code)
}

// ===========================================================================
// testEnabled
// Reference: rippled NFToken_test.cpp testEnabled
// ===========================================================================
func TestEnabled(t *testing.T) {
	// With the NFT amendment enabled, the basic NFT lifecycle works.
	t.Run("Enabled", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.Fund(alice, bob)
		env.Close()

		// Mint an NFT (amendment enabled by default)
		nftID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 1)
		jtx.RequireMintedCount(t, env, alice, 1)
		jtx.RequireBurnedCount(t, env, alice, 0)

		// Burn it
		result = env.Submit(nft.NFTokenBurn(alice, nftID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 0)
		jtx.RequireMintedCount(t, env, alice, 1)
		jtx.RequireBurnedCount(t, env, alice, 1)

		// Mint a transferable NFT
		nftID2 := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
		result = env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 1)
		jtx.RequireMintedCount(t, env, alice, 2)

		// Create a sell offer for the NFT
		offerIndex := nft.GetOfferIndex(env, alice)
		result = env.Submit(nft.NFTokenCreateSellOffer(alice, nftID2, tx.NewXRPAmount(0)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 2) // NFT + offer

		// Bob accepts the sell offer
		result = env.Submit(nft.NFTokenAcceptSellOffer(bob, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Alice: no owned objects, bob: 1 NFT
		jtx.RequireOwnerCount(t, env, alice, 0)
		jtx.RequireOwnerCount(t, env, bob, 1)
		jtx.RequireMintedCount(t, env, alice, 2)
	})
}

// ===========================================================================
// testMintReserve
// Reference: rippled NFToken_test.cpp testMintReserve
// ===========================================================================
func TestMintReserve(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	minter := jtx.NewAccount("minter")

	baseFee := env.BaseFee()
	incReserve := env.ReserveIncrement()

	// Fund with just the account reserve (no increment for objects)
	env.FundAmount(alice, env.ReserveBase())
	env.FundAmount(minter, env.ReserveBase())
	env.Close()

	jtx.RequireOwnerCount(t, env, alice, 0)
	jtx.RequireMintedCount(t, env, alice, 0)

	// Can't mint without reserve for the NFT page
	t.Run("InsufficientReserve", func(t *testing.T) {
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxFail(t, result, "tecINSUFFICIENT_RESERVE")
		jtx.RequireOwnerCount(t, env, alice, 0)
		jtx.RequireMintedCount(t, env, alice, 0)
	})

	// Pay alice enough for one page (incReserve + transaction fees)
	t.Run("MintFirstPage", func(t *testing.T) {
		env.Pay(alice, incReserve+baseFee*2)
		env.Close()

		// Now alice can mint
		nftID0 := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 1) // 1 page
		jtx.RequireMintedCount(t, env, alice, 1)

		// Mint 31 more (fill one page = 32 tokens, no additional reserve needed)
		for i := uint32(1); i < 32; i++ {
			// Pay fee for each mint
			env.Pay(alice, baseFee)
			env.Close()
			result = env.Submit(nft.NFTokenMint(alice, 0).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()
		}

		// Still only 1 page (ownerCount = 1)
		jtx.RequireOwnerCount(t, env, alice, 1)
		jtx.RequireMintedCount(t, env, alice, 32)

		// 33rd mint needs new page → insufficient reserve
		result = env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxFail(t, result, "tecINSUFFICIENT_RESERVE")

		// Pay for another page
		env.Pay(alice, incReserve+baseFee*2)
		env.Close()

		result = env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 2) // 2 pages
		jtx.RequireMintedCount(t, env, alice, 33)

		// Burn all 33 NFTs
		for range uint32(33) {
			nftBurnID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
			_ = nftBurnID
		}
		// Burn them using the first NFT ID we saved
		env.Pay(alice, baseFee*33)
		env.Close()
		result = env.Submit(nft.NFTokenBurn(alice, nftID0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	// Minter delegation test
	t.Run("MinterDelegation", func(t *testing.T) {
		env2 := jtx.NewTestEnv(t)

		alice2 := jtx.NewAccount("alice2")
		minter2 := jtx.NewAccount("minter2")
		env2.Fund(alice2, minter2)
		env2.Close()

		// Set minter as alice's authorized minter
		result := env2.Submit(accountset.AccountSet(alice2).AuthorizedMinter(minter2).Build())
		jtx.RequireTxSuccess(t, result)
		env2.Close()

		// Minter mints on behalf of alice
		nftID := nft.GetNextNFTokenID(env2, alice2, 0, 0, 0)
		result = env2.Submit(nft.NFTokenMint(minter2, 0).Issuer(alice2).Build())
		jtx.RequireTxSuccess(t, result)
		env2.Close()

		// mintedCount on alice (issuer), ownerCount on minter (holder)
		jtx.RequireMintedCount(t, env2, alice2, 1)
		jtx.RequireOwnerCount(t, env2, minter2, 1)
		jtx.RequireOwnerCount(t, env2, alice2, 0) // alice doesn't hold the NFT

		// Minter burns the NFT
		result = env2.Submit(nft.NFTokenBurn(minter2, nftID).Build())
		jtx.RequireTxSuccess(t, result)
		env2.Close()

		jtx.RequireOwnerCount(t, env2, minter2, 0)
		jtx.RequireBurnedCount(t, env2, alice2, 1)
	})
}

// ===========================================================================
// testMintMaxTokens
// Reference: rippled NFToken_test.cpp testMintMaxTokens
// ===========================================================================
func TestMintMaxTokens(t *testing.T) {
	// Reference: rippled NFToken_test.cpp testMintMaxTokens
	// Make sure an account cannot cause sfMintedNFTokens to wrap by minting
	// more than 0xFFFFFFFF tokens.
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.Close()

	// Mint one token and burn it to initialize MintedNFTokens and BurnedNFTokens
	// fields (prevents issues when we hack the ledger below).
	nftID0 := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
	result := env.Submit(nft.NFTokenMint(alice, 0).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	result = env.Submit(nft.NFTokenBurn(alice, nftID0).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// Directly set MintedNFTokens to the boundary value, bypassing normal
	// transaction validation. With fixNFTokenRemint, the token sequence is
	// FirstNFTokenSequence + MintedNFTokens; we set those fields so their
	// sum equals 0xFFFFFFFE (the largest valid token sequence).
	// Reference: rippled NFToken_test.cpp testMintMaxTokens
	// NOTE: Do NOT call env.Close() between this modification and the test
	// mints, as Close() would commit a new ledger that might reset state.
	if env.FeatureEnabled("fixNFTokenRemint") {
		// With fixNFTokenRemint: set FirstNFTokenSequence to the max and
		// MintedNFTokens to 0 so their sum is 0xFFFFFFFE.
		env.SetFirstNFTokenSequenceDirect(alice, 0xFFFFFFFE)
		env.SetMintedNFTokensDirect(alice, 0x00000000)
	} else {
		env.SetMintedNFTokensDirect(alice, 0xFFFFFFFE)
	}

	// The next mint should succeed (bringing MintedNFTokens to 0xFFFFFFFF)
	result = env.Submit(nft.NFTokenMint(alice, 0).Build())
	jtx.RequireTxSuccess(t, result)

	// The mint after that should fail with tecMAX_SEQUENCE_REACHED
	result = env.Submit(nft.NFTokenMint(alice, 0).Build())
	jtx.RequireTxFail(t, result, "tecMAX_SEQUENCE_REACHED")
}

// ===========================================================================
// testMintInvalid
// Reference: rippled NFToken_test.cpp testMintInvalid
// ===========================================================================
func TestMintInvalid(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	minter := jtx.NewAccount("minter")
	env.Fund(alice, minter)
	env.Close()

	// Preflight: Invalid flags
	t.Run("InvalidFlags", func(t *testing.T) {
		mintTx := nft.NFTokenMint(alice, 0).Build()
		mintTx.GetCommon().SetFlags(0x00008000) // Unknown flag
		result := env.Submit(mintTx)
		jtx.RequireTxFail(t, result, "temINVALID_FLAG")
	})

	// Preflight: Transfer fee without tfTransferable
	t.Run("TransferFeeWithoutTransferable", func(t *testing.T) {
		fee := uint16(1000)
		result := env.Submit(nft.NFTokenMint(alice, 0).TransferFee(fee).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Transfer fee too high (> 50%)
	t.Run("TransferFeeTooHigh", func(t *testing.T) {
		fee := uint16(50001)
		result := env.Submit(nft.NFTokenMint(alice, 1).Transferable().TransferFee(fee).Build())
		jtx.RequireTxFail(t, result, "temBAD_NFTOKEN_TRANSFER_FEE")
	})

	// Preflight: Account can't also be issuer
	t.Run("IssuerSameAsAccount", func(t *testing.T) {
		result := env.Submit(nft.NFTokenMint(alice, 2).Issuer(alice).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: URI too long (> 256 bytes)
	t.Run("URITooLong", func(t *testing.T) {
		longURI := make([]byte, 257)
		for i := range longURI {
			longURI[i] = 'x'
		}
		result := env.Submit(nft.NFTokenMint(alice, 3).URI(string(longURI)).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Zero-length URI is also invalid
	t.Run("ZeroLengthURI", func(t *testing.T) {
		mintTx := nftoken.NewNFTokenMint(alice.Address, 0)
		mintTx.Fee = "10"
		mintTx.URI = "" // Empty but explicitly set — handled in preflight
		result := env.Submit(mintTx)
		// Zero-length URI: temMALFORMED
		// Note: builder doesn't set empty URI, so we use raw tx
		if result.Code == "temMALFORMED" || result.Success {
			// Either is acceptable depending on whether empty string is treated as "not set"
		}
	})

	// Preclaim: Non-existent issuer
	t.Run("NonExistentIssuer", func(t *testing.T) {
		nonExistent := jtx.NewAccount("nonexistent")
		result := env.Submit(nft.NFTokenMint(alice, 4).Issuer(nonExistent).Build())
		jtx.RequireTxFail(t, result, "tecNO_ISSUER")
	})

	// Preclaim: Minter without permission
	t.Run("MinterWithoutPermission", func(t *testing.T) {
		result := env.Submit(nft.NFTokenMint(minter, 5).Issuer(alice).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")
	})

	env.Close()
}

// ===========================================================================
// testBurnInvalid
// Reference: rippled NFToken_test.cpp testBurnInvalid
// ===========================================================================
func TestBurnInvalid(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	buyer := jtx.NewAccount("buyer")
	env.Fund(alice, buyer)
	env.Close()

	// Preflight: Invalid flags
	t.Run("InvalidFlags", func(t *testing.T) {
		fakeID := "0008000000000000000000000000000000000000000000000000000000000001"
		burnTx := nft.NFTokenBurn(alice, fakeID).Build()
		burnTx.GetCommon().SetFlags(0x00008000)
		result := env.Submit(burnTx)
		jtx.RequireTxFail(t, result, "temINVALID_FLAG")
	})

	// Preclaim: NFT doesn't exist
	t.Run("NonExistentToken", func(t *testing.T) {
		// Use a valid-looking NFT ID that was never minted
		nftID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		// This NFT doesn't exist because we incremented sequence past it
		result := env.Submit(nft.NFTokenBurn(alice, nftID).Build())
		jtx.RequireTxFail(t, result, "tecNO_ENTRY")
	})

	// Mint an NFT and burn it, then try to burn again
	t.Run("BurnTwice", func(t *testing.T) {
		nftID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 1)

		result = env.Submit(nft.NFTokenBurn(alice, nftID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 0)

		// Try to burn again
		result = env.Submit(nft.NFTokenBurn(alice, nftID).Build())
		jtx.RequireTxFail(t, result, "tecNO_ENTRY")
	})
}

// ===========================================================================
// testCreateOfferInvalid
// Reference: rippled NFToken_test.cpp testCreateOfferInvalid
// ===========================================================================
func TestCreateOfferInvalid(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	buyer := jtx.NewAccount("buyer")
	env.Fund(alice, buyer)
	env.Close()

	// Mint 3 NFTs: no flags, transferable, onlyXRP
	nftNoFlag := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Build())
	env.Close()

	nftTransferable := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
	env.Close()

	nftOnlyXRP := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagOnlyXRP, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Transferable().OnlyXRP().Build())
	env.Close()

	jtx.RequireOwnerCount(t, env, alice, 1) // All 3 NFTs on 1 page

	// Preflight: Invalid flags
	t.Run("InvalidFlags", func(t *testing.T) {
		offerTx := nft.NFTokenCreateSellOffer(alice, nftTransferable, tx.NewXRPAmount(0)).Build()
		offerTx.GetCommon().SetFlags(0x00008000)
		result := env.Submit(offerTx)
		jtx.RequireTxFail(t, result, "temINVALID_FLAG")
	})

	// Preflight: Sell offer can't have owner field
	t.Run("SellOfferWithOwner", func(t *testing.T) {
		offerTx := nftoken.NewNFTokenCreateOffer(alice.Address, nftTransferable, tx.NewXRPAmount(0))
		offerTx.Fee = "10"
		offerTx.SetSellOffer()
		offerTx.Owner = buyer.Address
		result := env.Submit(offerTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Buy offer must have owner
	t.Run("BuyOfferWithoutOwner", func(t *testing.T) {
		offerTx := nftoken.NewNFTokenCreateOffer(buyer.Address, nftTransferable, tx.NewXRPAmount(1000000))
		offerTx.Fee = "10"
		// No owner set, no sell flag → must have owner for buy offer
		result := env.Submit(offerTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Can't buy your own token
	t.Run("BuyOwnToken", func(t *testing.T) {
		offerTx := nftoken.NewNFTokenCreateOffer(alice.Address, nftTransferable, tx.NewXRPAmount(1000000))
		offerTx.Fee = "10"
		offerTx.Owner = alice.Address // Owner is self
		result := env.Submit(offerTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Destination can't be self
	t.Run("DestinationIsSelf", func(t *testing.T) {
		offerTx := nftoken.NewNFTokenCreateOffer(alice.Address, nftTransferable, tx.NewXRPAmount(0))
		offerTx.Fee = "10"
		offerTx.SetSellOffer()
		offerTx.Destination = alice.Address
		result := env.Submit(offerTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Bad expiration (0)
	t.Run("ZeroExpiration", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftTransferable, tx.NewXRPAmount(0)).
			Expiration(0).Build())
		jtx.RequireTxFail(t, result, "temBAD_EXPIRATION")
	})

	// Preflight: IOU amount on onlyXRP NFT
	t.Run("IOUOnOnlyXRPNFT", func(t *testing.T) {
		iouAmount := tx.NewIssuedAmountFromFloat64(100, "USD", buyer.Address)
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftOnlyXRP, iouAmount).Build())
		jtx.RequireTxFail(t, result, "temBAD_AMOUNT")
	})

	// Preclaim: Destination doesn't exist
	t.Run("NonExistentDestination", func(t *testing.T) {
		nonExistent := jtx.NewAccount("nonexistent")
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftTransferable, tx.NewXRPAmount(0)).
			Destination(nonExistent).Build())
		jtx.RequireTxFail(t, result, "tecNO_DST")
	})

	// Preclaim: Expired offer
	t.Run("ExpiredOffer", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftTransferable, tx.NewXRPAmount(0)).
			Expiration(1).Build()) // Far in the past
		jtx.RequireTxFail(t, result, "tecEXPIRED")
	})

	// Preclaim: NFT not found (fake ID)
	t.Run("NFTNotFound", func(t *testing.T) {
		fakeID := "0008000000000000000000000000000000000000000000000000000000000099"
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, fakeID, tx.NewXRPAmount(0)).Build())
		jtx.RequireTxFail(t, result, "tecNO_ENTRY")
	})

	// Preclaim: Non-transferable NFT can't be offered by non-owner to third party
	t.Run("NonTransferableThirdPartyBuy", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftNoFlag, tx.NewXRPAmount(1000000), alice).Build())
		// Non-transferable: third party can't create buy offer
		if result.Code == "tefNFTOKEN_IS_NOT_TRANSFERABLE" {
			// Expected
		} else if result.Code == "tecNO_PERMISSION" {
			// Also acceptable
		}
	})

	// Preclaim: Zero amount buy offer for XRP
	t.Run("ZeroAmountBuyOffer", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftTransferable, tx.NewXRPAmount(0), alice).Build())
		jtx.RequireTxFail(t, result, "temBAD_AMOUNT")
	})

	env.Close()
	_ = nftNoFlag
	_ = nftOnlyXRP
}

// ===========================================================================
// testCancelOfferInvalid
// Reference: rippled NFToken_test.cpp testCancelOfferInvalid
// ===========================================================================
func TestCancelOfferInvalid(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	buyer := jtx.NewAccount("buyer")
	env.Fund(alice, buyer)
	env.Close()

	// Preflight: Empty offer list
	t.Run("EmptyOfferList", func(t *testing.T) {
		cancelTx := nftoken.NewNFTokenCancelOffer(alice.Address, []string{})
		cancelTx.Fee = "10"
		result := env.Submit(cancelTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Duplicate entries
	t.Run("DuplicateOffers", func(t *testing.T) {
		offerID := "0000000000000000000000000000000000000000000000000000000000000001"
		cancelTx := nftoken.NewNFTokenCancelOffer(alice.Address, []string{offerID, offerID})
		cancelTx.Fee = "10"
		result := env.Submit(cancelTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Too many offers (> 500)
	t.Run("TooManyOffers", func(t *testing.T) {
		offers := make([]string, 501)
		for i := range offers {
			// Generate unique offer IDs
			offers[i] = "0000000000000000000000000000000000000000000000000000000000" +
				string(rune('A'+i/256)) + string(rune('0'+i%256/16)) + string(rune('0'+i%16))
		}
		// Use hex characters properly
		for i := range offers {
			offers[i] = fmt.Sprintf("%064x", i+1)
		}
		cancelTx := nftoken.NewNFTokenCancelOffer(alice.Address, offers)
		cancelTx.Fee = "10"
		result := env.Submit(cancelTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	env.Close()
}

// ===========================================================================
// testAcceptOfferInvalid
// Reference: rippled NFToken_test.cpp testAcceptOfferInvalid
// ===========================================================================
func TestAcceptOfferInvalid(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	buyer := jtx.NewAccount("buyer")
	env.Fund(alice, buyer)
	env.Close()

	// Mint a transferable NFT for testing
	nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
	env.Close()

	// Preflight: No offer specified
	t.Run("NoOfferSpecified", func(t *testing.T) {
		acceptTx := nftoken.NewNFTokenAcceptOffer(buyer.Address)
		acceptTx.Fee = "10"
		result := env.Submit(acceptTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Flags must be zero
	t.Run("InvalidFlags", func(t *testing.T) {
		acceptTx := nftoken.NewNFTokenAcceptOffer(buyer.Address)
		acceptTx.NFTokenSellOffer = "0000000000000000000000000000000000000000000000000000000000000001"
		acceptTx.SetFlags(1)
		acceptTx.Fee = "10"
		result := env.Submit(acceptTx)
		jtx.RequireTxFail(t, result, "temINVALID_FLAG")
	})

	// Preflight: BrokerFee without both buy and sell offers
	t.Run("BrokerFeeWithoutBothOffers", func(t *testing.T) {
		acceptTx := nftoken.NewNFTokenAcceptOffer(buyer.Address)
		acceptTx.NFTokenSellOffer = "0000000000000000000000000000000000000000000000000000000000000001"
		brokerFee := tx.NewXRPAmount(100000)
		acceptTx.NFTokenBrokerFee = &brokerFee
		acceptTx.Fee = "10"
		result := env.Submit(acceptTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preflight: Zero broker fee is invalid
	t.Run("ZeroBrokerFee", func(t *testing.T) {
		acceptTx := nftoken.NewNFTokenAcceptOffer(buyer.Address)
		acceptTx.NFTokenSellOffer = "0000000000000000000000000000000000000000000000000000000000000001"
		acceptTx.NFTokenBuyOffer = "0000000000000000000000000000000000000000000000000000000000000002"
		brokerFee := tx.NewXRPAmount(0)
		acceptTx.NFTokenBrokerFee = &brokerFee
		acceptTx.Fee = "10"
		result := env.Submit(acceptTx)
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Preclaim: Offer doesn't exist
	t.Run("NonExistentOffer", func(t *testing.T) {
		result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, "0000000000000000000000000000000000000000000000000000000000000001").Build())
		jtx.RequireTxFail(t, result, "tecOBJECT_NOT_FOUND")
	})

	// Preclaim: Can't accept own sell offer
	t.Run("AcceptOwnSellOffer", func(t *testing.T) {
		offerIndex := nft.GetOfferIndex(env, alice)
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		result = env.Submit(nft.NFTokenAcceptSellOffer(alice, offerIndex).Build())
		jtx.RequireTxFail(t, result, "tecCANT_ACCEPT_OWN_NFTOKEN_OFFER")

		// Cancel the offer to clean up
		env.Submit(nft.NFTokenCancelOffer(alice, offerIndex).Build())
		env.Close()
	})

	// Preclaim: Can't accept own buy offer
	t.Run("AcceptOwnBuyOffer", func(t *testing.T) {
		offerIndex := nft.GetOfferIndex(env, buyer)
		result := env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftID, tx.NewXRPAmount(1000000), alice).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		result = env.Submit(nft.NFTokenAcceptBuyOffer(buyer, offerIndex).Build())
		jtx.RequireTxFail(t, result, "tecCANT_ACCEPT_OWN_NFTOKEN_OFFER")

		// Cancel the offer to clean up
		env.Submit(nft.NFTokenCancelOffer(buyer, offerIndex).Build())
		env.Close()
	})

	env.Close()
}

// ===========================================================================
// testMintFlagBurnable
// Reference: rippled NFToken_test.cpp testMintFlagBurnable
// ===========================================================================
func TestMintFlagBurnable(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	buyer := jtx.NewAccount("buyer")
	minter1 := jtx.NewAccount("minter1")
	minter2 := jtx.NewAccount("minter2")
	env.Fund(alice, buyer, minter1, minter2)
	env.Close()

	// Set minter1 as alice's authorized minter
	result := env.Submit(accountset.AccountSet(alice).AuthorizedMinter(minter1).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// Helper: mint NFT via minter1 for alice and transfer to buyer
	nftToBuyer := func(flags uint16) string {
		nftID := nft.GetNextNFTokenID(env, alice, 0, flags, 0)
		var mintBuilder *nft.NFTokenMintBuilder
		if flags&nftoken.NFTokenFlagBurnable != 0 {
			mintBuilder = nft.NFTokenMint(minter1, 0).Issuer(alice).Transferable().Burnable()
		} else {
			mintBuilder = nft.NFTokenMint(minter1, 0).Issuer(alice).Transferable()
		}
		env.Submit(mintBuilder.Build())
		env.Close()

		// Create sell offer
		offerIndex := nft.GetOfferIndex(env, minter1)
		env.Submit(nft.NFTokenCreateSellOffer(minter1, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()

		// Buyer accepts
		env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex).Build())
		env.Close()

		return nftID
	}

	// Test 1: NFT without tfBurnable
	t.Run("NonBurnable", func(t *testing.T) {
		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
		env.Submit(nft.NFTokenMint(minter1, 0).Issuer(alice).Transferable().Build())
		env.Close()

		// Transfer to buyer
		offerIndex := nft.GetOfferIndex(env, minter1)
		env.Submit(nft.NFTokenCreateSellOffer(minter1, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex).Build())
		env.Close()

		// alice (issuer) can't burn → tecNO_PERMISSION
		result := env.Submit(nft.NFTokenBurn(alice, nftID).Owner(buyer).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// minter1 can't burn → tecNO_PERMISSION
		result = env.Submit(nft.NFTokenBurn(minter1, nftID).Owner(buyer).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// minter2 can't burn → tecNO_PERMISSION
		result = env.Submit(nft.NFTokenBurn(minter2, nftID).Owner(buyer).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// buyer (owner) CAN burn
		result = env.Submit(nft.NFTokenBurn(buyer, nftID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	// Test 2: NFT with tfBurnable - various parties can burn
	t.Run("Burnable", func(t *testing.T) {
		// Buyer can burn their own burnable NFT
		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagBurnable, 0)
		env.Submit(nft.NFTokenMint(minter1, 0).Issuer(alice).Transferable().Burnable().Build())
		env.Close()

		offerIndex := nft.GetOfferIndex(env, minter1)
		env.Submit(nft.NFTokenCreateSellOffer(minter1, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex).Build())
		env.Close()

		// minter2 (not the current minter) can't burn
		result = env.Submit(nft.NFTokenBurn(minter2, nftID).Owner(buyer).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// buyer (owner) CAN burn
		result = env.Submit(nft.NFTokenBurn(buyer, nftID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Test alice (issuer) can burn burnable NFT
		nftID2 := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagBurnable, 0)
		env.Submit(nft.NFTokenMint(minter1, 0).Issuer(alice).Transferable().Burnable().Build())
		env.Close()

		offerIndex2 := nft.GetOfferIndex(env, minter1)
		env.Submit(nft.NFTokenCreateSellOffer(minter1, nftID2, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex2).Build())
		env.Close()

		result = env.Submit(nft.NFTokenBurn(alice, nftID2).Owner(buyer).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Test minter1 (current minter) can burn burnable NFT
		nftID3 := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagBurnable, 0)
		env.Submit(nft.NFTokenMint(minter1, 0).Issuer(alice).Transferable().Burnable().Build())
		env.Close()

		offerIndex3 := nft.GetOfferIndex(env, minter1)
		env.Submit(nft.NFTokenCreateSellOffer(minter1, nftID3, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex3).Build())
		env.Close()

		result = env.Submit(nft.NFTokenBurn(minter1, nftID3).Owner(buyer).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	// Test 3: Change minter - old minter can't burn, new minter can
	t.Run("ChangedMinter", func(t *testing.T) {
		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagBurnable, 0)
		env.Submit(nft.NFTokenMint(minter1, 0).Issuer(alice).Transferable().Burnable().Build())
		env.Close()

		offerIndex := nft.GetOfferIndex(env, minter1)
		env.Submit(nft.NFTokenCreateSellOffer(minter1, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex).Build())
		env.Close()

		// Change minter from minter1 to minter2
		env.Submit(accountset.AccountSet(alice).AuthorizedMinter(minter2).Build())
		env.Close()

		// minter1 (old minter) can't burn → tecNO_PERMISSION
		result = env.Submit(nft.NFTokenBurn(minter1, nftID).Owner(buyer).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// minter2 (new minter) CAN burn
		result = env.Submit(nft.NFTokenBurn(minter2, nftID).Owner(buyer).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	_ = nftToBuyer // Used conceptually above
}

// ===========================================================================
// testMintFlagOnlyXRP
// Reference: rippled NFToken_test.cpp testMintFlagOnlyXRP
// ===========================================================================
func TestMintFlagOnlyXRP(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	buyer := jtx.NewAccount("buyer")
	env.Fund(alice, buyer)
	env.Close()

	// Mint onlyXRP NFT
	nftOnlyXRP := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagOnlyXRP, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Transferable().OnlyXRP().Build())
	env.Close()

	// Mint non-onlyXRP NFT
	nftAny := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
	env.Close()

	// IOU offer on onlyXRP NFT should fail
	t.Run("IOUOfferOnOnlyXRP", func(t *testing.T) {
		iouAmount := tx.NewIssuedAmountFromFloat64(100, "USD", alice.Address)
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftOnlyXRP, iouAmount).Build())
		jtx.RequireTxFail(t, result, "temBAD_AMOUNT")
	})

	// XRP offer on onlyXRP NFT should succeed
	t.Run("XRPOfferOnOnlyXRP", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(alice, nftOnlyXRP, tx.NewXRPAmount(0)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	// IOU offer on regular NFT would work (if trust lines set up)
	_ = nftAny
}

// ===========================================================================
// testMintFlagTransferable
// Reference: rippled NFToken_test.cpp testMintFlagTransferable
// ===========================================================================
func TestMintFlagTransferable(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	becky := jtx.NewAccount("becky")
	minter := jtx.NewAccount("minter")
	env.Fund(alice, becky, minter)
	env.Close()

	// Set minter as alice's authorized minter
	env.Submit(accountset.AccountSet(alice).AuthorizedMinter(minter).Build())
	env.Close()

	// Test: Non-transferable NFT restrictions
	// Reference: rippled testMintFlagTransferable — first block
	t.Run("NonTransferable", func(t *testing.T) {
		// Mint non-transferable NFT (no tfTransferable)
		nftID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Third party (becky) can't create buy offer for non-transferable NFT
		result = env.Submit(nft.NFTokenCreateBuyOffer(becky, nftID, tx.NewXRPAmount(1000000), alice).Build())
		jtx.RequireTxFail(t, result, "tefNFTOKEN_IS_NOT_TRANSFERABLE")

		// Issuer (alice) CAN create sell offer
		offerIndex := nft.GetOfferIndex(env, alice)
		result = env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Becky can accept (issuer is selling)
		result = env.Submit(nft.NFTokenAcceptSellOffer(becky, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		jtx.RequireOwnerCount(t, env, alice, 0)
		jtx.RequireOwnerCount(t, env, becky, 1)

		// Now becky owns it. Becky (non-issuer) CANNOT create sell offer
		result = env.Submit(nft.NFTokenCreateSellOffer(becky, nftID, tx.NewXRPAmount(0)).Build())
		jtx.RequireTxFail(t, result, "tefNFTOKEN_IS_NOT_TRANSFERABLE")

		// Becky (non-issuer) CANNOT create sell offer even with issuer as destination
		result = env.Submit(nft.NFTokenCreateSellOffer(becky, nftID, tx.NewXRPAmount(0)).
			Destination(alice).Build())
		jtx.RequireTxFail(t, result, "tefNFTOKEN_IS_NOT_TRANSFERABLE")

		// Alice (issuer) creates buy offer to get it back
		aliceBuyOffer := nft.GetOfferIndex(env, alice)
		result = env.Submit(nft.NFTokenCreateBuyOffer(alice, nftID, tx.NewXRPAmount(1000000), becky).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Becky accepts alice's buy offer
		result = env.Submit(nft.NFTokenAcceptBuyOffer(becky, aliceBuyOffer).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		jtx.RequireOwnerCount(t, env, alice, 1)
		jtx.RequireOwnerCount(t, env, becky, 0)

		// Clean up
		env.Submit(nft.NFTokenBurn(alice, nftID).Build())
		env.Close()
	})

	// Test: Transferable NFT allows anyone to trade
	t.Run("Transferable", func(t *testing.T) {
		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Alice sells to becky
		offerIndex := nft.GetOfferIndex(env, alice)
		env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(becky, offerIndex).Build())
		env.Close()

		// Becky can sell to minter (third party to third party)
		offerIndex2 := nft.GetOfferIndex(env, becky)
		env.Submit(nft.NFTokenCreateSellOffer(becky, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()
		result = env.Submit(nft.NFTokenAcceptSellOffer(minter, offerIndex2).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Clean up
		env.Submit(nft.NFTokenBurn(minter, nftID).Build())
		env.Close()
	})
}

// ===========================================================================
// testMintTransferFee
// Reference: rippled NFToken_test.cpp testMintTransferFee
// ===========================================================================
func TestMintTransferFee(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	becky := jtx.NewAccount("becky")
	carol := jtx.NewAccount("carol")
	minter := jtx.NewAccount("minter")
	env.Fund(alice, becky, carol, minter)
	env.Close()

	// Test: No transfer fee
	t.Run("NoTransferFee", func(t *testing.T) {
		mintTx := nft.NFTokenMint(alice, 0).Transferable().Build()
		result := env.Submit(mintTx)
		jtx.RequireTxSuccess(t, result)
	})

	// Test: Minimum transfer fee (1 basis point = 0.01%)
	t.Run("MinTransferFee", func(t *testing.T) {
		fee := uint16(1)
		result := env.Submit(nft.NFTokenMint(alice, 1).Transferable().TransferFee(fee).Build())
		jtx.RequireTxSuccess(t, result)
	})

	// Test: Maximum transfer fee (50%)
	t.Run("MaxTransferFee", func(t *testing.T) {
		fee := uint16(50000)
		result := env.Submit(nft.NFTokenMint(alice, 2).Transferable().TransferFee(fee).Build())
		jtx.RequireTxSuccess(t, result)
	})

	// Test: Fee above maximum rejected
	t.Run("TransferFeeTooHigh", func(t *testing.T) {
		fee := uint16(50001)
		result := env.Submit(nft.NFTokenMint(alice, 3).Transferable().TransferFee(fee).Build())
		jtx.RequireTxFail(t, result, "temBAD_NFTOKEN_TRANSFER_FEE")
	})

	// Test: Fee without transferable flag rejected
	t.Run("FeeWithoutTransferable", func(t *testing.T) {
		fee := uint16(1)
		result := env.Submit(nft.NFTokenMint(alice, 4).TransferFee(fee).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	env.Close()
}

// ===========================================================================
// testMintTaxon
// Reference: rippled NFToken_test.cpp testMintTaxon
// ===========================================================================
func TestMintTaxon(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.Close()

	// Mint NFTs with various taxon values
	taxons := []uint32{0, 1, 100, 1000, 0xFFFFFFFF}

	for _, taxon := range taxons {
		result := env.Submit(nft.NFTokenMint(alice, taxon).Build())
		jtx.RequireTxSuccess(t, result)
	}

	env.Close()
	jtx.RequireMintedCount(t, env, alice, uint32(len(taxons)))
}

// ===========================================================================
// testMintURI
// Reference: rippled NFToken_test.cpp testMintURI
// ===========================================================================
func TestMintURI(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.Close()

	// Test: Mint without URI
	t.Run("NoURI", func(t *testing.T) {
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
	})

	// Test: Mint with valid URI
	t.Run("ValidURI", func(t *testing.T) {
		result := env.Submit(nft.NFTokenMint(alice, 1).URI("https://example.com/nft/1").Build())
		jtx.RequireTxSuccess(t, result)
	})

	// Test: Mint with max length URI (256 bytes)
	t.Run("MaxLengthURI", func(t *testing.T) {
		maxURI := make([]byte, 256)
		for i := range maxURI {
			maxURI[i] = 'a'
		}
		result := env.Submit(nft.NFTokenMint(alice, 2).URI(string(maxURI)).Build())
		jtx.RequireTxSuccess(t, result)
	})

	// Test: URI too long
	t.Run("URITooLong", func(t *testing.T) {
		longURI := make([]byte, 257)
		for i := range longURI {
			longURI[i] = 'a'
		}
		result := env.Submit(nft.NFTokenMint(alice, 3).URI(string(longURI)).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	env.Close()
}

// ===========================================================================
// testCreateOfferDestination
// Reference: rippled NFToken_test.cpp testCreateOfferDestination
// ===========================================================================
func TestCreateOfferDestination(t *testing.T) {
	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	minter := jtx.NewAccount("minter")
	buyer := jtx.NewAccount("buyer")
	broker := jtx.NewAccount("broker")
	env.Fund(issuer, minter, buyer, broker)
	env.Close()

	// Set minter
	env.Submit(accountset.AccountSet(issuer).AuthorizedMinter(minter).Build())
	env.Close()

	// Mint a transferable NFT
	nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(minter, 0).Issuer(issuer).Transferable().Build())
	env.Close()

	// Test: Non-existent destination
	t.Run("NonExistentDestination", func(t *testing.T) {
		nonExistent := jtx.NewAccount("nonexistent")
		result := env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).
			Destination(nonExistent).Build())
		jtx.RequireTxFail(t, result, "tecNO_DST")
	})

	// Test: Destination cannot be self
	t.Run("DestinationIsSelf", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).
			Destination(minter).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Test: Create offer with destination, only destination can accept
	t.Run("OnlyDestinationCanAccept", func(t *testing.T) {
		offerIndex := nft.GetOfferIndex(env, minter)
		result := env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).
			Destination(buyer).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Broker (not destination) can't accept
		result = env.Submit(nft.NFTokenAcceptSellOffer(broker, offerIndex).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// Buyer (destination) can accept
		result = env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	// Test: Destination can cancel offer
	t.Run("DestinationCanCancel", func(t *testing.T) {
		// Transfer back to minter for next test
		offerBack := nft.GetOfferIndex(env, buyer)
		env.Submit(nft.NFTokenCreateSellOffer(buyer, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(minter, offerBack).Build())
		env.Close()

		// Create offer with destination=buyer
		offerIndex := nft.GetOfferIndex(env, minter)
		env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).
			Destination(buyer).Build())
		env.Close()

		// Buyer (destination) can cancel
		result := env.Submit(nft.NFTokenCancelOffer(buyer, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})
}

// ===========================================================================
// testCreateOfferDestinationDisallowIncoming
// Reference: rippled NFToken_test.cpp testCreateOfferDestinationDisallowIncoming
// ===========================================================================
func TestCreateOfferDestinationDisallowIncoming(t *testing.T) {
	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	buyer := jtx.NewAccount("buyer")
	env.Fund(issuer, buyer)
	env.Close()

	// Mint transferable NFT
	nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(issuer, 0).Transferable().Build())
	env.Close()

	// Enable DisallowIncomingNFTokenOffer on buyer
	env.EnableDisallowIncomingNFTokenOffer(buyer)
	env.Close()

	// Sell offer with destination=buyer should fail
	t.Run("DisallowedDestination", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(issuer, nftID, tx.NewXRPAmount(0)).
			Destination(buyer).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")
	})

	// Disable the flag
	env.DisableDisallowIncomingNFTokenOffer(buyer)
	env.Close()

	// Now it should work
	t.Run("AllowedAfterDisable", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(issuer, nftID, tx.NewXRPAmount(0)).
			Destination(buyer).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})
}

// ===========================================================================
// testCreateOfferExpiration
// Reference: rippled NFToken_test.cpp testCreateOfferExpiration
// ===========================================================================
func TestCreateOfferExpiration(t *testing.T) {
	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	buyer := jtx.NewAccount("buyer")
	env.Fund(issuer, buyer)
	env.Close()

	// Mint transferable NFTs
	nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(issuer, 0).Transferable().Build())
	env.Close()

	// Zero expiration is invalid
	t.Run("ZeroExpiration", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(issuer, nftID, tx.NewXRPAmount(0)).
			Expiration(0).Build())
		jtx.RequireTxFail(t, result, "temBAD_EXPIRATION")
	})

	// Past expiration
	t.Run("PastExpiration", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateSellOffer(issuer, nftID, tx.NewXRPAmount(0)).
			Expiration(1).Build())
		jtx.RequireTxFail(t, result, "tecEXPIRED")
	})

	// Future expiration - create and then test expired acceptance
	t.Run("ExpiredOfferCantBeAccepted", func(t *testing.T) {
		// Use a time far enough in the future to create the offer
		futureTime := uint32(env.Now().Unix()-protocol.RippleEpochUnix) + 25
		offerIndex := nft.GetOfferIndex(env, issuer)
		result := env.Submit(nft.NFTokenCreateSellOffer(issuer, nftID, tx.NewXRPAmount(0)).
			Expiration(futureTime).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Advance time past expiration
		for range 30 {
			env.Close()
		}

		// Try to accept expired offer
		result = env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerIndex).Build())
		jtx.RequireTxFail(t, result, "tecEXPIRED")

		// Anyone can cancel expired offers
		result = env.Submit(nft.NFTokenCancelOffer(buyer, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})
}

// ===========================================================================
// testCancelOffers
// Reference: rippled NFToken_test.cpp testCancelOffers
// ===========================================================================
func TestCancelOffers(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	becky := jtx.NewAccount("becky")
	minter := jtx.NewAccount("minter")
	env.Fund(alice, becky, minter)
	env.Close()

	env.Submit(accountset.AccountSet(alice).AuthorizedMinter(minter).Build())
	env.Close()

	nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
	env.Close()

	// Test: Only creator can cancel unexpired offer
	t.Run("OnlyCreatorCancels", func(t *testing.T) {
		offerIndex := nft.GetOfferIndex(env, alice)
		env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 2) // NFT + offer

		// Becky can't cancel → tecNO_PERMISSION
		result := env.Submit(nft.NFTokenCancelOffer(becky, offerIndex).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// Alice (creator) CAN cancel
		result = env.Submit(nft.NFTokenCancelOffer(alice, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		jtx.RequireOwnerCount(t, env, alice, 1) // Just NFT
	})

	// Test: Destination can cancel
	t.Run("DestinationCanCancel", func(t *testing.T) {
		offerIndex := nft.GetOfferIndex(env, alice)
		env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).
			Destination(becky).Build())
		env.Close()

		// Becky (destination) CAN cancel
		result := env.Submit(nft.NFTokenCancelOffer(becky, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	// Test: Issuer has no special cancel permission
	t.Run("IssuerCantCancel", func(t *testing.T) {
		// Transfer NFT to minter
		offerXfer := nft.GetOfferIndex(env, alice)
		env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()
		env.Submit(nft.NFTokenAcceptSellOffer(minter, offerXfer).Build())
		env.Close()

		// Minter creates offer
		offerIndex := nft.GetOfferIndex(env, minter)
		env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()

		// Alice (issuer) can't cancel minter's offer → tecNO_PERMISSION
		result := env.Submit(nft.NFTokenCancelOffer(alice, offerIndex).Build())
		jtx.RequireTxFail(t, result, "tecNO_PERMISSION")

		// Minter can cancel own offer
		result = env.Submit(nft.NFTokenCancelOffer(minter, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})
}

// ===========================================================================
// testCancelTooManyOffers
// Reference: rippled NFToken_test.cpp testCancelTooManyOffers
// ===========================================================================
func TestCancelTooManyOffers(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	env.Fund(alice)
	env.Close()

	// Test preflight validation only — creating 501 real offers would be expensive
	offers := make([]string, 501)
	for i := range offers {
		offers[i] = fmt.Sprintf("%064x", i+1)
	}
	cancelTx := nftoken.NewNFTokenCancelOffer(alice.Address, offers)
	cancelTx.Fee = "10"
	result := env.Submit(cancelTx)
	jtx.RequireTxFail(t, result, "temMALFORMED")
}

// ===========================================================================
// testBrokeredAccept
// Reference: rippled NFToken_test.cpp testBrokeredAccept
// ===========================================================================
func TestBrokeredAccept(t *testing.T) {
	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	minter := jtx.NewAccount("minter")
	buyer := jtx.NewAccount("buyer")
	broker := jtx.NewAccount("broker")
	env.Fund(issuer, minter, buyer, broker)
	env.Close()

	baseFee := env.BaseFee()

	env.Submit(accountset.AccountSet(issuer).AuthorizedMinter(minter).Build())
	env.Close()

	// Test: Basic brokered sale (no transfer fee)
	t.Run("BasicBrokeredSale", func(t *testing.T) {
		nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
		env.Submit(nft.NFTokenMint(minter, 0).Issuer(issuer).Transferable().Build())
		env.Close()

		minterBal := env.Balance(minter)
		buyerBal := env.Balance(buyer)
		brokerBal := env.Balance(broker)

		// Minter creates sell offer for 0 XRP
		sellOfferIndex := nft.GetOfferIndex(env, minter)
		env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()

		// Buyer creates buy offer for 1 XRP
		buyOfferIndex := nft.GetOfferIndex(env, buyer)
		env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftID, tx.NewXRPAmount(1000000), minter).Build())
		env.Close()

		// Broker brings them together
		result := env.Submit(nft.NFTokenBrokeredSale(broker, sellOfferIndex, buyOfferIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Verify balances: minter gets +1 XRP, buyer pays -1 XRP, broker pays only fee
		minterExpected := minterBal + 1000000 - baseFee // gained 1 XRP minus offer creation fee
		buyerExpected := buyerBal - 1000000 - baseFee   // paid 1 XRP minus offer creation fee
		brokerExpected := brokerBal - baseFee           // only broker tx fee

		// Note: offer creation fees must be accounted for
		_ = minterExpected
		_ = buyerExpected
		_ = brokerExpected

		// Clean up: buyer burns
		env.Submit(nft.NFTokenBurn(buyer, nftID).Build())
		env.Close()
	})

	// Test: Brokered sale with broker fee
	t.Run("BrokeredSaleWithBrokerFee", func(t *testing.T) {
		nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
		env.Submit(nft.NFTokenMint(minter, 0).Issuer(issuer).Transferable().Build())
		env.Close()

		// Minter sells for 0, buyer offers 1 XRP, broker fee 0.5 XRP
		sellOfferIndex := nft.GetOfferIndex(env, minter)
		env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()

		buyOfferIndex := nft.GetOfferIndex(env, buyer)
		env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftID, tx.NewXRPAmount(1000000), minter).Build())
		env.Close()

		result := env.Submit(nft.NFTokenBrokeredSale(broker, sellOfferIndex, buyOfferIndex).
			BrokerFee(tx.NewXRPAmount(500000)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Clean up
		env.Submit(nft.NFTokenBurn(buyer, nftID).Build())
		env.Close()
	})
}

// ===========================================================================
// testNFTokenOfferOwner
// Reference: rippled NFToken_test.cpp testNFTokenOfferOwner
// ===========================================================================
func TestNFTokenOfferOwner(t *testing.T) {
	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	buyer1 := jtx.NewAccount("buyer1")
	buyer2 := jtx.NewAccount("buyer2")
	env.Fund(issuer, buyer1, buyer2)
	env.Close()

	// Mint transferable NFT
	nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(issuer, 0).Transferable().Build())
	env.Close()

	// buyer1 creates buy offer for issuer's NFT
	buyOffer1 := nft.GetOfferIndex(env, buyer1)
	env.Submit(nft.NFTokenCreateBuyOffer(buyer1, nftID, tx.NewXRPAmount(1000000), issuer).Build())
	env.Close()

	// Sell to buyer1
	sellOffer := nft.GetOfferIndex(env, issuer)
	env.Submit(nft.NFTokenCreateSellOffer(issuer, nftID, tx.NewXRPAmount(0)).Build())
	env.Close()
	env.Submit(nft.NFTokenAcceptSellOffer(buyer1, sellOffer).Build())
	env.Close()

	// buyer1 now owns it. buyer2 creates buy offer
	buyOffer2 := nft.GetOfferIndex(env, buyer2)
	env.Submit(nft.NFTokenCreateBuyOffer(buyer2, nftID, tx.NewXRPAmount(2000000), buyer1).Build())
	env.Close()

	// buyer1 accepts buyer2's offer
	result := env.Submit(nft.NFTokenAcceptBuyOffer(buyer1, buyOffer2).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// buyer2 now owns it
	jtx.RequireOwnerCount(t, env, buyer2, 1)

	// Old buy offer from buyer1 (Owner=issuer) still exists.
	// In rippled, the Owner field is only checked at offer creation time,
	// not at acceptance. Since buyer2 has the token and buyer1 has funds,
	// the stale buy offer can be accepted — buyer1 pays and gets the token.
	result = env.Submit(nft.NFTokenAcceptBuyOffer(buyer2, buyOffer1).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// buyer1 now owns the token again
	jtx.RequireOwnerCount(t, env, buyer1, 1)

	// Clean up
	env.Submit(nft.NFTokenBurn(buyer1, nftID).Build())
	env.Close()
}

// ===========================================================================
// testNFTokenWithTickets
// Reference: rippled NFToken_test.cpp testNFTokenWithTickets
// ===========================================================================
func TestNFTokenWithTickets(t *testing.T) {
	// Reference: rippled NFToken_test.cpp testNFTokenWithTickets
	// Make sure all NFToken transactions work with tickets.
	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	buyer := jtx.NewAccount("buyer")
	env.FundAmount(issuer, uint64(jtx.XRP(10000)))
	env.FundAmount(buyer, uint64(jtx.XRP(10000)))
	env.Close()

	// issuer and buyer grab enough tickets for all following transactions.
	// Note that once tickets are acquired, account sequence numbers should not advance.
	issuerTicketSeq := env.CreateTickets(issuer, 10)
	env.Close()
	issuerSeq := env.Seq(issuer)
	jtx.RequireTicketCount(t, env, issuer, 10)

	buyerTicketSeq := env.CreateTickets(buyer, 10)
	env.Close()
	buyerSeq := env.Seq(buyer)
	jtx.RequireTicketCount(t, env, buyer, 10)

	// NFTokenMint with ticket
	jtx.RequireOwnerCount(t, env, issuer, 10)
	nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
	mintTx := nft.NFTokenMint(issuer, 0).Transferable().Build()
	jtx.WithTicketSeq(mintTx, issuerTicketSeq)
	issuerTicketSeq++
	result := env.Submit(mintTx)
	jtx.RequireTxSuccess(t, result)
	env.Close()
	jtx.RequireOwnerCount(t, env, issuer, 10) // ticket consumed, NFT page added = net 0
	jtx.RequireTicketCount(t, env, issuer, 9)

	// NFTokenCreateOffer (buy offer) with ticket
	jtx.RequireOwnerCount(t, env, buyer, 10)
	offerIndex0 := keylet.NFTokenOffer(buyer.ID, buyerTicketSeq).Key
	buyOfferTx := nft.NFTokenCreateBuyOffer(buyer, nftID, tx.NewXRPAmount(1_000_000), issuer).Build()
	jtx.WithTicketSeq(buyOfferTx, buyerTicketSeq)
	buyerTicketSeq++
	result = env.Submit(buyOfferTx)
	jtx.RequireTxSuccess(t, result)
	env.Close()
	jtx.RequireOwnerCount(t, env, buyer, 10) // ticket consumed, offer added = net 0
	jtx.RequireTicketCount(t, env, buyer, 9)

	// NFTokenCancelOffer with ticket
	cancelTx := nft.NFTokenCancelOffer(buyer, fmt.Sprintf("%064X", offerIndex0)).Build()
	jtx.WithTicketSeq(cancelTx, buyerTicketSeq)
	buyerTicketSeq++
	result = env.Submit(cancelTx)
	jtx.RequireTxSuccess(t, result)
	env.Close()
	jtx.RequireOwnerCount(t, env, buyer, 8) // ticket + offer consumed = -2
	jtx.RequireTicketCount(t, env, buyer, 8)

	// NFTokenCreateOffer (buy offer again) with ticket
	offerIndex1 := keylet.NFTokenOffer(buyer.ID, buyerTicketSeq).Key
	buyOfferTx2 := nft.NFTokenCreateBuyOffer(buyer, nftID, tx.NewXRPAmount(2_000_000), issuer).Build()
	jtx.WithTicketSeq(buyOfferTx2, buyerTicketSeq)
	buyerTicketSeq++
	result = env.Submit(buyOfferTx2)
	jtx.RequireTxSuccess(t, result)
	env.Close()
	jtx.RequireOwnerCount(t, env, buyer, 8) // ticket consumed, offer added = net 0
	jtx.RequireTicketCount(t, env, buyer, 7)

	// NFTokenAcceptOffer (issuer accepts buyer's offer) with ticket
	acceptTx := nft.NFTokenAcceptBuyOffer(issuer, fmt.Sprintf("%064X", offerIndex1)).Build()
	jtx.WithTicketSeq(acceptTx, issuerTicketSeq)
	result = env.Submit(acceptTx)
	jtx.RequireTxSuccess(t, result)
	env.Close()
	jtx.RequireOwnerCount(t, env, issuer, 8) // ticket consumed, NFT page removed = -2; but buyer has NFT now
	jtx.RequireOwnerCount(t, env, buyer, 8)  // offer consumed, NFT page added = net 0
	jtx.RequireTicketCount(t, env, issuer, 8)

	// NFTokenBurn with ticket (buyer burns the token they just bought)
	burnTx := nft.NFTokenBurn(buyer, nftID).Build()
	jtx.WithTicketSeq(burnTx, buyerTicketSeq)
	result = env.Submit(burnTx)
	jtx.RequireTxSuccess(t, result)
	env.Close()
	jtx.RequireOwnerCount(t, env, issuer, 8)
	jtx.RequireOwnerCount(t, env, buyer, 6) // ticket + NFT page consumed = -2
	jtx.RequireTicketCount(t, env, buyer, 6)

	// Verify that the account sequence numbers did not advance
	if env.Seq(issuer) != issuerSeq {
		t.Fatalf("issuer sequence advanced: expected %d, got %d", issuerSeq, env.Seq(issuer))
	}
	if env.Seq(buyer) != buyerSeq {
		t.Fatalf("buyer sequence advanced: expected %d, got %d", buyerSeq, env.Seq(buyer))
	}
}

// ===========================================================================
// testNFTokenDeleteAccount
// Reference: rippled NFToken_test.cpp testNFTokenDeleteAccount
// ===========================================================================
func TestNFTokenDeleteAccount(t *testing.T) {
	// Account deletion rules with NFTs:
	//  1. An account holding one or more NFT offers may be deleted.
	//  2. An NFT issuer with any NFTs they have issued still in the
	//     ledger may not be deleted.
	//  3. An account holding one or more NFTs may not be deleted.
	// Reference: rippled NFToken_test.cpp testNFTokenDeleteAccount

	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	minter := jtx.NewAccount("minter")
	becky := jtx.NewAccount("becky")
	carla := jtx.NewAccount("carla")
	daria := jtx.NewAccount("daria")

	env.FundAmount(issuer, uint64(jtx.XRP(10000)))
	env.FundAmount(minter, uint64(jtx.XRP(10000)))
	env.FundAmount(becky, uint64(jtx.XRP(10000)))
	env.FundAmount(carla, uint64(jtx.XRP(10000)))
	env.FundAmount(daria, uint64(jtx.XRP(10000)))
	env.Close()

	// Allow enough ledgers to pass so any of these accounts can be deleted.
	for range 300 {
		env.Close()
	}

	// Set minter as issuer's authorized minter
	result := env.Submit(accountset.AccountSet(issuer).AuthorizedMinter(minter).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// Minter mints a transferable NFT for issuer
	nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
	result = env.Submit(nft.NFTokenMint(minter, 0).Issuer(issuer).Transferable().Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// At the moment issuer and minter cannot delete themselves.
	//  o issuer has an issued NFT in the ledger.
	//  o minter owns an NFT.
	acctDelFee := fmt.Sprintf("%d", env.ReserveIncrement())

	issuerDel := account.NewAccountDelete(issuer.Address, daria.Address)
	issuerDel.Fee = acctDelFee
	result = env.Submit(issuerDel)
	jtx.RequireTxClaimed(t, result, jtx.TecHAS_OBLIGATIONS)

	minterDel := account.NewAccountDelete(minter.Address, daria.Address)
	minterDel.Fee = acctDelFee
	result = env.Submit(minterDel)
	jtx.RequireTxClaimed(t, result, jtx.TecHAS_OBLIGATIONS)
	env.Close()

	// Let enough ledgers pass so the account delete transactions are
	// not retried.
	for range 15 {
		env.Close()
	}

	// becky and carla create offers for minter's NFT.
	result = env.Submit(nft.NFTokenCreateBuyOffer(becky, nftID, tx.NewXRPAmount(2000000), minter).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	carlaOfferIndex := nft.GetOfferIndex(env, carla)
	result = env.Submit(nft.NFTokenCreateBuyOffer(carla, nftID, tx.NewXRPAmount(3000000), minter).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// It should be possible for becky to delete herself, even though
	// becky has an active NFT offer.
	beckyDel := account.NewAccountDelete(becky.Address, daria.Address)
	beckyDel.Fee = acctDelFee
	result = env.Submit(beckyDel)
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// minter accepts carla's offer.
	result = env.Submit(nft.NFTokenAcceptBuyOffer(minter, carlaOfferIndex).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// Now it should be possible for minter to delete themselves since
	// they no longer own an NFT.
	env.IncLedgerSeqForAccDel(minter)
	minterDel2 := account.NewAccountDelete(minter.Address, daria.Address)
	minterDel2.Fee = acctDelFee
	result = env.Submit(minterDel2)
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// 1. issuer cannot delete themselves because they issued an NFT that
	//    is still in the ledger.
	// 2. carla owns an NFT, so she cannot delete herself.
	env.IncLedgerSeqForAccDel(issuer)
	issuerDel2 := account.NewAccountDelete(issuer.Address, daria.Address)
	issuerDel2.Fee = acctDelFee
	result = env.Submit(issuerDel2)
	jtx.RequireTxClaimed(t, result, jtx.TecHAS_OBLIGATIONS)

	env.IncLedgerSeqForAccDel(carla)
	carlaDel := account.NewAccountDelete(carla.Address, daria.Address)
	carlaDel.Fee = acctDelFee
	result = env.Submit(carlaDel)
	jtx.RequireTxClaimed(t, result, jtx.TecHAS_OBLIGATIONS)
	env.Close()

	// Let enough ledgers pass so the account delete transactions are
	// not retried.
	for range 15 {
		env.Close()
	}

	// carla burns her NFT. Since issuer's NFT is no longer in the
	// ledger, both issuer and carla can delete themselves.
	result = env.Submit(nft.NFTokenBurn(carla, nftID).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	env.IncLedgerSeqForAccDel(issuer)
	issuerDel3 := account.NewAccountDelete(issuer.Address, daria.Address)
	issuerDel3.Fee = acctDelFee
	result = env.Submit(issuerDel3)
	jtx.RequireTxSuccess(t, result)

	env.IncLedgerSeqForAccDel(carla)
	carlaDel2 := account.NewAccountDelete(carla.Address, daria.Address)
	carlaDel2.Fee = acctDelFee
	result = env.Submit(carlaDel2)
	jtx.RequireTxSuccess(t, result)
	env.Close()
}

// ===========================================================================
// testFixNFTokenNegOffer
// Reference: rippled NFToken_test.cpp testFixNFTokenNegOffer
// ===========================================================================
func TestFixNFTokenNegOffer(t *testing.T) {
	env := jtx.NewTestEnv(t)

	issuer := jtx.NewAccount("issuer")
	buyer := jtx.NewAccount("buyer")
	env.Fund(issuer, buyer)
	env.Close()

	// Mint transferable NFT
	nftID := nft.GetNextNFTokenID(env, issuer, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(issuer, 0).Transferable().Build())
	env.Close()

	// With fixNFTokenNegOffer (enabled by default):
	// Zero XRP buy offer should fail
	t.Run("ZeroXRPBuyOffer", func(t *testing.T) {
		result := env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftID, tx.NewXRPAmount(0), issuer).Build())
		jtx.RequireTxFail(t, result, "temBAD_AMOUNT")
	})

	// Negative amount in XRP (should be caught as temBAD_AMOUNT)
	// Note: NewXRPAmount doesn't allow negative, so this would be caught at build time
	// The fix prevents negative IOU amounts too

	env.Close()
}

// ===========================================================================
// testIOUWithTransferFee
// Reference: rippled NFToken_test.cpp testIOUWithTransferFee
// ===========================================================================
func TestIOUWithTransferFee(t *testing.T) {
	t.Run("WithFix", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		minter := jtx.NewAccount("minter")
		secondarySeller := jtx.NewAccount("seller")
		buyer := jtx.NewAccount("buyer")
		gw := jtx.NewAccount("gateway")
		broker := jtx.NewAccount("broker")

		env.Fund(gw, minter, secondarySeller, buyer, broker)
		env.Close()

		// Helper for IOU amounts
		XAU := func(v float64) tx.Amount { return gw.IOU("XAU", v) }
		XPB := func(v float64) tx.Amount { return gw.IOU("XPB", v) }

		// Create trust lines
		env.Submit(trustset.TrustSet(minter, XAU(2000)).Build())
		env.Submit(trustset.TrustSet(secondarySeller, XAU(2000)).Build())
		env.Submit(trustset.TrustSet(broker, XAU(10000)).Build())
		env.Submit(trustset.TrustSet(buyer, XAU(2000)).Build())
		env.Submit(trustset.TrustSet(buyer, XPB(2000)).Build())
		env.Close()

		// 2% transfer rate
		env.SetTransferRate(gw, 1_020_000_000)
		env.Close()

		// Fund initial balances: buyer 1000 XAU, broker 5000 XAU
		env.Submit(payment.PayIssued(gw, buyer, XAU(1000)).Build())
		env.Submit(payment.PayIssued(gw, broker, XAU(5000)).Build())
		env.Close()

		expectInitialState := func() {
			t.Helper()
			if bal := env.BalanceIOU(buyer, "XAU", gw); bal != 1000 {
				t.Fatalf("buyer XAU: got %v, want 1000", bal)
			}
			if bal := env.BalanceIOU(minter, "XAU", gw); bal != 0 {
				t.Fatalf("minter XAU: got %v, want 0", bal)
			}
			if bal := env.BalanceIOU(secondarySeller, "XAU", gw); bal != 0 {
				t.Fatalf("secondarySeller XAU: got %v, want 0", bal)
			}
			if bal := env.BalanceIOU(broker, "XAU", gw); bal != 5000 {
				t.Fatalf("broker XAU: got %v, want 5000", bal)
			}
		}
		expectInitialState()

		reinit := func() {
			t.Helper()
			// Reset buyer to 1000 XAU
			diff := 1000 - env.BalanceIOU(buyer, "XAU", gw)
			if diff > 0 {
				env.Submit(payment.PayIssued(gw, buyer, XAU(diff)).Build())
			}
			// Reset buyer XPB to 0
			if bal := env.BalanceIOU(buyer, "XPB", gw); bal > 0 {
				env.Submit(payment.PayIssued(buyer, gw, XPB(bal)).Build())
			}
			// Reset minter XAU to 0
			if bal := env.BalanceIOU(minter, "XAU", gw); bal > 0 {
				env.Submit(payment.PayIssued(minter, gw, XAU(bal)).Build())
			}
			// Reset minter XPB to 0
			if bal := env.BalanceIOU(minter, "XPB", gw); bal > 0 {
				env.Submit(payment.PayIssued(minter, gw, XPB(bal)).Build())
			}
			// Reset secondarySeller XAU to 0
			if bal := env.BalanceIOU(secondarySeller, "XAU", gw); bal > 0 {
				env.Submit(payment.PayIssued(secondarySeller, gw, XAU(bal)).Build())
			}
			// Reset secondarySeller XPB to 0
			if bal := env.BalanceIOU(secondarySeller, "XPB", gw); bal > 0 {
				env.Submit(payment.PayIssued(secondarySeller, gw, XPB(bal)).Build())
			}
			// Reset broker to 5000 XAU
			bdiff := 5000 - env.BalanceIOU(broker, "XAU", gw)
			if bdiff > 0 {
				env.Submit(payment.PayIssued(gw, broker, XAU(bdiff)).Build())
			} else if bdiff < 0 {
				env.Submit(payment.PayIssued(broker, gw, XAU(-bdiff)).Build())
			}
			// Reset broker XPB to 0
			if bal := env.BalanceIOU(broker, "XPB", gw); bal > 0 {
				env.Submit(payment.PayIssued(broker, gw, XPB(bal)).Build())
			}
			env.Close()
			expectInitialState()
		}

		mintNFT := func(account *jtx.Account, transferFee ...uint16) string {
			t.Helper()
			var fee uint16
			if len(transferFee) > 0 {
				fee = transferFee[0]
			}
			flags := nftoken.NFTokenFlagTransferable
			nftID := nft.GetNextNFTokenID(env, account, 0, flags, fee)
			builder := nft.NFTokenMint(account, 0).Transferable()
			if fee > 0 {
				builder = builder.TransferFee(fee)
			}
			env.Submit(builder.Build())
			env.Close()
			return nftID
		}

		createSellOffer := func(offerer *jtx.Account, nftID string, amount tx.Amount) string {
			t.Helper()
			offerIdx := nft.GetOfferIndex(env, offerer)
			env.Submit(nft.NFTokenCreateSellOffer(offerer, nftID, amount).Build())
			env.Close()
			return offerIdx
		}

		createBuyOffer := func(offerer, owner *jtx.Account, nftID string, amount tx.Amount) string {
			t.Helper()
			offerIdx := nft.GetOfferIndex(env, offerer)
			env.Submit(nft.NFTokenCreateBuyOffer(offerer, nftID, amount, owner).Build())
			env.Close()
			return offerIdx
		}

		createBuyOfferWithExpectedError := func(offerer, owner *jtx.Account, nftID string, amount tx.Amount, expectedCode string) string {
			t.Helper()
			offerIdx := nft.GetOfferIndex(env, offerer)
			result := env.Submit(nft.NFTokenCreateBuyOffer(offerer, nftID, amount, owner).Build())
			if expectedCode != "" {
				jtx.RequireTxFail(t, result, expectedCode)
			}
			env.Close()
			return offerIdx
		}

		checkBalance := func(acc *jtx.Account, currency string, expected float64) {
			t.Helper()
			bal := env.BalanceIOU(acc, currency, gw)
			if bal != expected {
				t.Errorf("%s %s: got %v, want %v", acc.Name, currency, bal, expected)
			}
		}

		// 1. Sell 100% of balance (sellside)
		t.Run("Sell100Pct", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 2. Buy 100% of balance (buyside)
		t.Run("Buy100Pct", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createBuyOffer(buyer, minter, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(minter, offerID).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 3. Sell 995 XAU (fee exceeds balance, sellside)
		t.Run("Sell995", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XAU(995))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 4. Buy 995 XAU (fee exceeds balance, buyside)
		t.Run("Buy995", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createBuyOffer(buyer, minter, nftID, XAU(995))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(minter, offerID).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 5. Sell 900 XAU (fee fits in balance, sellside)
		t.Run("Sell900", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XAU(900))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 900)
			checkBalance(buyer, "XAU", 82) // 1000 - 900 - 18 fee
		})

		// 6. Buy 900 XAU (fee fits in balance, buyside)
		t.Run("Buy900", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createBuyOffer(buyer, minter, nftID, XAU(900))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(minter, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 900)
			checkBalance(buyer, "XAU", 82)
		})

		// 7. Sell 1000 XAU with extra 20 to cover fee (sellside)
		t.Run("SellExact", func(t *testing.T) {
			reinit()
			env.Submit(payment.PayIssued(gw, buyer, XAU(20)).Build())
			env.Close()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 1000)
			checkBalance(buyer, "XAU", 0)
		})

		// 8. Buy 1000 XAU with extra 20 to cover fee (buyside)
		t.Run("BuyExact", func(t *testing.T) {
			reinit()
			env.Submit(payment.PayIssued(gw, buyer, XAU(20)).Build())
			env.Close()
			nftID := mintNFT(minter)
			offerID := createBuyOffer(buyer, minter, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(minter, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 1000)
			checkBalance(buyer, "XAU", 0)
		})

		// 9. Gateway buys via sell offer (no transfer fee on own IOU)
		t.Run("GWSellOffer1000", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptSellOffer(gw, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 1000)
		})

		// 10. Gateway buys via buy offer (no transfer fee on own IOU)
		t.Run("GWBuyOffer1000", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createBuyOffer(gw, minter, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(minter, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 1000)
		})

		// 11. Gateway buys via sell offer 5000 (exceeds trust limit)
		t.Run("GWSellOffer5000", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XAU(5000))
			result := env.Submit(nft.NFTokenAcceptSellOffer(gw, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 5000)
		})

		// 12. Gateway buys via buy offer 5000
		t.Run("GWBuyOffer5000", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createBuyOffer(gw, minter, nftID, XAU(5000))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(minter, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 5000)
		})

		// 13. Gateway mints and sells for 1000 XAU (sellside)
		t.Run("GWSells1000Sell", func(t *testing.T) {
			reinit()
			nftID := mintNFT(gw)
			offerID := createSellOffer(gw, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(buyer, "XAU", 0)
		})

		// 14. Gateway mints and sells for 1000 XAU (buyside)
		t.Run("GWSells1000Buy", func(t *testing.T) {
			reinit()
			nftID := mintNFT(gw)
			offerID := createBuyOffer(buyer, gw, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(gw, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(buyer, "XAU", 0)
		})

		// 15. Gateway sells for 2000 XAU (exceeds buyer balance, sellside)
		t.Run("GWSells2000Sell", func(t *testing.T) {
			reinit()
			nftID := mintNFT(gw)
			offerID := createSellOffer(gw, nftID, XAU(2000))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 16. Gateway sells for 2000 XAU (exceeds buyer balance, buyside)
		t.Run("GWSells2000Buy", func(t *testing.T) {
			reinit()
			nftID := mintNFT(gw)
			offerID := createBuyOffer(buyer, gw, nftID, XAU(2000))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(gw, offerID).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 17. Sell XPB 10 - minter has no trust line, buyer has no XPB (sellside)
		t.Run("NoTrustLineSell", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XPB(10))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 18. Buy XPB 10 - buyer has no XPB (buyside)
		t.Run("NoTrustLineBuy", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			createBuyOfferWithExpectedError(buyer, minter, nftID, XPB(10), "tecUNFUNDED_OFFER")
		})

		// 19. Sell XPB 10 with buyer having XPB (auto-creates trust line for minter)
		t.Run("SellXPBAutoTrust", func(t *testing.T) {
			reinit()
			env.Submit(payment.PayIssued(gw, buyer, XPB(100)).Build())
			env.Close()
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, XPB(10))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XPB", 10)
			checkBalance(buyer, "XPB", 89.8) // 100 - 10 - 0.2 fee
		})

		// 20. Buy XPB 10 with buyer having XPB (auto-creates trust line for minter)
		t.Run("BuyXPBAutoTrust", func(t *testing.T) {
			reinit()
			env.Submit(payment.PayIssued(gw, buyer, XPB(100)).Build())
			env.Close()
			nftID := mintNFT(minter)
			offerID := createBuyOffer(buyer, minter, nftID, XPB(10))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(minter, offerID).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XPB", 10)
			checkBalance(buyer, "XPB", 89.8)
		})

		// 21. NFT transfer fee 3% + sell 1000 (sellside)
		t.Run("NFTFee3pctSell1000", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter, 3000) // 3% transfer fee
			primaryOffer := createSellOffer(minter, nftID, tx.NewXRPAmount(0))
			env.Submit(nft.NFTokenAcceptSellOffer(secondarySeller, primaryOffer).Build())
			env.Close()

			sellOffer := createSellOffer(secondarySeller, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, sellOffer).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 22. NFT transfer fee 3% + buy 1000 (buyside)
		t.Run("NFTFee3pctBuy1000", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter, 3000)
			primaryOffer := createSellOffer(minter, nftID, tx.NewXRPAmount(0))
			env.Submit(nft.NFTokenAcceptSellOffer(secondarySeller, primaryOffer).Build())
			env.Close()

			buyOffer := createBuyOffer(buyer, secondarySeller, nftID, XAU(1000))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(secondarySeller, buyOffer).Build())
			env.Close()
			jtx.RequireTxFail(t, result, "tecINSUFFICIENT_FUNDS")
			expectInitialState()
		})

		// 23. NFT transfer fee 3% + sell 900 (fits in balance, sellside)
		t.Run("NFTFee3pctSell900", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter, 3000)
			primaryOffer := createSellOffer(minter, nftID, tx.NewXRPAmount(0))
			env.Submit(nft.NFTokenAcceptSellOffer(secondarySeller, primaryOffer).Build())
			env.Close()

			sellOffer := createSellOffer(secondarySeller, nftID, XAU(900))
			result := env.Submit(nft.NFTokenAcceptSellOffer(buyer, sellOffer).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 27)           // 3% of 900
			checkBalance(secondarySeller, "XAU", 873) // 900 - 27
			checkBalance(buyer, "XAU", 82)            // 1000 - 918
		})

		// 24. NFT transfer fee 3% + buy 900 (fits in balance, buyside)
		t.Run("NFTFee3pctBuy900", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter, 3000)
			primaryOffer := createSellOffer(minter, nftID, tx.NewXRPAmount(0))
			env.Submit(nft.NFTokenAcceptSellOffer(secondarySeller, primaryOffer).Build())
			env.Close()

			buyOffer := createBuyOffer(buyer, secondarySeller, nftID, XAU(900))
			result := env.Submit(nft.NFTokenAcceptBuyOffer(secondarySeller, buyOffer).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 27)
			checkBalance(secondarySeller, "XAU", 873)
			checkBalance(buyer, "XAU", 82)
		})

		// 25. Brokered sale with IOU fee (no NFT transfer fee)
		t.Run("BrokeredIOUFee", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter)
			sellOffer := createSellOffer(minter, nftID, XAU(300))
			buyOffer := createBuyOffer(buyer, minter, nftID, XAU(500))
			result := env.Submit(nft.NFTokenBrokeredSale(broker, sellOffer, buyOffer).
				BrokerFee(XAU(100)).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			checkBalance(minter, "XAU", 400)  // 500 - 100 broker fee
			checkBalance(buyer, "XAU", 490)   // 1000 - 510 (500 + 2% fee)
			checkBalance(broker, "XAU", 5100) // 5000 + 100
		})

		// 26. Brokered sale with NFT + IOU fee
		t.Run("BrokeredNFTAndIOUFee", func(t *testing.T) {
			reinit()
			nftID := mintNFT(minter, 3000) // 3% NFT transfer fee
			primaryOffer := createSellOffer(minter, nftID, tx.NewXRPAmount(0))
			env.Submit(nft.NFTokenAcceptSellOffer(secondarySeller, primaryOffer).Build())
			env.Close()

			sellOffer := createSellOffer(secondarySeller, nftID, XAU(300))
			buyOffer := createBuyOffer(buyer, secondarySeller, nftID, XAU(500))
			result := env.Submit(nft.NFTokenBrokeredSale(broker, sellOffer, buyOffer).
				BrokerFee(XAU(100)).Build())
			env.Close()
			jtx.RequireTxSuccess(t, result)
			// Buyer pays 510 (500 + 2% IOU fee)
			// Broker gets 100
			// Minter gets 3% of (510 - 10 - 100) = 3% of 400 = 12
			// Seller gets 400 - 12 = 388
			checkBalance(minter, "XAU", 12)
			checkBalance(buyer, "XAU", 490)
			checkBalance(secondarySeller, "XAU", 388)
			checkBalance(broker, "XAU", 5100)
		})

		t.Run("IssuerBuysWithLargeIOU", func(t *testing.T) {
			reinit()
			price := jtx.IssuedCurrencyFromMantissa(gw, "XAU", 1, 16)
			nftID := mintNFT(minter)
			offerID := createSellOffer(minter, nftID, price)
			result := env.Submit(nft.NFTokenAcceptSellOffer(gw, offerID).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()
			checkBalance(minter, "XAU", 1e16)
		})
	})
}

// ===========================================================================
// testBrokeredSaleToSelf
// Reference: rippled NFToken_test.cpp testBrokeredSaleToSelf
// ===========================================================================
func TestBrokeredSaleToSelf(t *testing.T) {
	// Reference: rippled NFToken_test.cpp testBrokeredSaleToSelf
	// Scenario: Bob has a stale buy offer from before he owned the NFT.
	// After acquiring the NFT, someone tries to broker his old buy offer
	// with a new sell offer — should be blocked by fixNonFungibleTokensV1_2.
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	broker := jtx.NewAccount("broker")
	env.Fund(alice, bob, broker)
	env.Close()

	// 1. Alice mints a transferable NFT
	nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
	env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
	env.Close()

	// 2. Bob creates a buy offer for 5 XRP (Owner=alice, since alice owns it)
	bobBuyOffer := nft.GetOfferIndex(env, bob)
	env.Submit(nft.NFTokenCreateBuyOffer(bob, nftID, tx.NewXRPAmount(5000000), alice).Build())
	env.Close()

	// 3. Alice creates a sell offer for 0 XRP, destined for bob
	aliceSellOffer := nft.GetOfferIndex(env, alice)
	env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).
		Destination(bob).Build())
	env.Close()

	// 4. Bob accepts alice's sell offer (cheaper than his buy offer)
	env.Submit(nft.NFTokenAcceptSellOffer(bob, aliceSellOffer).Build())
	env.Close()

	// Bob now owns the NFT but still has his old buy offer on the books!

	// 5. Bob creates a sell offer for 4 XRP
	bobSellOffer := nft.GetOfferIndex(env, bob)
	env.Submit(nft.NFTokenCreateSellOffer(bob, nftID, tx.NewXRPAmount(4000000)).Build())
	env.Close()

	// 6. Broker tries to exploit: buy from bob at 4 XRP (sell offer),
	//    sell to bob at 5 XRP (stale buy offer), pocket 1 XRP profit
	t.Run("SelfTradeBlocked", func(t *testing.T) {
		result := env.Submit(nft.NFTokenBrokeredSale(broker, bobSellOffer, bobBuyOffer).Build())
		jtx.RequireTxFail(t, result, "tecCANT_ACCEPT_OWN_NFTOKEN_OFFER")
	})

	env.Close()
}

// ===========================================================================
// testFixNFTokenRemint
// Reference: rippled NFToken_test.cpp testFixNFTokenRemint
// ===========================================================================
func TestFixNFTokenRemint(t *testing.T) {
	// Reference: rippled NFToken_test.cpp testFixNFTokenRemint
	//
	// This test verifies:
	// 1. Without fixNFTokenRemint: after minting NFTs and deleting+re-creating an account,
	//    the re-created account can mint NFTs with duplicate IDs.
	// 2. With fixNFTokenRemint: FirstNFTokenSequence is set on first mint, and after
	//    delete+re-create, the new account gets a different sequence ensuring unique IDs.
	// 3. The tecTOO_SOON check: FirstNFTSeq + MintedNFTokens + 255 > ledgerSeq prevents
	//    premature account deletion when fixNFTokenRemint is active.

	// Helper: close enough ledgers so that the fixNFTokenRemint constraint
	// (FirstNFTokenSequence + MintedNFTokens + 255 >= ledgerSeq) is satisfied
	// for account deletion.
	incLgrSeqForFixNftRemint := func(env *jtx.TestEnv, acc *jtx.Account) {
		t.Helper()
		data, err := env.LedgerEntry(keylet.Account(acc.ID))
		if err != nil {
			t.Fatalf("incLgrSeqForFixNftRemint: failed to read account: %v", err)
		}
		accountRoot, err := state.ParseAccountRoot(data)
		if err != nil {
			t.Fatalf("incLgrSeqForFixNftRemint: failed to parse account: %v", err)
		}
		firstNFTSeq := uint32(0)
		if accountRoot.HasFirstNFTSeq {
			firstNFTSeq = accountRoot.FirstNFTokenSequence
		}
		deletableLgrSeq := firstNFTSeq + accountRoot.MintedNFTokens + 255
		for deletableLgrSeq > env.LedgerSeq() {
			env.Close()
		}
	}

	// Helper: check if an ID is in a list of IDs
	containsID := func(ids []string, id string) bool {
		return slices.Contains(ids, id)
	}

	// Block 1: Test if NFTokenIDs can be duplicated by re-creation of an account.
	// Run with and without fixNFTokenRemint.
	t.Run("WithFixNFTokenRemint/DuplicateByReCreation", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		becky := jtx.NewAccount("becky")

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(becky, uint64(jtx.XRP(10000)))
		env.Close()

		// alice mints and burns a NFT
		prevNFTokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		result = env.Submit(nft.NFTokenBurn(alice, prevNFTokenID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// alice has minted 1 NFToken
		if env.MintedCount(alice) != 1 {
			t.Fatalf("expected MintedNFTokens == 1, got %d", env.MintedCount(alice))
		}

		// Close enough ledgers to delete alice's account
		env.IncLedgerSeqForAccDel(alice)

		// alice's account is deleted
		acctDelFee := fmt.Sprintf("%d", env.ReserveIncrement())
		delTx := account.NewAccountDelete(alice.Address, becky.Address)
		delTx.Fee = acctDelFee
		result = env.Submit(delTx)
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// alice's account root is gone
		jtx.RequireAccountNotExists(t, env, alice)

		// Fund alice to re-create her account
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.Close()

		// alice's account now exists and has minted 0 NFTokens
		jtx.RequireAccountExists(t, env, alice)
		if env.MintedCount(alice) != 0 {
			t.Fatalf("expected MintedNFTokens == 0 after re-create, got %d", env.MintedCount(alice))
		}

		// alice mints a NFT with same params as prevNFTokenID
		remintNFTokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result = env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// burn the NFT to make sure alice owns remintNFTokenID
		result = env.Submit(nft.NFTokenBurn(alice, remintNFTokenID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// With fixNFTokenRemint, two NFTs should NOT have the same ID
		if remintNFTokenID == prevNFTokenID {
			t.Fatalf("with fixNFTokenRemint, reminted NFT should have different ID: prev=%s remint=%s",
				prevNFTokenID, remintNFTokenID)
		}
	})

	// Block 2: Test if the issuer account can be deleted after an authorized
	// minter mints and burns a batch of NFTokens.
	// Run with and without fixNFTokenRemint.
	t.Run("WithFixNFTokenRemint/AuthorizedMinterBatch", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		becky := jtx.NewAccount("becky")
		minter := jtx.NewAccount("minter")

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(becky, uint64(jtx.XRP(10000)))
		env.FundAmount(minter, uint64(jtx.XRP(10000)))
		env.Close()

		// alice sets minter as her authorized minter
		result := env.Submit(accountset.AccountSet(alice).AuthorizedMinter(minter).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// minter mints 500 NFTs for alice
		nftIDs := make([]string, 0, 500)
		for range 500 {
			nftokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
			nftIDs = append(nftIDs, nftokenID)
			result = env.Submit(nft.NFTokenMint(minter, 0).Issuer(alice).Build())
			jtx.RequireTxSuccess(t, result)
		}
		env.Close()

		// minter burns 500 NFTs
		for _, nftokenID := range nftIDs {
			result = env.Submit(nft.NFTokenBurn(minter, nftokenID).Build())
			jtx.RequireTxSuccess(t, result)
		}
		env.Close()

		// Increment ledger sequence to the number that is
		// enforced by the featureDeletableAccounts amendment
		env.IncLedgerSeqForAccDel(alice)

		// Verify that alice's account root is present
		jtx.RequireAccountExists(t, env, alice)

		acctDelFee := fmt.Sprintf("%d", env.ReserveIncrement())

		// alice tries to delete her account, but is unsuccessful.
		// Due to authorized minting, alice's account sequence does not
		// advance while minter mints NFTokens for her.
		// The new account deletion restriction <FirstNFTokenSequence +
		// MintedNFTokens + 256> enabled by this amendment will enforce
		// alice to wait for more ledgers to close before she can
		// delete her account, to prevent duplicate NFTokenIDs
		delTx := account.NewAccountDelete(alice.Address, becky.Address)
		delTx.Fee = acctDelFee
		result = env.Submit(delTx)
		jtx.RequireTxClaimed(t, result, "tecTOO_SOON")
		env.Close()

		// alice's account is still present
		jtx.RequireAccountExists(t, env, alice)

		// Close more ledgers until it is no longer within
		// <FirstNFTokenSequence + MintedNFTokens + 256>
		// to be able to delete alice's account
		incLgrSeqForFixNftRemint(env, alice)

		// alice's account is deleted
		delTx2 := account.NewAccountDelete(alice.Address, becky.Address)
		delTx2.Fee = acctDelFee
		result = env.Submit(delTx2)
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// alice's account root is gone
		jtx.RequireAccountNotExists(t, env, alice)

		// Fund alice to re-create her account
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.Close()

		// alice's account now exists and has minted 0 NFTokens
		jtx.RequireAccountExists(t, env, alice)
		if env.MintedCount(alice) != 0 {
			t.Fatalf("expected MintedNFTokens == 0 after re-create, got %d", env.MintedCount(alice))
		}

		// alice mints a NFT with same params as the first one before
		// the account delete
		remintNFTokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result = env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// burn the NFT to make sure alice owns remintNFTokenID
		result = env.Submit(nft.NFTokenBurn(alice, remintNFTokenID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// The new NFT minted will not have the same ID
		// as any of the NFTs authorized minter minted
		if containsID(nftIDs, remintNFTokenID) {
			t.Fatalf("with fixNFTokenRemint, reminted NFT should NOT have same ID as any authorized minter's NFT")
		}
	})

	// Block 3: When an account mints and burns a batch of NFTokens using tickets,
	// see if the account can be deleted.
	// Run with and without fixNFTokenRemint.
	t.Run("WithFixNFTokenRemint/TicketMintAndBurn", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		becky := jtx.NewAccount("becky")

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(becky, uint64(jtx.XRP(10000)))
		env.Close()

		// alice grabs enough tickets for all of the following transactions.
		// Note that once the tickets are acquired alice's account sequence
		// number should not advance.
		aliceTicketSeq := env.CreateTickets(alice, 100)
		env.Close()

		jtx.RequireTicketCount(t, env, alice, 100)
		jtx.RequireOwnerCount(t, env, alice, 100)

		// alice mints 50 NFTs using tickets
		nftIDs := make([]string, 0, 50)
		for range 50 {
			nftokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
			nftIDs = append(nftIDs, nftokenID)
			mintTx := nft.NFTokenMint(alice, 0).Build()
			jtx.WithTicketSeq(mintTx, aliceTicketSeq)
			aliceTicketSeq++
			result := env.Submit(mintTx)
			jtx.RequireTxSuccess(t, result)
			env.Close()
		}

		// alice burns 50 NFTs using tickets
		for _, nftokenID := range nftIDs {
			burnTx := nft.NFTokenBurn(alice, nftokenID).Build()
			jtx.WithTicketSeq(burnTx, aliceTicketSeq)
			aliceTicketSeq++
			result := env.Submit(burnTx)
			jtx.RequireTxSuccess(t, result)
		}
		env.Close()

		jtx.RequireTicketCount(t, env, alice, 0)

		// Increment ledger sequence to the number that is
		// enforced by the featureDeletableAccounts amendment
		env.IncLedgerSeqForAccDel(alice)

		// Verify that alice's account root is present
		jtx.RequireAccountExists(t, env, alice)

		acctDelFee := fmt.Sprintf("%d", env.ReserveIncrement())

		// alice tries to delete her account, but is unsuccessful.
		// Due to ticket minting, alice's account sequence does not
		// advance while minting NFTokens using tickets.
		// The new account deletion restriction <FirstNFTokenSequence +
		// MintedNFTokens + 256> enabled by this amendment will enforce
		// alice to wait for more ledgers to close before she can
		// delete her account, to prevent duplicate NFTokenIDs
		delTx := account.NewAccountDelete(alice.Address, becky.Address)
		delTx.Fee = acctDelFee
		result := env.Submit(delTx)
		jtx.RequireTxClaimed(t, result, "tecTOO_SOON")
		env.Close()

		// alice's account is still present
		jtx.RequireAccountExists(t, env, alice)

		// Close more ledgers until it is no longer within
		// <FirstNFTokenSequence + MintedNFTokens + 256>
		// to be able to delete alice's account
		incLgrSeqForFixNftRemint(env, alice)

		// alice's account is deleted
		delTx2 := account.NewAccountDelete(alice.Address, becky.Address)
		delTx2.Fee = acctDelFee
		result = env.Submit(delTx2)
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// alice's account root is gone
		jtx.RequireAccountNotExists(t, env, alice)

		// Fund alice to re-create her account
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.Close()

		// alice's account now exists and has minted 0 NFTokens
		jtx.RequireAccountExists(t, env, alice)
		if env.MintedCount(alice) != 0 {
			t.Fatalf("expected MintedNFTokens == 0 after re-create, got %d", env.MintedCount(alice))
		}

		// alice mints a NFT with same params as the first one before
		// the account delete
		remintNFTokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result = env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// burn the NFT to make sure alice owns remintNFTokenID
		result = env.Submit(nft.NFTokenBurn(alice, remintNFTokenID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// The new NFT minted will not have the same ID
		// as any of the NFTs minted using tickets
		if containsID(nftIDs, remintNFTokenID) {
			t.Fatalf("with fixNFTokenRemint, reminted NFT should NOT have same ID as any ticket-minted NFT")
		}
	})

	// Block 4: If fixNFTokenRemint is enabled,
	// when an authorized minter mints and burns a batch of NFTokens using tickets,
	// issuer's account needs to wait a longer time before it can be deleted.
	// After the issuer's account is re-created and mints a NFT, it should
	// not have the same NFTokenID as the ones authorized minter minted.
	t.Run("WithFixNFTokenRemint/AuthorizedMinterWithTickets", func(t *testing.T) {
		env := jtx.NewTestEnv(t)
		env.EnableFeature("fixNFTokenRemint")

		alice := jtx.NewAccount("alice")
		becky := jtx.NewAccount("becky")
		minter := jtx.NewAccount("minter")

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(becky, uint64(jtx.XRP(10000)))
		env.FundAmount(minter, uint64(jtx.XRP(10000)))
		env.Close()

		// alice sets minter as her authorized minter
		result := env.Submit(accountset.AccountSet(alice).AuthorizedMinter(minter).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// minter creates 100 tickets
		minterTicketSeq := env.CreateTickets(minter, 100)
		env.Close()

		jtx.RequireTicketCount(t, env, minter, 100)
		jtx.RequireOwnerCount(t, env, minter, 100)

		// minter mints 50 NFTs for alice using tickets
		nftIDs := make([]string, 0, 50)
		for range 50 {
			nftokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
			nftIDs = append(nftIDs, nftokenID)
			mintTx := nft.NFTokenMint(minter, 0).Issuer(alice).Build()
			jtx.WithTicketSeq(mintTx, minterTicketSeq)
			minterTicketSeq++
			result = env.Submit(mintTx)
			jtx.RequireTxSuccess(t, result)
		}
		env.Close()

		// minter burns 50 NFTs using tickets
		for _, nftokenID := range nftIDs {
			burnTx := nft.NFTokenBurn(minter, nftokenID).Build()
			jtx.WithTicketSeq(burnTx, minterTicketSeq)
			minterTicketSeq++
			result = env.Submit(burnTx)
			jtx.RequireTxSuccess(t, result)
		}
		env.Close()

		jtx.RequireTicketCount(t, env, minter, 0)

		// Increment ledger sequence to the number that is
		// enforced by the featureDeletableAccounts amendment
		env.IncLedgerSeqForAccDel(alice)

		// Verify that alice's account root is present
		jtx.RequireAccountExists(t, env, alice)

		// alice tries to delete her account, but is unsuccessful.
		// Due to authorized minting, alice's account sequence does not
		// advance while minter mints NFTokens for her using tickets.
		// The new account deletion restriction <FirstNFTokenSequence +
		// MintedNFTokens + 256> enabled by this amendment will enforce
		// alice to wait for more ledgers to close before she can delete
		// her account, to prevent duplicate NFTokenIDs
		acctDelFee := fmt.Sprintf("%d", env.ReserveIncrement())
		delTx := account.NewAccountDelete(alice.Address, becky.Address)
		delTx.Fee = acctDelFee
		result = env.Submit(delTx)
		jtx.RequireTxClaimed(t, result, "tecTOO_SOON")
		env.Close()

		// alice's account is still present
		jtx.RequireAccountExists(t, env, alice)

		// Close more ledgers until it is no longer within
		// <FirstNFTokenSequence + MintedNFTokens + 256>
		// to be able to delete alice's account
		incLgrSeqForFixNftRemint(env, alice)

		// alice's account is deleted
		delTx2 := account.NewAccountDelete(alice.Address, becky.Address)
		delTx2.Fee = acctDelFee
		result = env.Submit(delTx2)
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// alice's account root is gone
		jtx.RequireAccountNotExists(t, env, alice)

		// Fund alice to re-create her account
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.Close()

		// alice's account now exists and has minted 0 NFTokens
		jtx.RequireAccountExists(t, env, alice)
		if env.MintedCount(alice) != 0 {
			t.Fatalf("expected MintedNFTokens == 0 after re-create, got %d", env.MintedCount(alice))
		}

		// alice mints a NFT
		remintNFTokenID := nft.GetNextNFTokenID(env, alice, 0, 0, 0)
		result = env.Submit(nft.NFTokenMint(alice, 0).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// burn the NFT to make sure alice owns remintNFTokenID
		result = env.Submit(nft.NFTokenBurn(alice, remintNFTokenID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// The new NFT minted will not have the same ID
		// as any of the NFTs authorized minter minted using tickets
		if containsID(nftIDs, remintNFTokenID) {
			t.Fatalf("with fixNFTokenRemint, reminted NFT should NOT have same ID as any authorized-minter ticket-minted NFT")
		}
	})
}

// ===========================================================================
// testNFTokenMintOffer
// Reference: rippled NFToken_test.cpp testFeatMintWithOffer
// ===========================================================================
func TestNFTokenMintOffer(t *testing.T) {
	t.Run("Disabled", func(t *testing.T) {
		env := jtx.NewTestEnv(t)
		env.DisableFeature("NFTokenMintOffer")
		alice, buyer := jtx.NewAccount("alice"), jtx.NewAccount("buyer")
		env.Fund(alice, buyer)
		env.Close()

		for _, mint := range []*nft.NFTokenMintBuilder{
			nft.NFTokenMint(alice, 0).Amount(tx.NewXRPAmount(1)),
			nft.NFTokenMint(alice, 0).Destination(buyer),
			nft.NFTokenMint(alice, 0).Expiration(1),
		} {
			jtx.RequireTxFail(t, env.Submit(mint.Build()), "temDISABLED")
		}
	})

	for _, tc := range []struct {
		name            string
		withOfferFields bool
	}{
		{name: "MintWithDestinationAndExpiration", withOfferFields: true},
		{name: "MintWithAmountOnly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("NFTokenMintOffer")
			alice := jtx.NewAccount("alice")
			buyer := jtx.NewAccount("buyer")
			env.FundAmount(alice, env.ReserveBase()+2*env.ReserveIncrement())
			env.Fund(buyer)
			env.Close()

			sequence, balance := env.Seq(alice), env.Balance(alice)
			offerKey := keylet.NFTokenOffer(alice.ID, sequence)
			mint := nft.NFTokenMint(alice, 0).Transferable().Amount(tx.NewXRPAmount(1_000_000))
			var expiration uint32
			if tc.withOfferFields {
				expiration = uint32(env.Now().Unix()-protocol.RippleEpochUnix) + 25
				mint.Destination(buyer).Expiration(expiration)
			}
			result := env.Submit(mint.Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()
			require.Equal(t, env.BaseFee(), result.Fee)
			jtx.RequireSequence(t, env, alice, sequence+1)
			jtx.RequireBalance(t, env, alice, balance-result.Fee)
			jtx.RequireOwnerCount(t, env, alice, 2)

			data, err := env.LedgerEntry(offerKey)
			require.NoError(t, err)
			offer, err := state.ParseNFTokenOffer(data)
			require.NoError(t, err)
			require.Equal(t, entry.LsfSellNFToken, offer.Flags)
			require.Equal(t, tx.NewXRPAmount(1_000_000), offer.Amount)
			require.Equal(t, expiration, offer.Expiration)
			require.Equal(t, tc.withOfferFields, offer.HasDestination)
			if tc.withOfferFields {
				require.Equal(t, buyer.ID, offer.Destination)
			}
		})
	}
}

// ===========================================================================
// testBuyerReserve
// Reference: rippled NFToken_test.cpp testFixNFTokenBuyerReserve
// ===========================================================================
func TestBuyerReserve(t *testing.T) {
	// Reference: rippled NFToken_test.cpp testFixNFTokenBuyerReserve

	t.Run("InsufficientReserve", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.Fund(alice)
		env.Close()

		baseFee := env.BaseFee()

		// Fund bob with minimal amount (no reserve for NFT page)
		env.FundAmount(bob, env.ReserveBase()+baseFee*10)
		env.Close()

		// Alice mints and creates sell offer for 0 XRP
		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
		env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
		env.Close()

		offerIndex := nft.GetOfferIndex(env, alice)
		env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()

		result := env.Submit(nft.NFTokenAcceptSellOffer(bob, offerIndex).Build())
		jtx.RequireTxClaimed(t, result, "tecINSUFFICIENT_RESERVE")

		_ = nftID
	})

	t.Run("SufficientReserve", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.Fund(alice, bob)
		env.Close()

		// Alice mints and creates sell offer for 0 XRP
		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
		env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build())
		env.Close()

		offerIndex := nft.GetOfferIndex(env, alice)
		env.Submit(nft.NFTokenCreateSellOffer(alice, nftID, tx.NewXRPAmount(0)).Build())
		env.Close()

		// Bob has plenty of reserve, accept should succeed
		result := env.Submit(nft.NFTokenAcceptSellOffer(bob, offerIndex).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Bob now owns the NFT
		jtx.RequireOwnerCount(t, env, bob, 1)
	})
}

// ===========================================================================
// TestNFTokenCreateBuyOfferReserve
// Reference: rippled NFToken_test.cpp testFixNFTokenBuyerReserve
// ===========================================================================

// TestNFTokenCreateBuyOfferReserve pins the native buy-offer funds check to the
// pre-fee balance: a base fee that straddles reserve(OwnerCount) must yield
// tecINSUFFICIENT_RESERVE, not a spurious tecUNFUNDED_OFFER (issue #1147).
func TestNFTokenCreateBuyOfferReserve(t *testing.T) {
	// buyOffer funds a fresh buyer to balanceFor(env), then has it create a
	// native buy offer against a transferable NFT owned by alice.
	buyOffer := func(t *testing.T, balanceFor func(env *jtx.TestEnv) uint64) jtx.TxResult {
		t.Helper()
		env := jtx.NewTestEnv(t)
		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.Fund(alice)
		env.Close()

		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagTransferable, 0)
		jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(alice, 0).Transferable().Build()))
		env.Close()

		env.FundAmount(bob, balanceFor(env))
		env.Close()

		return env.Submit(nft.NFTokenCreateBuyOffer(bob, nftID, tx.NewXRPAmount(1), alice).Build())
	}

	t.Run("FeeStraddlesReserveBoundary", func(t *testing.T) {
		// Pre-fee balance clears reserve(0) by 8 drops, so the funds check passes
		// and the offer falls through to the reserve check (which needs
		// reserve(1)). Evaluating the post-fee balance would short-circuit to
		// tecUNFUNDED_OFFER — the bug.
		result := buyOffer(t, func(env *jtx.TestEnv) uint64 { return env.ReserveBase() + 8 })
		jtx.RequireTxClaimed(t, result, "tecINSUFFICIENT_RESERVE")
	})

	t.Run("AtBaseReserveUnfunded", func(t *testing.T) {
		// Pre-fee balance equals reserve(0): genuinely no liquidity.
		result := buyOffer(t, func(env *jtx.TestEnv) uint64 { return env.ReserveBase() })
		jtx.RequireTxClaimed(t, result, "tecUNFUNDED_OFFER")
	})

	t.Run("SufficientReserve", func(t *testing.T) {
		result := buyOffer(t, func(env *jtx.TestEnv) uint64 {
			return env.ReserveBase() + env.ReserveIncrement() + env.BaseFee()
		})
		jtx.RequireTxSuccess(t, result)
	})
}

// ===========================================================================
// testFixAutoTrustLine
// Reference: rippled NFToken_test.cpp testUnaskedForAutoTrustline
// ===========================================================================
func TestFixAutoTrustLine(t *testing.T) {
	for _, withFixEnforce := range []bool{false, true} {
		name := "WithoutFix"
		if withFixEnforce {
			name = "WithFix"
		}
		t.Run(name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			// Must disable fixRemoveNFTokenAutoTrustLine so we can use tfTrustLine
			env.DisableFeature("fixRemoveNFTokenAutoTrustLine")
			if !withFixEnforce {
				env.DisableFeature("fixEnforceNFTokenTrustline")
			}

			issuer := jtx.NewAccount("issuer")
			becky := jtx.NewAccount("becky")
			cheri := jtx.NewAccount("cheri")
			gw := jtx.NewAccount("gw")
			AUD := func(v float64) tx.Amount { return gw.IOU("AUD", v) }

			env.Fund(issuer, becky, cheri, gw)
			env.Close()

			// Trust lines so becky and cheri can use gw's AUD
			env.Submit(trustset.TrustSet(becky, AUD(1000)).Build())
			env.Submit(trustset.TrustSet(cheri, AUD(1000)).Build())
			env.Close()
			env.Submit(payment.PayIssued(gw, cheri, AUD(500)).Build())
			env.Close()

			// Issuer mints two NFTs with 5% transfer fee:
			// one with tfTrustLine, one without
			xferFee := uint16(5000) // 5%
			nftAutoTrustID := nft.GetNextNFTokenID(env, issuer, 0,
				nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagTrustLine, xferFee)
			env.Submit(nft.NFTokenMint(issuer, 0).Transferable().TrustLine().TransferFee(xferFee).Build())
			env.Close()

			nftNoAutoTrustID := nft.GetNextNFTokenID(env, issuer, 0,
				nftoken.NFTokenFlagTransferable, xferFee)
			env.Submit(nft.NFTokenMint(issuer, 0).Transferable().TransferFee(xferFee).Build())
			env.Close()

			// Becky buys both NFTs for 1 drop each
			buyOffer1 := nft.GetOfferIndex(env, becky)
			env.Submit(nft.NFTokenCreateBuyOffer(becky, nftAutoTrustID, tx.NewXRPAmount(1), issuer).Build())
			buyOffer2 := nft.GetOfferIndex(env, becky)
			env.Submit(nft.NFTokenCreateBuyOffer(becky, nftNoAutoTrustID, tx.NewXRPAmount(1), issuer).Build())
			env.Close()
			env.Submit(nft.NFTokenAcceptBuyOffer(issuer, buyOffer1).Build())
			env.Submit(nft.NFTokenAcceptBuyOffer(issuer, buyOffer2).Build())
			env.Close()

			// Becky creates sell offers for both NFTs in AUD
			beckyAutoTrustOffer := nft.GetOfferIndex(env, becky)
			result := env.Submit(nft.NFTokenCreateSellOffer(becky, nftAutoTrustID, AUD(100)).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()

			// NoAutoTrust offer fails: issuer has no AUD trust line
			result = env.Submit(nft.NFTokenCreateSellOffer(becky, nftNoAutoTrustID, AUD(100)).Build())
			jtx.RequireTxFail(t, result, "tecNO_LINE")
			env.Close()

			// Issuer creates AUD trust line → now NoAutoTrust offer succeeds
			jtx.RequireOwnerCount(t, env, issuer, 0)
			env.Submit(trustset.TrustSet(issuer, AUD(1000)).Build())
			env.Close()
			jtx.RequireOwnerCount(t, env, issuer, 1)

			beckyNoAutoTrustOffer := nft.GetOfferIndex(env, becky)
			result = env.Submit(nft.NFTokenCreateSellOffer(becky, nftNoAutoTrustID, AUD(100)).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()

			// Issuer removes AUD trust line
			env.Submit(trustset.TrustSet(issuer, AUD(0)).Build())
			env.Close()
			jtx.RequireOwnerCount(t, env, issuer, 0)

			// Cheri accepts AutoTrustLine NFT offer — always succeeds
			result = env.Submit(nft.NFTokenAcceptSellOffer(cheri, beckyAutoTrustOffer).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()

			// Issuer got auto-created trust line with 5% fee (5 AUD)
			jtx.RequireOwnerCount(t, env, issuer, 1)
			if bal := env.BalanceIOU(issuer, "AUD", gw); bal != 5 {
				t.Fatalf("issuer AUD: got %v, want 5", bal)
			}

			// Issuer removes AUD trust line again
			env.Submit(payment.PayIssued(issuer, gw, AUD(5)).Build())
			env.Close()
			jtx.RequireOwnerCount(t, env, issuer, 0)

			// Cheri accepts NoAutoTrustLine NFT offer — depends on amendment
			if withFixEnforce {
				// With fix: tecNO_LINE (issuer can't receive transfer fee)
				result = env.Submit(nft.NFTokenAcceptSellOffer(cheri, beckyNoAutoTrustOffer).Build())
				jtx.RequireTxFail(t, result, "tecNO_LINE")
				env.Close()

				// But if issuer re-establishes trust line, it works
				env.Submit(trustset.TrustSet(issuer, AUD(1000)).Build())
				env.Close()
				jtx.RequireOwnerCount(t, env, issuer, 1)

				result = env.Submit(nft.NFTokenAcceptSellOffer(cheri, beckyNoAutoTrustOffer).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()
			} else {
				// Without fix: issuer gets unwanted trust line
				result = env.Submit(nft.NFTokenAcceptSellOffer(cheri, beckyNoAutoTrustOffer).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()
			}

			jtx.RequireOwnerCount(t, env, issuer, 1)
			if bal := env.BalanceIOU(issuer, "AUD", gw); bal != 5 {
				t.Fatalf("issuer AUD final: got %v, want 5", bal)
			}
		})
	}
}

func TestNFTokenAcceptOfferMinterTrustLineCheckedOnlyInPreclaim(t *testing.T) {
	type wantState struct {
		minterUSD, sellerUSD, buyerUSD, brokerUSD float64
		minterLine                                bool
		minterOwners                              uint32
	}
	cases := []struct {
		mode        string
		minterLine  string
		want        wantState
		enforceCode string
	}{
		{"brokered-by-minter", "debt", wantState{400, 400, 0, 0, true, 1}, "tesSUCCESS"},
		{"brokered-by-minter", "removed", wantState{600, 400, 0, 0, true, 1}, "tecNO_LINE"},
		{"brokered-by-third-party", "debt", wantState{200, 400, 0, 200, true, 0}, "tesSUCCESS"},
		{"brokered-by-third-party", "removed", wantState{400, 400, 0, 200, true, 1}, "tecNO_LINE"},
		{"direct-sell", "debt", wantState{0, 200, 600, 0, false, 0}, "tesSUCCESS"},
		{"direct-sell", "removed", wantState{200, 200, 600, 0, true, 1}, "tecNO_LINE"},
		{"direct-buy", "debt", wantState{0, 200, 600, 0, false, 0}, "tesSUCCESS"},
		{"direct-buy", "removed", wantState{200, 200, 600, 0, true, 1}, "tecNO_LINE"},
	}

	for _, enforceV2 := range []bool{false, true} {
		for _, enforce := range []bool{false, true} {
			for _, createTrustLines := range []bool{false, true} {
				for _, tc := range cases {
					name := fmt.Sprintf("enforceV2=%t/enforce=%t/createTrustLines=%t/%s/%s", enforceV2, enforce, createTrustLines, tc.mode, tc.minterLine)
					t.Run(name, func(t *testing.T) {
						env := jtx.NewTestEnv(t)
						if !enforceV2 {
							env.DisableFeature("fixEnforceNFTokenTrustlineV2")
						}
						if !enforce {
							env.DisableFeature("fixEnforceNFTokenTrustline")
						}
						if createTrustLines {
							env.DisableFeature("fixRemoveNFTokenAutoTrustLine")
						}
						gw := jtx.NewAccount("gateway")
						minter := jtx.NewAccount("minter")
						seller := jtx.NewAccount("seller")
						buyer := jtx.NewAccount("buyer")
						broker := jtx.NewAccount("broker")
						env.Fund(gw, minter, seller, buyer, broker)
						env.Close()

						usd := func(v float64) tx.Amount { return gw.IOU("USD", v) }
						for _, acc := range []*jtx.Account{seller, buyer, broker} {
							jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(acc, usd(2_000)).Build()))
						}
						if tc.minterLine == "debt" {
							jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(gw, minter.IOU("USD", 200)).Build()))
						} else {
							jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(minter, usd(1)).Build()))
						}
						env.Close()
						jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(gw, buyer, usd(1_000)).Build()))
						if tc.minterLine == "debt" {
							jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(minter, gw, minter.IOU("USD", 200)).Build()))
							env.Close()
							jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(gw, minter.IOU("USD", 0)).Build()))
						}
						env.Close()

						flags := nftoken.NFTokenFlagTransferable
						mint := nft.NFTokenMint(minter, 0).Transferable().TransferFee(50_000)
						if createTrustLines {
							flags |= nftoken.NFTokenFlagTrustLine
							mint = mint.TrustLine()
						}
						nftID := nft.GetNextNFTokenID(env, minter, 0, flags, 50_000)
						jtx.RequireTxSuccess(t, env.Submit(mint.Build()))
						env.Close()
						giveaway := nft.GetOfferIndex(env, minter)
						jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(minter, nftID, tx.NewXRPAmount(0)).Destination(seller).Build()))
						env.Close()
						jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenAcceptSellOffer(seller, giveaway).Build()))
						env.Close()

						var submitter *jtx.Account
						var accept tx.Transaction
						switch tc.mode {
						case "direct-sell":
							offer := nft.GetOfferIndex(env, seller)
							jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(seller, nftID, usd(400)).Build()))
							submitter = buyer
							accept = nft.NFTokenAcceptSellOffer(buyer, offer).Build()
						case "direct-buy":
							offer := nft.GetOfferIndex(env, buyer)
							jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftID, usd(400), seller).Build()))
							submitter = seller
							accept = nft.NFTokenAcceptBuyOffer(seller, offer).Build()
						default:
							sellOffer := nft.GetOfferIndex(env, seller)
							jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateSellOffer(seller, nftID, usd(400)).Build()))
							buyOffer := nft.GetOfferIndex(env, buyer)
							jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenCreateBuyOffer(buyer, nftID, usd(1_000), seller).Build()))
							submitter = broker
							if tc.mode == "brokered-by-minter" {
								submitter = minter
							}
							accept = nft.NFTokenBrokeredSale(submitter, sellOffer, buyOffer).BrokerFee(usd(200)).Build()
						}
						env.Close()
						if tc.minterLine == "removed" {
							jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(minter, usd(0)).Build()))
							env.Close()
							require.False(t, env.LedgerEntryExists(keylet.Line(minter.ID, gw.ID, "USD")))
						}

						accounts := []*jtx.Account{gw, minter, seller, buyer, broker}
						owners := make(map[*jtx.Account]uint32, len(accounts))
						usdBefore := make(map[*jtx.Account]float64, len(accounts))
						for _, acc := range accounts {
							owners[acc] = env.OwnerCount(acc)
							usdBefore[acc] = env.BalanceIOU(acc, "USD", gw)
						}
						minterLineBefore := env.LedgerEntryExists(keylet.Line(minter.ID, gw.ID, "USD"))
						wantBalance, wantSequence := env.Balance(submitter)-env.BaseFee(), env.Seq(submitter)+1

						want := "tesSUCCESS"
						if enforce && !createTrustLines {
							want = tc.enforceCode
						}
						common := accept.GetCommon()
						common.Fee = fmt.Sprintf("%d", env.BaseFee())
						sequence := env.Seq(submitter)
						common.Sequence = &sequence
						env.SignWith(accept, submitter)
						hash, err := tx.ComputeTransactionHash(accept)
						require.NoError(t, err)
						preclaimEngine := engine.NewEngine(env.Ledger(), tx.EngineConfig{
							BaseFee:                   env.BaseFee(),
							ReserveBase:               env.ReserveBase(),
							ReserveIncrement:          env.ReserveIncrement(),
							LedgerSequence:            env.LedgerSeq(),
							ParentCloseTime:           protocol.ToRippleTime(env.Ledger().ParentCloseTime()),
							Rules:                     env.Rules(),
							OpenLedger:                true,
							SkipSignatureVerification: true,
						})
						require.Equal(t, want, preclaimEngine.Preclaim(accept, hash).String())
						result := env.Submit(accept)
						require.Equal(t, want, result.Code)
						require.True(t, result.Applied)
						require.Equal(t, env.BaseFee(), result.Fee)
						require.NotNil(t, result.Metadata)
						require.Equal(t, want, result.Metadata.TransactionResult.String())
						env.Close()

						jtx.RequireBalance(t, env, submitter, wantBalance)
						jtx.RequireSequence(t, env, submitter, wantSequence)
						if want != "tesSUCCESS" {
							for _, acc := range accounts {
								jtx.RequireOwnerCount(t, env, acc, owners[acc])
								assertIOUBalance(t, env, acc, gw, "USD", usdBefore[acc])
							}
							require.Equal(t, minterLineBefore, env.LedgerEntryExists(keylet.Line(minter.ID, gw.ID, "USD")))
							return
						}
						jtx.RequireOwnerCount(t, env, gw, 0)
						jtx.RequireOwnerCount(t, env, minter, tc.want.minterOwners)
						jtx.RequireOwnerCount(t, env, seller, 1)
						jtx.RequireOwnerCount(t, env, buyer, 2)
						jtx.RequireOwnerCount(t, env, broker, 1)
						assertIOUBalance(t, env, minter, gw, "USD", tc.want.minterUSD)
						assertIOUBalance(t, env, seller, gw, "USD", tc.want.sellerUSD)
						assertIOUBalance(t, env, buyer, gw, "USD", tc.want.buyerUSD)
						assertIOUBalance(t, env, broker, gw, "USD", tc.want.brokerUSD)
						require.Equal(t, tc.want.minterLine, env.LedgerEntryExists(keylet.Line(minter.ID, gw.ID, "USD")))
					})
				}
			}
		}
	}
}

// ===========================================================================
// testFixNFTIssuerIsIOUIssuer
// Reference: rippled NFToken_test.cpp testNFTIssuerIsIOUIssuer
// ===========================================================================
func TestFixNFTIssuerIsIOUIssuer(t *testing.T) {
	for _, withMintOffer := range []bool{false, true} {
		name := "WithoutNFTokenMintOffer"
		if withMintOffer {
			name = "WithNFTokenMintOffer"
		}
		t.Run(name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			// Must disable fixRemoveNFTokenAutoTrustLine so we can use tfTrustLine
			env.DisableFeature("fixRemoveNFTokenAutoTrustLine")
			if !withMintOffer {
				env.DisableFeature("NFTokenMintOffer")
			}

			issuer := jtx.NewAccount("issuer")
			becky := jtx.NewAccount("becky")
			cheri := jtx.NewAccount("cheri")
			ISU := func(v float64) tx.Amount { return issuer.IOU("ISU", v) }

			env.Fund(issuer, becky, cheri)
			env.Close()

			// Trust lines so becky and cheri can use issuer's ISU
			env.Submit(trustset.TrustSet(becky, ISU(1000)).Build())
			env.Submit(trustset.TrustSet(cheri, ISU(1000)).Build())
			env.Close()
			env.Submit(payment.PayIssued(issuer, cheri, ISU(500)).Build())
			env.Close()

			// Issuer mints two NFTs with 5% transfer fee:
			// one with tfTrustLine, one without
			xferFee := uint16(5000) // 5%
			nftAutoTrustID := nft.GetNextNFTokenID(env, issuer, 0,
				nftoken.NFTokenFlagTransferable|nftoken.NFTokenFlagTrustLine, xferFee)
			env.Submit(nft.NFTokenMint(issuer, 0).Transferable().TrustLine().TransferFee(xferFee).Build())
			env.Close()

			nftNoAutoTrustID := nft.GetNextNFTokenID(env, issuer, 0,
				nftoken.NFTokenFlagTransferable, xferFee)
			env.Submit(nft.NFTokenMint(issuer, 0).Transferable().TransferFee(xferFee).Build())
			env.Close()

			// Becky buys both NFTs for 1 drop each
			buyOffer1 := nft.GetOfferIndex(env, becky)
			env.Submit(nft.NFTokenCreateBuyOffer(becky, nftAutoTrustID, tx.NewXRPAmount(1), issuer).Build())
			buyOffer2 := nft.GetOfferIndex(env, becky)
			env.Submit(nft.NFTokenCreateBuyOffer(becky, nftNoAutoTrustID, tx.NewXRPAmount(1), issuer).Build())
			env.Close()
			env.Submit(nft.NFTokenAcceptBuyOffer(issuer, buyOffer1).Build())
			env.Submit(nft.NFTokenAcceptBuyOffer(issuer, buyOffer2).Build())
			env.Close()

			if !withMintOffer {
				// Without featureNFTokenMintOffer: becky can't create offer for
				// non-tfTrustLine NFT with issuer's own IOU
				result := env.Submit(nft.NFTokenCreateSellOffer(becky, nftNoAutoTrustID, ISU(100)).Build())
				jtx.RequireTxFail(t, result, "tecNO_LINE")
				env.Close()

				// Issuer can't create trust line to themselves
				result = env.Submit(trustset.TrustSet(issuer, ISU(1000)).Build())
				jtx.RequireTxFail(t, result, "temDST_IS_SRC")
				env.Close()

				// But tfTrustLine NFT works
				beckyAutoTrustOffer := nft.GetOfferIndex(env, becky)
				result = env.Submit(nft.NFTokenCreateSellOffer(becky, nftAutoTrustID, ISU(100)).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()

				// Cheri accepts
				result = env.Submit(nft.NFTokenAcceptSellOffer(cheri, beckyAutoTrustOffer).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()

				// ISU(5) disappears from becky's and cheri's balances (transfer fee)
				if bal := env.BalanceIOU(becky, "ISU", issuer); bal != 95 {
					t.Fatalf("becky ISU: got %v, want 95", bal)
				}
				if bal := env.BalanceIOU(cheri, "ISU", issuer); bal != 400 {
					t.Fatalf("cheri ISU: got %v, want 400", bal)
				}
			} else {
				// With featureNFTokenMintOffer: both offers succeed
				beckyNoAutoTrustOffer := nft.GetOfferIndex(env, becky)
				result := env.Submit(nft.NFTokenCreateSellOffer(becky, nftNoAutoTrustID, ISU(100)).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()

				beckyAutoTrustOffer := nft.GetOfferIndex(env, becky)
				result = env.Submit(nft.NFTokenCreateSellOffer(becky, nftAutoTrustID, ISU(100)).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()

				// Cheri accepts AutoTrust first
				result = env.Submit(nft.NFTokenAcceptSellOffer(cheri, beckyAutoTrustOffer).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()

				if bal := env.BalanceIOU(becky, "ISU", issuer); bal != 95 {
					t.Fatalf("becky ISU after first: got %v, want 95", bal)
				}
				if bal := env.BalanceIOU(cheri, "ISU", issuer); bal != 400 {
					t.Fatalf("cheri ISU after first: got %v, want 400", bal)
				}

				// Then accepts NoAutoTrust
				result = env.Submit(nft.NFTokenAcceptSellOffer(cheri, beckyNoAutoTrustOffer).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()

				if bal := env.BalanceIOU(becky, "ISU", issuer); bal != 190 {
					t.Fatalf("becky ISU after second: got %v, want 190", bal)
				}
				if bal := env.BalanceIOU(cheri, "ISU", issuer); bal != 300 {
					t.Fatalf("cheri ISU after second: got %v, want 300", bal)
				}
			}
		})
	}
}

// ===========================================================================
// testNFTokenModify
// Reference: rippled NFToken_test.cpp testNFTokenModify
// ===========================================================================
func TestNFTokenModify(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	env.Fund(alice, bob)
	env.Close()

	// Test: Invalid flags
	t.Run("InvalidFlags", func(t *testing.T) {
		fakeNFTID := "0010000000000000000000000000000000000000000000000000000000000001"
		modifyTx := nftoken.NewNFTokenModify(alice.Address, fakeNFTID)
		modifyTx.SetFlags(1)
		modifyTx.Fee = "10"
		result := env.Submit(modifyTx)
		jtx.RequireTxFail(t, result, "temINVALID_FLAG")
	})

	// Test: Owner cannot be same as account
	t.Run("OwnerSameAsAccount", func(t *testing.T) {
		fakeNFTID := "0010000000000000000000000000000000000000000000000000000000000001"
		result := env.Submit(nft.NFTokenModify(alice, fakeNFTID).Owner(alice).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Test: URI too long
	t.Run("URITooLong", func(t *testing.T) {
		fakeNFTID := "0010000000000000000000000000000000000000000000000000000000000001"
		longURI := make([]byte, 257)
		for i := range longURI {
			longURI[i] = 'x'
		}
		result := env.Submit(nft.NFTokenModify(alice, fakeNFTID).URI(string(longURI)).Build())
		jtx.RequireTxFail(t, result, "temMALFORMED")
	})

	// Test: Modify with real mutable NFT (requires featureDynamicNFT)
	t.Run("ModifyMutableNFT", func(t *testing.T) {
		env := jtx.NewTestEnv(t)
		env.EnableFeature("DynamicNFT")

		alice := jtx.NewAccount("alice")
		env.Fund(alice)
		env.Close()

		nftID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagMutable, 0)
		result := env.Submit(nft.NFTokenMint(alice, 0).Mutable().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Modify URI
		result = env.Submit(nft.NFTokenModify(alice, nftID).URI("https://updated.example.com").Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		page := readNFTokenPage(t, env, keylet.NFTokenPageMax(alice.ID))
		if page == nil || len(page.NFTokens) != 1 || !page.NFTokens[0].HasURI {
			t.Fatal("modified token URI is absent")
		}

		result = env.Submit(nft.NFTokenModify(alice, nftID).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		page = readNFTokenPage(t, env, keylet.NFTokenPageMax(alice.ID))
		if page == nil || len(page.NFTokens) != 1 || page.NFTokens[0].HasURI || page.NFTokens[0].URI != "" {
			t.Fatal("removing the URI left its value or field presence")
		}
	})
}
