package state

import (
	"bytes"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

func TestNFTokenPageURIPresenceRoundTrip(t *testing.T) {
	for _, present := range []bool{false, true} {
		token := map[string]any{"NFTokenID": strings.Repeat("01", 32)}
		if present {
			token["URI"] = ""
		}
		original, err := binarycodec.EncodeBytes(map[string]any{
			"LedgerEntryType":   "NFTokenPage",
			"Flags":             uint32(0),
			"PreviousTxnID":     strings.Repeat("02", 32),
			"PreviousTxnLgrSeq": uint32(123),
			"NFTokens":          []any{map[string]any{"NFToken": token}},
		})
		if err != nil {
			t.Fatal(err)
		}
		page, err := ParseNFTokenPage(original)
		if err != nil {
			t.Fatal(err)
		}
		if page.NFTokens[0].HasURI != present {
			t.Fatalf("URI presence = %v, want %v", page.NFTokens[0].HasURI, present)
		}
		roundTrip, err := SerializeNFTokenPage(page)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(roundTrip, original) {
			t.Fatalf("URI presence %v: round trip changed bytes", present)
		}
	}
}

func nftHexUpper(b []byte) string { return strings.ToUpper(hexEncode(b)) }

func hexEncode(b []byte) string {
	const h = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = h[v>>4]
		out[i*2+1] = h[v&0x0f]
	}
	return string(out)
}

// TestSerializeNFTokenPage_Golden locks the NFTokenPage SLE bytes.
func TestSerializeNFTokenPage_Golden(t *testing.T) {
	page := &NFTokenPageData{
		PreviousPageMin:   [32]byte{0x11, 0x22},
		NextPageMin:       [32]byte{0x33, 0x44},
		PreviousTxnID:     [32]byte{0xaa, 0xbb},
		PreviousTxnLgrSeq: 123,
		NFTokens: []NFTokenData{
			{NFTokenID: [32]byte{0x01, 0x02, 0x03}, URI: "68747470"},
			{NFTokenID: [32]byte{0x0a, 0x0b}},
		},
	}
	got, err := SerializeNFTokenPage(page)
	if err != nil {
		t.Fatalf("SerializeNFTokenPage: %v", err)
	}
	const want = "1100502200000000250000007B55AABB000000000000000000000000000000000000000000000000000000000000501A1122000000000000000000000000000000000000000000000000000000000000501B3344000000000000000000000000000000000000000000000000000000000000FAEC5A0102030000000000000000000000000000000000000000000000000000000000750468747470E1EC5A0A0B000000000000000000000000000000000000000000000000000000000000E1F1"
	if gotHex := nftHexUpper(got); gotHex != want {
		t.Fatalf("byte divergence:\n got=%s\nwant=%s", gotHex, want)
	}
}

// TestSerializeNFTokenOffer_Golden locks the NFTokenOffer SLE bytes for XRP and IOU offers.
func TestSerializeNFTokenOffer_Golden(t *testing.T) {
	var owner [20]byte
	for i := range owner {
		owner[i] = byte(i + 1)
	}
	tokenID := [32]byte{0xde, 0xad, 0xbe, 0xef}
	exp := uint32(700000000)

	xrp, err := SerializeNFTokenOffer(owner, tokenID, entry.AmountValue{Value: "1000000"}, 1, 3, 5, "", nil)
	if err != nil {
		t.Fatalf("SerializeNFTokenOffer(xrp): %v", err)
	}
	const wantXRP = "110037220000000125000000003400000000000000033C00000000000000055500000000000000000000000000000000000000000000000000000000000000005ADEADBEEF000000000000000000000000000000000000000000000000000000006140000000000F424082140102030405060708090A0B0C0D0E0F1011121314"
	if gotHex := nftHexUpper(xrp); gotHex != wantXRP {
		t.Fatalf("offer_xrp byte divergence:\n got=%s\nwant=%s", gotHex, wantXRP)
	}

	iou := entry.AmountValue{Value: "50", Currency: "USD", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}
	full, err := SerializeNFTokenOffer(owner, tokenID, iou, 0, 7, 9, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", &exp)
	if err != nil {
		t.Fatalf("SerializeNFTokenOffer(iou): %v", err)
	}
	const wantIOU = "110037220000000025000000002A29B927003400000000000000073C00000000000000095500000000000000000000000000000000000000000000000000000000000000005ADEADBEEF0000000000000000000000000000000000000000000000000000000061D4D1C37937E080000000000000000000000000005553440000000000B5F762798A53D543A014CAF8B297CFF8F2F937E882140102030405060708090A0B0C0D0E0F10111213148314B5F762798A53D543A014CAF8B297CFF8F2F937E8"
	if gotHex := nftHexUpper(full); gotHex != wantIOU {
		t.Fatalf("offer_iou byte divergence:\n got=%s\nwant=%s", gotHex, wantIOU)
	}
}

func TestParseNFTokenOfferPreservesTypedAmounts(t *testing.T) {
	const owner = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const issuance = "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8"
	for _, format := range []struct {
		ownerField string
		parse      func([]byte) (*NFTokenOfferData, error)
	}{
		{"Owner", ParseNFTokenOffer},
		{"Account", ParseNFTokenOfferLegacy},
	} {
		for _, price := range []struct {
			name   string
			amount any
		}{
			{"XRP", "-100"},
			{"IOU", map[string]any{"currency": "USD", "issuer": owner, "value": "1234567.89"}},
			{"MPT", map[string]any{"mpt_issuance_id": issuance, "value": "-9223372036854775807"}},
		} {
			t.Run(format.ownerField+"/"+price.name, func(t *testing.T) {
				raw, err := binarycodec.EncodeBytes(map[string]any{
					"LedgerEntryType":   "NFTokenOffer",
					format.ownerField:   owner,
					"Amount":            price.amount,
					"NFTokenID":         strings.Repeat("AB", 32),
					"OwnerNode":         "0",
					"NFTokenOfferNode":  "0",
					"Flags":             uint32(1),
					"PreviousTxnID":     strings.Repeat("0", 64),
					"PreviousTxnLgrSeq": uint32(0),
				})
				if err != nil {
					t.Fatal(err)
				}
				offer, err := format.parse(raw)
				if err != nil {
					t.Fatal(err)
				}
				want, err := entry.ParseAmountValue(price.amount)
				if err != nil {
					t.Fatal(err)
				}
				if got := offer.Amount.LedgerValue(); got != want {
					t.Fatalf("offer amount = %+v, want %+v", got, want)
				}
			})
		}
	}
}

func TestNFTokenOfferRawAmountRoundTrip(t *testing.T) {
	const owner = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const issuance = "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8"
	cases := []struct {
		name   string
		amount any
		want   entry.AmountValue
	}{
		{
			name:   "native over cap",
			amount: binarytypes.RawXRPAmount{Drops: uint64(binarytypes.MaxDrops) + 1},
			want:   entry.AmountValue{Value: "100000000000000001"},
		},
		{
			name: "MPT raw magnitude",
			want: entry.AmountValue{Value: "9223372036854775808", MPTIssuanceID: issuance},
			amount: map[string]any{
				"mpt_issuance_id": issuance,
				"value":           binarytypes.RawMPTValue{Magnitude: uint64(1) << 63},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original, err := binarycodec.EncodeDecodedFields(map[string]any{
				"LedgerEntryType":   "NFTokenOffer",
				"Owner":             owner,
				"Amount":            tc.amount,
				"NFTokenID":         strings.Repeat("AB", 32),
				"OwnerNode":         "0",
				"NFTokenOfferNode":  "0",
				"Flags":             uint32(1),
				"PreviousTxnID":     strings.Repeat("0", 64),
				"PreviousTxnLgrSeq": uint32(0),
			})
			if err != nil {
				t.Fatal(err)
			}
			var decoded entry.NFTokenOffer
			if err := decoded.Decode(original); err != nil {
				t.Fatal(err)
			}
			if got, err := decoded.GetAmount(); err != nil || got != tc.want {
				t.Fatalf("GetAmount() = %+v, %v; want %+v", got, err, tc.want)
			}
			previous := make(map[string]any)
			decoded.EmitPreviousFields(&decoded, previous)
			if _, changed := previous["Amount"]; changed {
				t.Fatal("unchanged offer price appeared in PreviousFields")
			}
			offer, err := ParseNFTokenOffer(original)
			if err != nil {
				t.Fatal(err)
			}
			roundTrip, err := SerializeNFTokenOfferFromAmount(
				offer.Owner, offer.NFTokenID, offer.Amount, offer.Flags,
				offer.OwnerNode, offer.NFTokenOfferNode, "", nil,
			)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(roundTrip, original) {
				t.Fatalf("raw amount round trip changed bytes:\n got=%s\nwant=%s", nftHexUpper(roundTrip), nftHexUpper(original))
			}
		})
	}
}

func TestSerializeNFTokenOfferKeepsTypedAmountValidation(t *testing.T) {
	var owner [20]byte
	_, err := SerializeNFTokenOffer(owner, [32]byte{1}, entry.AmountValue{Value: "100000000000000001"}, 0, 0, 0, "", nil)
	if err == nil {
		t.Fatal("SerializeNFTokenOffer accepted an over-cap typed XRP amount")
	}
}
