package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
)

// nftIDFromByte builds a deterministic 32-byte NFTokenID from a seed.
func nftIDFromByte(seed byte) [32]byte {
	var id [32]byte
	for i := range id {
		id[i] = seed + byte(i)
	}
	return id
}

// insertNFTokenOfferEntry serializes an NFTokenOffer ledger entry the way the
// goXRPL apply path does (sfOwner carries the owner, matching rippled) and
// inserts it under a real NFTokenOffer keylet. The returned key is what the NFT
// directory must reference. amount is either a drops string (XRP), an
// {currency,issuer,value} map (IOU), or an {mpt_issuance_id,value} map (MPT).
func insertNFTokenOfferEntry(t *testing.T, svc *Service, ownerAddr string, seq uint32, tokenID [32]byte, amount any, flags uint32, dest string, expiration *uint32) [32]byte {
	t.Helper()
	return insertNFTokenOfferEntryAtNode(t, svc, ownerAddr, seq, tokenID, amount, flags, dest, expiration, 0)
}

func insertNFTokenOfferEntryAtNode(t *testing.T, svc *Service, ownerAddr string, seq uint32, tokenID [32]byte, amount any, flags uint32, dest string, expiration *uint32, offerNode uint64) [32]byte {
	t.Helper()
	_, ownerBytes, err := addresscodec.DecodeClassicAddressToAccountID(ownerAddr)
	if err != nil {
		t.Fatalf("decode owner: %v", err)
	}
	var ownerID [20]byte
	copy(ownerID[:], ownerBytes)

	jsonObj := map[string]any{
		"LedgerEntryType":   "NFTokenOffer",
		"Owner":             ownerAddr,
		"Amount":            amount,
		"NFTokenID":         strings.ToUpper(hex.EncodeToString(tokenID[:])),
		"OwnerNode":         "0",
		"NFTokenOfferNode":  strconv.FormatUint(offerNode, 16),
		"Flags":             flags,
		"PreviousTxnID":     strings.Repeat("0", 64),
		"PreviousTxnLgrSeq": uint32(0),
	}
	if expiration != nil {
		jsonObj["Expiration"] = *expiration
	}
	if dest != "" {
		jsonObj["Destination"] = dest
	}

	data, err := binarycodec.EncodeBytes(jsonObj)
	if err != nil {
		t.Fatalf("encode NFTokenOffer: %v", err)
	}
	k := keylet.NFTokenOffer(ownerID, seq)
	if err := svc.openLedger.Insert(k, data); err != nil {
		t.Fatalf("insert NFTokenOffer: %v", err)
	}
	return k.Key
}

// insertNFTDir creates the buy/sell offer directory for an NFToken containing
// the given offer keys (in order), so parseDirectoryIndexesForNFT can walk it.
func insertNFTDir(t *testing.T, svc *Service, nftID [32]byte, offerKeys [][32]byte, isSell bool) {
	t.Helper()
	insertNFTDirPages(t, svc, nftID, [][][32]byte{offerKeys}, isSell)
}

func insertNFTDirPages(t *testing.T, svc *Service, nftID [32]byte, pages [][][32]byte, isSell bool) {
	t.Helper()
	var dirKey keylet.Keylet
	if isSell {
		dirKey = keylet.NFTSells(nftID)
	} else {
		dirKey = keylet.NFTBuys(nftID)
	}
	for pageNumber, offerKeys := range pages {
		dir := &state.DirectoryNode{
			RootIndex: dirKey.Key,
			Indexes:   offerKeys,
		}
		if pageNumber+1 < len(pages) {
			dir.SetIndexNext(uint64(pageNumber + 1))
		}
		if pageNumber == 0 && len(pages) > 1 {
			dir.SetIndexPrevious(uint64(len(pages) - 1))
		} else if pageNumber > 1 {
			dir.SetIndexPrevious(uint64(pageNumber - 1))
		}
		data, err := state.SerializeDirectoryNode(dir, false)
		if err != nil {
			t.Fatalf("serialize directory page %d: %v", pageNumber, err)
		}
		pageKey := keylet.DirPage(dirKey.Key, uint64(pageNumber))
		if err := svc.openLedger.Insert(pageKey, data); err != nil {
			t.Fatalf("insert NFT directory page %d: %v", pageNumber, err)
		}
	}
}

func TestGetNFTOffers_MultiPageBoundaries(t *testing.T) {
	const limit = 250
	for _, total := range []int{1, 250, 251, 500, 501} {
		for _, sell := range []bool{false, true} {
			side := "buy"
			if sell {
				side = "sell"
			}
			t.Run(side+"/"+strconv.Itoa(total), func(t *testing.T) {
				svc := newOfferTestService(t)
				owner, _ := addressFromBytes(t, 0x30)
				nftID := nftIDFromByte(0xC0)
				query := svc.GetNFTBuyOffers
				var flags uint32
				if sell {
					query, flags = svc.GetNFTSellOffers, 1
				}
				keys := make([][32]byte, total)
				for i := range keys {
					keys[i] = insertNFTokenOfferEntryAtNode(t, svc, owner, uint32(i+1), nftID, "1000000", flags, "", nil, uint64(i/32))
				}
				pages := slices.Collect(slices.Chunk(keys, 32))
				for _, page := range pages {
					slices.SortFunc(page, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
				}
				insertNFTDirPages(t, svc, nftID, pages, sell)

				var marker string
				for start := 0; start < total; start += limit {
					result, err := query(t.Context(), nftID, "current", limit, marker)
					if err != nil {
						t.Fatal(err)
					}
					end := min(start+limit, total)
					if len(result.Offers) != end-start {
						t.Fatalf("page at %d has %d offers, want %d", start, len(result.Offers), end-start)
					}
					for i, key := range keys[start:end] {
						if got := result.Offers[i].NFTOfferIndex; got != formatHashHex(key) {
							t.Fatalf("offer %d = %s, want %s", start+i, got, formatHashHex(key))
						}
					}
					var wantMarker string
					var wantLimit uint32
					if end < total {
						wantMarker, wantLimit = formatHashHex(keys[end]), limit
					}
					if result.Marker != wantMarker || result.Limit != wantLimit {
						t.Fatalf("marker = %q limit = %d, want %q and %d", result.Marker, result.Limit, wantMarker, wantLimit)
					}
					marker = result.Marker
				}
			})
		}
	}
}

func TestGetNFTOffers_DirectoryNotFound(t *testing.T) {
	svc := newOfferTestService(t)
	nftID := nftIDFromByte(0x10)

	_, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", 0, "")
	if !errors.Is(err, svcerr.ErrObjectNotFound) {
		t.Fatalf("missing buy directory must yield ErrObjectNotFound, got %v", err)
	}
	_, err = svc.GetNFTSellOffers(context.Background(), nftID, "current", 0, "")
	if !errors.Is(err, svcerr.ErrObjectNotFound) {
		t.Fatalf("missing sell directory must yield ErrObjectNotFound, got %v", err)
	}
}

func TestGetNFTOffers_EmptyDirectory(t *testing.T) {
	svc := newOfferTestService(t)
	nftID := nftIDFromByte(0x20)
	insertNFTDir(t, svc, nftID, nil, false)

	res, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", 0, "")
	if err != nil {
		t.Fatalf("GetNFTBuyOffers: %v", err)
	}
	if len(res.Offers) != 0 {
		t.Fatalf("empty directory must return 0 offers, got %d", len(res.Offers))
	}
	if res.NFTID != strings.ToUpper(hex.EncodeToString(nftID[:])) {
		t.Errorf("NFTID = %s, want hex of nftID", res.NFTID)
	}
}

func TestGetNFTSellOffers_XRPAndIOU(t *testing.T) {
	svc := newOfferTestService(t)
	ownerAddr, _ := addressFromBytes(t, 0x30)
	issuerAddr, _ := addressFromBytes(t, 0x40)
	nftID := nftIDFromByte(0x50)

	exp := uint32(800000000)
	destAddr, _ := addressFromBytes(t, 0x60)

	xrpKey := insertNFTokenOfferEntry(t, svc, ownerAddr, 1, nftID, "2500000", 1, "", nil)
	legacyKey := insertNFTokenOfferEntry(t, svc, ownerAddr, 3, nftID, "-100", 1, "", nil)
	iouKey := insertNFTokenOfferEntry(t, svc, ownerAddr, 2, nftID,
		map[string]any{"currency": "USD", "issuer": issuerAddr, "value": "100"},
		1, destAddr, &exp)
	insertNFTDir(t, svc, nftID, [][32]byte{xrpKey, iouKey, legacyKey}, true)

	res, err := svc.GetNFTSellOffers(context.Background(), nftID, "current", 10, "")
	if err != nil {
		t.Fatalf("GetNFTSellOffers: %v", err)
	}
	if len(res.Offers) != 3 {
		t.Fatalf("expected 3 sell offers, got %d", len(res.Offers))
	}

	byIndex := map[string]query.NFTOfferInfo{}
	for _, o := range res.Offers {
		byIndex[o.NFTOfferIndex] = o
	}

	xrpOffer := byIndex[formatHashHex(xrpKey)]
	if got := byIndex[formatHashHex(legacyKey)].Amount; got != "-100" {
		t.Errorf("historical negative XRP offer amount = %v, want -100", got)
	}
	if amt, ok := xrpOffer.Amount.(string); !ok || amt != "2500000" {
		t.Errorf("XRP offer amount = %v (%T), want \"2500000\"", xrpOffer.Amount, xrpOffer.Amount)
	}
	if xrpOffer.Owner != ownerAddr {
		t.Errorf("XRP offer owner = %s, want %s", xrpOffer.Owner, ownerAddr)
	}

	iouOffer := byIndex[formatHashHex(iouKey)]
	amtMap, ok := iouOffer.Amount.(map[string]string)
	if !ok {
		t.Fatalf("IOU offer amount should be a map, got %T", iouOffer.Amount)
	}
	if amtMap["currency"] != "USD" || amtMap["issuer"] != issuerAddr {
		t.Errorf("IOU amount = %+v, want USD/%s", amtMap, issuerAddr)
	}
	if iouOffer.Destination != destAddr {
		t.Errorf("destination = %s, want %s", iouOffer.Destination, destAddr)
	}
	if iouOffer.Expiration != exp {
		t.Errorf("expiration = %d, want %d", iouOffer.Expiration, exp)
	}
}

func TestGetNFTSellOffers_MPTAmount(t *testing.T) {
	svc := newOfferTestService(t)
	ownerAddr, _ := addressFromBytes(t, 0x30)
	nftID := nftIDFromByte(0x51)
	const mptID = "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8"

	offerKey := insertNFTokenOfferEntry(t, svc, ownerAddr, 1, nftID,
		map[string]any{"mpt_issuance_id": mptID, "value": "-9223372036854775807"},
		1, "", nil)
	insertNFTDir(t, svc, nftID, [][32]byte{offerKey}, true)

	result, err := svc.GetNFTSellOffers(t.Context(), nftID, "current", 1, "")
	if err != nil {
		t.Fatalf("GetNFTSellOffers: %v", err)
	}
	if len(result.Offers) != 1 {
		t.Fatalf("expected one sell offer, got %d", len(result.Offers))
	}
	amount, ok := result.Offers[0].Amount.(map[string]string)
	if !ok {
		t.Fatalf("MPT offer amount should be a map, got %T", result.Offers[0].Amount)
	}
	if len(amount) != 2 || amount["mpt_issuance_id"] != mptID || amount["value"] != "-9223372036854775807" {
		t.Fatalf("MPT amount = %+v, want issuance %s and max negative value", amount, mptID)
	}
}

func TestGetNFTBuyOffers_Pagination(t *testing.T) {
	svc := newOfferTestService(t)
	ownerAddr, _ := addressFromBytes(t, 0x30)
	nftID := nftIDFromByte(0x70)

	const total = 3
	keys := make([][32]byte, 0, total)
	for i := 0; i < total; i++ {
		k := insertNFTokenOfferEntry(t, svc, ownerAddr, uint32(i+1), nftID, "1000000", 0, "", nil)
		keys = append(keys, k)
	}
	insertNFTDir(t, svc, nftID, keys, false)

	// Page 1: limit 2 over 3 offers → 2 returned plus a marker.
	page1, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", 2, "")
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1.Offers) != 2 {
		t.Fatalf("page1 expected 2 offers, got %d", len(page1.Offers))
	}
	if page1.Marker == "" {
		t.Fatalf("page1 must emit a marker when more offers remain")
	}

	// Page 2: feed the marker back → remaining offer, no further marker.
	page2, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", 2, page1.Marker)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if page2.Marker != "" {
		t.Errorf("page2 should not emit a marker, got %q", page2.Marker)
	}

	seen := map[string]bool{}
	for _, o := range page1.Offers {
		seen[o.NFTOfferIndex] = true
	}
	for _, o := range page2.Offers {
		seen[o.NFTOfferIndex] = true
	}
	if len(seen) != total {
		t.Fatalf("expected %d distinct offers across pages, got %d", total, len(seen))
	}
}

func TestGetNFTOffers_InvalidMarkers(t *testing.T) {
	svc := newOfferTestService(t)
	ownerAddr, _ := addressFromBytes(t, 0x30)
	nftID := nftIDFromByte(0x80)
	otherNFT := nftIDFromByte(0x90)

	k1 := insertNFTokenOfferEntry(t, svc, ownerAddr, 1, nftID, "1000000", 0, "", nil)
	insertNFTDir(t, svc, nftID, [][32]byte{k1}, false)

	// An offer for a different NFT, not in this directory.
	wrongNFTKey := insertNFTokenOfferEntry(t, svc, ownerAddr, 2, otherNFT, "1000000", 0, "", nil)
	// A well-formed offer for THIS nft but absent from the directory.
	notInDirKey := insertNFTokenOfferEntry(t, svc, ownerAddr, 3, nftID, "1000000", 0, "", nil)

	cases := []struct {
		name   string
		marker string
	}{
		{"non-hex", strings.Repeat("Z", 64)},
		{"wrong-length", "DEADBEEF"},
		{"zero-shorthand", "0"},
		{"missing", strings.Repeat("F", 64)},
		{"wrong-nft", formatHashHex(wrongNFTKey)},
		{"not-in-directory", formatHashHex(notInDirKey)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", 2, tc.marker)
			if !errors.Is(err, svcerr.ErrInvalidMarker) {
				t.Fatalf("marker %q: want ErrInvalidMarker, got %v", tc.marker, err)
			}
		})
	}
}

func TestGetNFTOffersMarkerHintAndEarlyStop(t *testing.T) {
	svc := newOfferTestService(t)
	owner, _ := addressFromBytes(t, 0x30)
	nftID := nftIDFromByte(0xA1)
	rootOffer := insertNFTokenOfferEntry(t, svc, owner, 1, nftID, "100", 0, "", nil)
	markerOffer := insertNFTokenOfferEntryAtNode(t, svc, owner, 2, nftID, "200", 0, "", nil, 1)
	nextOffer := insertNFTokenOfferEntry(t, svc, owner, 3, nftID, "300", 0, "", nil)
	insertNFTDirPages(t, svc, nftID, [][][32]byte{{rootOffer}, {markerOffer, nextOffer}, nil}, false)

	dir := keylet.NFTBuys(nftID)
	// Both skipping the hint and reading past the lookahead offer would reach an unreadable page.
	unreadable := [12]byte{0x11, 0x00, 0x64, 0xff}
	if _, err := state.ParseDirectoryNode(unreadable[:]); err == nil {
		t.Fatal("expected malformed directory page to fail decoding")
	}
	for _, n := range []uint64{0, 2} {
		if err := svc.openLedger.Update(keylet.DirPage(dir.Key, n), unreadable[:]); err != nil {
			t.Fatal(err)
		}
	}

	result, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", 1, formatHashHex(markerOffer))
	if err != nil {
		t.Fatalf("marker hint query: %v", err)
	}
	if len(result.Offers) != 1 || result.Offers[0].NFTOfferIndex != formatHashHex(markerOffer) {
		t.Fatalf("offers = %+v, want marker offer only", result.Offers)
	}
	if result.Marker != formatHashHex(nextOffer) || result.Limit != 1 {
		t.Fatalf("marker = %q limit = %d, want %q and 1", result.Marker, result.Limit, formatHashHex(nextOffer))
	}
}

func TestGetNFTOffersMarkerHintFallsBackToRoot(t *testing.T) {
	svc := newOfferTestService(t)
	owner, _ := addressFromBytes(t, 0x30)
	nftID := nftIDFromByte(0xA2)
	rootOffer := insertNFTokenOfferEntry(t, svc, owner, 1, nftID, "100", 0, "", nil)
	unrelatedOffer := insertNFTokenOfferEntry(t, svc, owner, 2, nftID, "200", 0, "", nil)
	markerOffer := insertNFTokenOfferEntryAtNode(t, svc, owner, 3, nftID, "300", 0, "", nil, 1)
	nextOffer := insertNFTokenOfferEntry(t, svc, owner, 4, nftID, "400", 0, "", nil)

	insertNFTDirPages(t, svc, nftID, [][][32]byte{{rootOffer}, {unrelatedOffer}, {markerOffer, nextOffer}}, false)

	result, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", 1, formatHashHex(markerOffer))
	if err != nil {
		t.Fatalf("fallback marker query: %v", err)
	}
	if len(result.Offers) != 1 || result.Offers[0].NFTOfferIndex != formatHashHex(markerOffer) {
		t.Fatalf("offers = %+v, want marker offer only", result.Offers)
	}
	if result.Marker != formatHashHex(nextOffer) || result.Limit != 1 {
		t.Fatalf("marker = %q limit = %d, want %q and 1", result.Marker, result.Limit, formatHashHex(nextOffer))
	}
}

// TestParseNFTokenOfferForQuery_OwnerDualRead proves the RPC-query parser reads
// the offer owner from rippled-canonical blobs (sfOwner) and still tolerates
// legacy blobs written by pre-fix go-xrpl nodes (sfAccount). Dual-read, single
// canonical write.
func TestParseNFTokenOfferForQuery_OwnerDualRead(t *testing.T) {
	ownerAddr, ownerID := addressFromBytes(t, 0x42)
	tokenID := nftIDFromByte(0x10)

	build := func(ownerField string) []byte {
		t.Helper()
		data, err := binarycodec.EncodeBytes(map[string]any{
			"LedgerEntryType":   "NFTokenOffer",
			ownerField:          ownerAddr,
			"Amount":            "1000000",
			"NFTokenID":         strings.ToUpper(hex.EncodeToString(tokenID[:])),
			"OwnerNode":         "0",
			"NFTokenOfferNode":  "0",
			"Flags":             uint32(1),
			"PreviousTxnID":     strings.Repeat("0", 64),
			"PreviousTxnLgrSeq": uint32(0),
		})
		if err != nil {
			t.Fatalf("encode (%s): %v", ownerField, err)
		}
		return data
	}

	for _, ownerField := range []string{"Owner", "Account"} {
		t.Run(ownerField, func(t *testing.T) {
			offer, err := state.ParseNFTokenOfferLegacy(build(ownerField))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if offer.Owner != ownerID {
				t.Fatalf("owner = %x, want %x", offer.Owner, ownerID)
			}
		})
	}
}

func TestGetNFTOffersMarkerSideBeforeDirectoryWalk(t *testing.T) {
	for _, sell := range []bool{false, true} {
		t.Run(map[bool]string{false: "buy", true: "sell"}[sell], func(t *testing.T) {
			svc := newOfferTestService(t)
			owner, _ := addressFromBytes(t, 0x30)
			nftID := nftIDFromByte(0x10)
			flags := uint32(0)
			if sell {
				flags = 1
			}
			matching := insertNFTokenOfferEntry(t, svc, owner, 1, nftID, "100", flags, "", nil)
			opposite := insertNFTokenOfferEntry(t, svc, owner, 2, nftID, "200", flags^1, "", nil)
			insertNFTDir(t, svc, nftID, [][32]byte{matching, opposite}, sell)
			query := svc.GetNFTBuyOffers
			if sell {
				query = svc.GetNFTSellOffers
			}
			result, err := query(context.Background(), nftID, "current", 2, formatHashHex(matching))
			if err != nil || len(result.Offers) == 0 || result.Offers[0].NFTOfferIndex != formatHashHex(matching) {
				t.Fatalf("same-side marker result=%+v error=%v", result, err)
			}
			if _, err := query(context.Background(), nftID, "current", 2, formatHashHex(opposite)); !errors.Is(err, svcerr.ErrInvalidMarker) {
				t.Fatalf("opposite-side marker: %v", err)
			}
			dir := keylet.NFTBuys(nftID)
			if sell {
				dir = keylet.NFTSells(nftID)
			}
			if err := svc.openLedger.Update(dir, []byte{0x11, 0, 0x64, 255, 255, 255, 255, 255, 255, 255, 255, 255}); err != nil {
				t.Fatal(err)
			}
			if _, err := query(context.Background(), nftID, "current", 2, formatHashHex(opposite)); !errors.Is(err, svcerr.ErrInvalidMarker) {
				t.Fatalf("opposite-side marker must be rejected before unreadable directory: %v", err)
			}
		})
	}
}

func TestGetNFTOffersLimitPagesLikeForEachItemAfter(t *testing.T) {
	svc := newOfferTestService(t)
	owner, _ := addressFromBytes(t, 0x30)
	nftID := nftIDFromByte(0xA0)
	keys := make([][32]byte, 0, 3)
	for seq := uint32(1); seq <= 3; seq++ {
		keys = append(keys, insertNFTokenOfferEntry(t, svc, owner, seq, nftID, "1000000", 0, "", nil))
	}
	insertNFTDir(t, svc, nftID, keys, false)

	tests := []struct {
		name       string
		limit      uint32
		marker     string
		wantOffers [][32]byte
		wantMarker string
		wantLimit  uint32
	}{
		{name: "wrapped reserve returns the first offer only", limit: math.MaxUint32, wantOffers: keys[:1]},
		{name: "marker keeps the full limit", limit: math.MaxUint32, marker: formatHashHex(keys[0]), wantOffers: keys},
		{name: "one below the wrap pages normally", limit: math.MaxUint32 - 1, wantOffers: keys},
		{name: "limit one", limit: 1, wantOffers: keys[:1], wantMarker: formatHashHex(keys[1]), wantLimit: 1},
		{name: "limit one after marker", limit: 1, marker: formatHashHex(keys[0]), wantOffers: keys[:1], wantMarker: formatHashHex(keys[1]), wantLimit: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", tt.limit, tt.marker)
			if err != nil {
				t.Fatalf("GetNFTBuyOffers: %v", err)
			}
			got := make([]string, 0, len(result.Offers))
			for _, offer := range result.Offers {
				got = append(got, offer.NFTOfferIndex)
			}
			want := make([]string, 0, len(tt.wantOffers))
			for _, key := range tt.wantOffers {
				want = append(want, formatHashHex(key))
			}
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("offers = %v, want %v", got, want)
			}
			if result.Marker != tt.wantMarker || result.Limit != tt.wantLimit {
				t.Fatalf("marker = %q limit = %d, want %q %d", result.Marker, result.Limit, tt.wantMarker, tt.wantLimit)
			}
		})
	}
}

func TestGetNFTOffersAllocationDoesNotScaleWithLimit(t *testing.T) {
	svc := newOfferTestService(t)
	owner, _ := addressFromBytes(t, 0x30)
	nftID := nftIDFromByte(0xB0)
	first := insertNFTokenOfferEntry(t, svc, owner, 1, nftID, "1000000", 0, "", nil)
	second := insertNFTokenOfferEntry(t, svc, owner, 2, nftID, "1000000", 0, "", nil)
	insertNFTDir(t, svc, nftID, [][32]byte{first, second}, false)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	result, err := svc.GetNFTBuyOffers(context.Background(), nftID, "current", math.MaxUint32, formatHashHex(first))
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("GetNFTBuyOffers: %v", err)
	}
	if len(result.Offers) != 2 || result.Marker != "" {
		t.Fatalf("offers = %d marker = %q, want 2 offers and no marker", len(result.Offers), result.Marker)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<26 {
		t.Fatalf("allocated %d bytes for two offers", allocated)
	}
}
