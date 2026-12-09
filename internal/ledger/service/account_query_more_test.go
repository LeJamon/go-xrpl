package service

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// lsfCredentialAccepted mirrors credential.LsfCredentialAccepted; duplicated
// here to avoid importing the tx/credential package into the service tests.
const lsfCredentialAccepted uint32 = 0x00010000

// buildNFTokenID composes a 32-byte NFTokenID with the supplied flags, transfer
// fee, issuer, (deciphered) taxon and serial, applying rippled's taxon cipher so
// extractNFTInfo recovers the same taxon.
func buildNFTokenID(flags, transferFee uint16, issuerID [20]byte, taxon, serial uint32) [32]byte {
	var id [32]byte
	binary.BigEndian.PutUint16(id[0:2], flags)
	binary.BigEndian.PutUint16(id[2:4], transferFee)
	copy(id[4:24], issuerID[:])
	binary.BigEndian.PutUint32(id[24:28], nftoken.CipheredTaxon(serial, taxon))
	binary.BigEndian.PutUint32(id[28:32], serial)
	return id
}

// insertNFTokenPageEntry inserts an NFTokenPage owned by the account holding the
// given tokens. The page key carries the account ID in its first 20 bytes, which
// is how GetAccountNFTs attributes the page.
func insertNFTokenPageEntry(t *testing.T, svc *Service, ownerAddr string, tokens []state.NFTokenData) {
	t.Helper()
	_, ownerBytes, err := addresscodec.DecodeClassicAddressToAccountID(ownerAddr)
	if err != nil {
		t.Fatalf("decode owner: %v", err)
	}
	var ownerID [20]byte
	copy(ownerID[:], ownerBytes)

	nftArray := make([]any, 0, len(tokens))
	for _, tok := range tokens {
		nftArray = append(nftArray, map[string]any{
			"NFToken": map[string]any{
				"NFTokenID": strings.ToUpper(hex.EncodeToString(tok.NFTokenID[:])),
				"URI":       tok.URI,
			},
		})
	}
	jsonObj := map[string]any{
		"LedgerEntryType":   "NFTokenPage",
		"NFTokens":          nftArray,
		"Flags":             uint32(0),
		"PreviousTxnID":     strings.Repeat("0", 64),
		"PreviousTxnLgrSeq": uint32(0),
	}
	data, err := binarycodec.EncodeBytes(jsonObj)
	if err != nil {
		t.Fatalf("encode NFTokenPage: %v", err)
	}
	if err := svc.openLedger.Insert(keylet.NFTokenPageMax(ownerID), data); err != nil {
		t.Fatalf("insert NFTokenPage: %v", err)
	}
}

func insertNFTokenPageAt(t *testing.T, svc *Service, pageKey [32]byte, tokens []state.NFTokenData, next [32]byte) {
	t.Helper()
	data, err := state.SerializeNFTokenPage(&state.NFTokenPageData{
		NextPageMin: next,
		NFTokens:    tokens,
	})
	if err != nil {
		t.Fatalf("serialize NFTokenPage: %v", err)
	}
	if err := svc.openLedger.Insert(keylet.Keylet{Key: pageKey}, data); err != nil {
		t.Fatalf("insert NFTokenPage: %v", err)
	}
}

func accountNFTWithOrder(issuer [20]byte, order byte) [32]byte {
	var tokenID [32]byte
	copy(tokenID[4:24], issuer[:])
	tokenID[31] = order
	return tokenID
}

func TestGetAccountNFTs_DecodesTokenFields(t *testing.T) {
	svc := newOfferTestService(t)
	ownerAddr, _ := addressFromBytes(t, 0x20)
	insertAccountRoot(t, svc, ownerAddr, 1_000_000_000_000, 0)

	issuerAddr, issuerID := addressFromBytes(t, 0x40)
	const (
		flags       = uint16(0x0001)
		transferFee = uint16(314)
		taxon       = uint32(98765)
		serial      = uint32(7)
	)
	tokenID := buildNFTokenID(flags, transferFee, issuerID, taxon, serial)
	uriHex := hex.EncodeToString([]byte("ipfs://test"))

	insertNFTokenPageEntry(t, svc, ownerAddr, []state.NFTokenData{
		{NFTokenID: tokenID, URI: uriHex},
	})

	res, err := svc.GetAccountNFTs(context.Background(), ownerAddr, "current", 0, "")
	if err != nil {
		t.Fatalf("GetAccountNFTs: %v", err)
	}
	if len(res.AccountNFTs) != 1 {
		t.Fatalf("expected 1 NFT, got %d", len(res.AccountNFTs))
	}
	nft := res.AccountNFTs[0]
	if nft.Flags != flags {
		t.Errorf("flags = %d, want %d", nft.Flags, flags)
	}
	if nft.TransferFee != transferFee {
		t.Errorf("transfer_fee = %d, want %d", nft.TransferFee, transferFee)
	}
	if nft.NFTokenTaxon != taxon {
		t.Errorf("taxon = %d, want %d (cipher round-trip)", nft.NFTokenTaxon, taxon)
	}
	if nft.NFTSerial != serial {
		t.Errorf("serial = %d, want %d", nft.NFTSerial, serial)
	}
	if nft.Issuer != issuerAddr {
		t.Errorf("issuer = %s, want %s", nft.Issuer, issuerAddr)
	}
	if nft.NFTokenID != strings.ToUpper(hex.EncodeToString(tokenID[:])) {
		t.Errorf("NFTokenID = %s, want hex of tokenID", nft.NFTokenID)
	}

	t.Run("account not found", func(t *testing.T) {
		stranger, _ := addressFromBytes(t, 0x99)
		_, err := svc.GetAccountNFTs(context.Background(), stranger, "current", 0, "")
		if !errors.Is(err, svcerr.ErrAccountNotFound) {
			t.Fatalf("want ErrAccountNotFound, got %v", err)
		}
	})
}

// TestExtractNFTInfo_RippledTaxonVectors pins NFTokenIDs minted on rippled
// 3.4.1 together with the NFTokenTaxon its account_nfts reported for them.
func TestExtractNFTInfo_RippledTaxonVectors(t *testing.T) {
	for _, tc := range []struct {
		id     string
		taxon  uint32
		serial uint32
	}{
		{"00090000F580736619403C1AB71087A263487F3D3F20130A0665C6C90000002D", 1, 45},
		{"00090000F580736619403C1AB71087A263487F3D3F20130A0A85CBBF00000022", 2, 34},
		{"00090000F580736619403C1AB71087A263487F3D3F20130A0EA5D0B200000017", 0, 23},
		{"00090000F580736619403C1AB71087A263487F3D3F20130A12C5D5A60000000C", 1, 12},
	} {
		raw, err := hex.DecodeString(tc.id)
		if err != nil {
			t.Fatal(err)
		}
		var id [32]byte
		copy(id[:], raw)
		info := extractNFTInfo(id, "")
		if info.NFTokenTaxon != tc.taxon || info.NFTSerial != tc.serial {
			t.Errorf("%s: taxon/serial = %d/%d, want %d/%d", tc.id, info.NFTokenTaxon, info.NFTSerial, tc.taxon, tc.serial)
		}
	}
}

func TestGetAccountNFTs_MarkerPagination(t *testing.T) {
	svc := newOfferTestService(t)
	ownerAddr, ownerID := addressFromBytes(t, 0x20)
	insertAccountRoot(t, svc, ownerAddr, 1_000_000_000_000, 0)
	_, issuerID := addressFromBytes(t, 0x40)

	tokens := [5][32]byte{
		accountNFTWithOrder(issuerID, 0x10),
		accountNFTWithOrder(issuerID, 0x20),
		accountNFTWithOrder(issuerID, 0x50),
		accountNFTWithOrder(issuerID, 0x60),
		accountNFTWithOrder(issuerID, 0x70),
	}
	pageBoundary := tokens[1]
	pageBoundary[31] = 0x40
	firstPage := keylet.NFTokenPageForToken(keylet.NFTokenPageMin(ownerID), pageBoundary).Key
	lastPage := keylet.NFTokenPageMax(ownerID).Key
	insertNFTokenPageAt(t, svc, firstPage, []state.NFTokenData{
		{NFTokenID: tokens[0]},
		{NFTokenID: tokens[1]},
	}, lastPage)
	insertNFTokenPageAt(t, svc, lastPage, []state.NFTokenData{
		{NFTokenID: tokens[2]},
		{NFTokenID: tokens[3]},
		{NFTokenID: tokens[4]},
	}, [32]byte{})

	first, err := svc.GetAccountNFTs(context.Background(), ownerAddr, "current", 2, "")
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first.AccountNFTs) != 2 {
		t.Fatalf("first page count = %d, want 2", len(first.AccountNFTs))
	}
	if first.AccountNFTs[0].NFTokenID != formatHashHex(tokens[0]) ||
		first.AccountNFTs[1].NFTokenID != formatHashHex(tokens[1]) {
		t.Fatalf("first page order = %#v", first.AccountNFTs)
	}
	if first.Marker != formatHashHex(tokens[1]) {
		t.Fatalf("first marker = %q, want %q", first.Marker, formatHashHex(tokens[1]))
	}

	second, err := svc.GetAccountNFTs(context.Background(), ownerAddr, "current", 2, first.Marker)
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(second.AccountNFTs) != 2 ||
		second.AccountNFTs[0].NFTokenID != formatHashHex(tokens[2]) ||
		second.AccountNFTs[1].NFTokenID != formatHashHex(tokens[3]) {
		t.Fatalf("second page order = %#v", second.AccountNFTs)
	}
	if second.Marker != formatHashHex(tokens[3]) {
		t.Fatalf("second marker = %q, want %q", second.Marker, formatHashHex(tokens[3]))
	}

	last, err := svc.GetAccountNFTs(context.Background(), ownerAddr, "current", 2, second.Marker)
	if err != nil {
		t.Fatalf("last page: %v", err)
	}
	if len(last.AccountNFTs) != 1 || last.AccountNFTs[0].NFTokenID != formatHashHex(tokens[4]) {
		t.Fatalf("last page = %#v", last.AccountNFTs)
	}
	if last.Marker != "" {
		t.Fatalf("terminal marker = %q, want empty", last.Marker)
	}

	exact, err := svc.GetAccountNFTs(context.Background(), ownerAddr, "current", 2, formatHashHex(tokens[2]))
	if err != nil {
		t.Fatalf("exact-limit page: %v", err)
	}
	if len(exact.AccountNFTs) != 2 || exact.Marker != formatHashHex(tokens[4]) {
		t.Fatalf("exact-limit page = %#v, marker %q", exact.AccountNFTs, exact.Marker)
	}
	afterExact, err := svc.GetAccountNFTs(context.Background(), ownerAddr, "current", 2, exact.Marker)
	if err != nil {
		t.Fatalf("after exact-limit page: %v", err)
	}
	if len(afterExact.AccountNFTs) != 0 || afterExact.Marker != "" {
		t.Fatalf("after exact-limit page = %#v, marker %q", afterExact.AccountNFTs, afterExact.Marker)
	}

	invalid := tokens[1]
	invalid[31] = 0x30
	for _, marker := range []string{"bad", "0", formatHashHex(invalid)} {
		if _, err := svc.GetAccountNFTs(context.Background(), ownerAddr, "current", 2, marker); !errors.Is(err, svcerr.ErrInvalidMarker) {
			t.Errorf("marker %q: got %v, want ErrInvalidMarker", marker, err)
		}
	}
}

func TestGetAccountObjects_NFTLimitWithEmptyOwnerDirectory(t *testing.T) {
	svc := newOfferTestService(t)
	ownerAddr, ownerID := addressFromBytes(t, 0x20)
	insertAccountRoot(t, svc, ownerAddr, 1_000_000_000_000, 0)
	issuerAddr, issuerID := addressFromBytes(t, 0x40)
	insertAccountRoot(t, svc, issuerAddr, 1_000_000_000_000, 0)
	offerKey := insertOffer(t, svc, ownerAddr, 1,
		state.NewIssuedAmountFromFloat64(1, "USD", issuerAddr),
		tx.NewXRPAmount(1_000_000),
	)
	insertNFTokenPageEntry(t, svc, ownerAddr, []state.NFTokenData{
		{NFTokenID: accountNFTWithOrder(issuerID, 1)},
	})

	ownerDir := keylet.OwnerDir(ownerID)
	rootData, err := state.SerializeDirectoryNode(&state.DirectoryNode{
		RootIndex:     ownerDir.Key,
		IndexNext:     1,
		IndexPrevious: 1,
		Owner:         ownerID,
	}, false)
	if err != nil {
		t.Fatalf("serialize empty owner directory: %v", err)
	}
	if err := svc.openLedger.Update(ownerDir, rootData); err != nil {
		t.Fatalf("update empty owner directory: %v", err)
	}
	pageKey := keylet.DirPage(ownerDir.Key, 1)
	pageData, err := state.SerializeDirectoryNode(&state.DirectoryNode{
		RootIndex: ownerDir.Key,
		Indexes:   [][32]byte{offerKey},
	}, false)
	if err != nil {
		t.Fatalf("serialize owner directory page: %v", err)
	}
	if err := svc.openLedger.Insert(pageKey, pageData); err != nil {
		t.Fatalf("insert owner directory page: %v", err)
	}

	emptyFilter, err := svc.GetAccountObjects(context.Background(), ownerAddr, "current", []entry.Type{}, 1, "0,0")
	if err != nil {
		t.Fatalf("GetAccountObjects empty filter: %v", err)
	}
	if len(emptyFilter.AccountObjects) != 0 || emptyFilter.Marker != "" {
		t.Fatalf("empty-filter account objects = %#v, marker %q; want empty terminal page", emptyFilter.AccountObjects, emptyFilter.Marker)
	}

	result, err := svc.GetAccountObjects(context.Background(), ownerAddr, "current", nil, 1, "")
	if err != nil {
		t.Fatalf("GetAccountObjects: %v", err)
	}
	if len(result.AccountObjects) != 1 || result.AccountObjects[0].LedgerEntryType != "NFTokenPage" {
		t.Fatalf("account objects = %#v, want one NFTokenPage", result.AccountObjects)
	}
	wantMarker := protocol.Hash256Hex(pageKey.Key) + "," + protocol.Hash256Hex(offerKey)
	if result.Marker != wantMarker {
		t.Fatalf("marker = %q, want %q", result.Marker, wantMarker)
	}

	next, err := svc.GetAccountObjects(context.Background(), ownerAddr, "current", nil, 1, result.Marker)
	if err != nil {
		t.Fatalf("GetAccountObjects resumed: %v", err)
	}
	if len(next.AccountObjects) != 1 || next.AccountObjects[0].Index != protocol.Hash256Hex(offerKey) {
		t.Fatalf("resumed account objects = %#v, want offer %X", next.AccountObjects, offerKey)
	}
	if next.Marker != "" {
		t.Fatalf("terminal marker = %q, want empty", next.Marker)
	}
}

// insertCredentialEntry inserts a Credential ledger entry and returns its key.
// The hex of that key is the credential ID a client passes to deposit_authorized.
func insertCredentialEntry(t *testing.T, svc *Service, subjectID, issuerID [20]byte, credType []byte, accepted bool, expiration *uint32) [32]byte {
	t.Helper()
	subjectAddr, err := addresscodec.EncodeAccountIDToClassicAddress(subjectID[:])
	if err != nil {
		t.Fatalf("encode subject: %v", err)
	}
	issuerAddr, err := addresscodec.EncodeAccountIDToClassicAddress(issuerID[:])
	if err != nil {
		t.Fatalf("encode issuer: %v", err)
	}
	jsonObj := map[string]any{
		"LedgerEntryType":   "Credential",
		"Subject":           subjectAddr,
		"Issuer":            issuerAddr,
		"CredentialType":    hex.EncodeToString(credType),
		"IssuerNode":        "0",
		"SubjectNode":       "0",
		"Flags":             uint32(0),
		"PreviousTxnID":     strings.Repeat("0", 64),
		"PreviousTxnLgrSeq": uint32(0),
	}
	if accepted {
		jsonObj["Flags"] = lsfCredentialAccepted
	}
	if expiration != nil {
		jsonObj["Expiration"] = *expiration
	}
	data, err := binarycodec.EncodeBytes(jsonObj)
	if err != nil {
		t.Fatalf("encode credential: %v", err)
	}
	k := keylet.Credential(subjectID, issuerID, credType)
	if err := svc.openLedger.Insert(k, data); err != nil {
		t.Fatalf("insert credential: %v", err)
	}
	return k.Key
}

func TestGetDepositAuthorized_AccountChecks(t *testing.T) {
	svc := newOfferTestService(t)
	srcAddr, _ := addressFromBytes(t, 0x10)
	dstAddr, _ := addressFromBytes(t, 0x20)
	insertAccountRoot(t, svc, srcAddr, 1_000_000_000, 0)
	insertAccountRoot(t, svc, dstAddr, 1_000_000_000, 0)

	t.Run("no deposit auth → authorized", func(t *testing.T) {
		res, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, nil)
		if err != nil {
			t.Fatalf("GetDepositAuthorized: %v", err)
		}
		if !res {
			t.Errorf("absent DepositAuth flag must authorize")
		}
	})

	t.Run("credential errors use the selected snapshot", func(t *testing.T) {
		snapshot, err := svc.openLedger.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		newDestination, _ := addressFromBytes(t, 0x96)
		insertAccountRoot(t, svc, newDestination, 1_000_000_000, 0)
		_, err = query.DepositAuthorized(context.Background(), snapshot, srcAddr, newDestination, []string{})
		if !errors.Is(err, svcerr.ErrDstAccountNotFound) {
			t.Fatalf("snapshot: want missing destination, got %v", err)
		}
		_, err = query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, newDestination, []string{})
		if !errors.Is(err, svcerr.ErrEmptyCredentials) {
			t.Fatalf("open ledger: want empty credentials, got %v", err)
		}
	})

	t.Run("source not found", func(t *testing.T) {
		stranger, _ := addressFromBytes(t, 0x98)
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, stranger, dstAddr, nil)
		if !errors.Is(err, svcerr.ErrSrcAccountNotFound) {
			t.Fatalf("want ErrSrcAccountNotFound, got %v", err)
		}
	})

	t.Run("destination not found", func(t *testing.T) {
		stranger, _ := addressFromBytes(t, 0x97)
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, stranger, nil)
		if !errors.Is(err, svcerr.ErrDstAccountNotFound) {
			t.Fatalf("want ErrDstAccountNotFound, got %v", err)
		}
	})
}

func TestGetDepositAuthorized_DepositAuthFlag(t *testing.T) {
	svc := newOfferTestService(t)
	srcAddr, srcID := addressFromBytes(t, 0x10)
	dstAddr, dstID := addressFromBytes(t, 0x20)
	insertAccountRoot(t, svc, srcAddr, 1_000_000_000, 0)
	insertAccountRootWithFlags(t, svc, dstAddr, 1_000_000_000, 0, state.LsfDepositAuth)

	t.Run("required but no preauth → not authorized", func(t *testing.T) {
		res, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, nil)
		if err != nil {
			t.Fatalf("GetDepositAuthorized: %v", err)
		}
		if res {
			t.Errorf("DepositAuth set without preauth must NOT authorize")
		}
	})

	t.Run("self deposit always authorized", func(t *testing.T) {
		res, err := query.DepositAuthorized(context.Background(), svc.openLedger, dstAddr, dstAddr, nil)
		if err != nil {
			t.Fatalf("GetDepositAuthorized: %v", err)
		}
		if !res {
			t.Errorf("self-deposit must always authorize")
		}
	})

	t.Run("direct preauth → authorized", func(t *testing.T) {
		preauthKey := keylet.DepositPreauth(dstID, srcID)
		preauthData, err := state.SerializeDepositPreauth(dstID, srcID, 0)
		if err != nil {
			t.Fatalf("serialize deposit preauth: %v", err)
		}
		if err := svc.openLedger.Insert(preauthKey, preauthData); err != nil {
			t.Fatalf("insert deposit preauth: %v", err)
		}
		res, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, nil)
		if err != nil {
			t.Fatalf("GetDepositAuthorized: %v", err)
		}
		if !res {
			t.Errorf("direct DepositPreauth entry must authorize")
		}
	})
}

func TestGetDepositAuthorized_Credentials(t *testing.T) {
	svc := newOfferTestService(t)
	srcAddr, srcID := addressFromBytes(t, 0x10)
	dstAddr, dstID := addressFromBytes(t, 0x20)
	issuerAddr, issuerID := addressFromBytes(t, 0x40)
	insertAccountRoot(t, svc, srcAddr, 1_000_000_000, 0)
	insertAccountRootWithFlags(t, svc, dstAddr, 1_000_000_000, 0, state.LsfDepositAuth)

	credType := []byte("KYC")

	t.Run("malformed credential hex", func(t *testing.T) {
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{"nothex!!"})
		if !errors.Is(err, svcerr.ErrBadCredentials) {
			t.Fatalf("want ErrBadCredentials, got %v", err)
		}
		if !errors.Is(err, svcerr.ErrInvalidCredentialFormat) {
			t.Fatalf("want ErrInvalidCredentialFormat, got %v", err)
		}
	})

	t.Run("first missing credential beats later malformed item", func(t *testing.T) {
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{"0", "00"})
		if !errors.Is(err, svcerr.ErrBadCredentials) || errors.Is(err, svcerr.ErrInvalidCredentialFormat) {
			t.Fatalf("want first credential's missing-entry error, got %v", err)
		}
	})

	t.Run("zero credential index", func(t *testing.T) {
		for _, zero := range []string{"0", strings.Repeat("0", 64)} {
			_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{zero})
			if !errors.Is(err, svcerr.ErrBadCredentials) || !strings.Contains(err.Error(), "credentials don't exist") {
				t.Fatalf("%q: want ErrBadCredentials \"credentials don't exist\", got %v", zero, err)
			}
		}
	})

	t.Run("non-existent credential", func(t *testing.T) {
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{strings.Repeat("AB", 32)})
		if !errors.Is(err, svcerr.ErrBadCredentials) {
			t.Fatalf("want ErrBadCredentials, got %v", err)
		}
	})

	t.Run("duplicate non-existent hashes report don't exist", func(t *testing.T) {
		// rippled detects duplicates by (issuer, credentialType) read from the
		// ledger, so identical unknown hashes fail the existence check first.
		id := strings.Repeat("CD", 32)
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{id, id})
		if !errors.Is(err, svcerr.ErrBadCredentials) {
			t.Fatalf("want ErrBadCredentials, got %v", err)
		}
		if !strings.Contains(err.Error(), "credentials don't exist") {
			t.Fatalf("want \"credentials don't exist\" detail, got %v", err)
		}
	})

	t.Run("unaccepted credential", func(t *testing.T) {
		key := insertCredentialEntry(t, svc, srcID, issuerID, []byte("PENDING"), false, nil)
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{formatHashHex(key)})
		if !errors.Is(err, svcerr.ErrBadCredentials) {
			t.Fatalf("want ErrBadCredentials (not accepted), got %v", err)
		}
	})

	t.Run("wrong subject", func(t *testing.T) {
		// Credential whose subject is NOT the source account.
		_, otherID := addressFromBytes(t, 0x50)
		key := insertCredentialEntry(t, svc, otherID, issuerID, []byte("OTHER"), true, nil)
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{formatHashHex(key)})
		if !errors.Is(err, svcerr.ErrBadCredentials) {
			t.Fatalf("want ErrBadCredentials (wrong subject), got %v", err)
		}
	})

	t.Run("duplicate credentials", func(t *testing.T) {
		key := insertCredentialEntry(t, svc, srcID, issuerID, []byte("DUP"), true, nil)
		hexID := formatHashHex(key)
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{hexID, hexID})
		if !errors.Is(err, svcerr.ErrBadCredentials) {
			t.Fatalf("want ErrBadCredentials (duplicate), got %v", err)
		}
		if !strings.Contains(err.Error(), "duplicates in credentials") {
			t.Fatalf("want \"duplicates in credentials\" detail, got %v", err)
		}
	})

	t.Run("expired credential", func(t *testing.T) {
		// Expiration in the distant past (Ripple epoch): parentCloseTime > exp.
		exp := uint32(1)
		key := insertCredentialEntry(t, svc, srcID, issuerID, []byte("EXPIRED"), true, &exp)
		_, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{formatHashHex(key)})
		if !errors.Is(err, svcerr.ErrBadCredentials) {
			t.Fatalf("want ErrBadCredentials (expired), got %v", err)
		}
		if !strings.Contains(err.Error(), "credentials are expired") {
			t.Fatalf("want \"credentials are expired\" detail, got %v", err)
		}
	})

	t.Run("future expiration is not expired", func(t *testing.T) {
		// Expiration one hour ahead in Ripple-epoch seconds. Guards against
		// comparing a Ripple-epoch expiration with Unix-epoch close time,
		// which would falsely expire every credential.
		exp := protocol.ToRippleTime(time.Now().Add(time.Hour))
		key := insertCredentialEntry(t, svc, srcID, issuerID, []byte("FUTURE"), true, &exp)
		res, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{formatHashHex(key)})
		if err != nil {
			t.Fatalf("GetDepositAuthorized: %v", err)
		}
		if res {
			t.Errorf("no credential preauth entry: must not authorize")
		}
	})

	t.Run("valid credential with credential preauth → authorized", func(t *testing.T) {
		key := insertCredentialEntry(t, svc, srcID, issuerID, credType, true, nil)
		pairs := []keylet.CredentialPair{{Issuer: issuerID, CredentialType: credType}}
		credPreauthKey := keylet.DepositPreauthCredentials(dstID, pairs)
		credPreauthData, err := state.SerializeDepositPreauthCredentials(dstID, []state.DepositPreauthCredential{
			{Issuer: issuerAddr, CredentialType: hex.EncodeToString(credType)},
		}, 0)
		if err != nil {
			t.Fatalf("serialize credential preauth: %v", err)
		}
		if err := svc.openLedger.Insert(credPreauthKey, credPreauthData); err != nil {
			t.Fatalf("insert credential preauth: %v", err)
		}
		res, err := query.DepositAuthorized(context.Background(), svc.openLedger, srcAddr, dstAddr, []string{formatHashHex(key)})
		if err != nil {
			t.Fatalf("GetDepositAuthorized: %v", err)
		}
		if !res {
			t.Errorf("valid credential + credential preauth must authorize")
		}
	})
}
