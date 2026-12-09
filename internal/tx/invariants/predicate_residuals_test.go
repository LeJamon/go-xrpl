package invariants

// predicate_residuals_test.go — tests for the checker-predicate fixes in
// issue #857: NoBadOffers sign-aware parsing (zero acceptable, negative bad),
// TransfersNotFrozen without the same-issuer skip, ValidAMM create tolerance,
// and hard-fail-on-parse-error hygiene across the affected checkers.

import (
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

func offerSLE(t *testing.T, takerPays, takerGets any) []byte {
	t.Helper()
	hexStr, err := binarycodec.Encode(map[string]any{
		"LedgerEntryType":   "Offer",
		"Account":           addrHolderA,
		"Sequence":          uint32(1),
		"TakerPays":         takerPays,
		"TakerGets":         takerGets,
		"BookDirectory":     "0000000000000000000000000000000000000000000000000000000000000000",
		"BookNode":          "0",
		"OwnerNode":         "0",
		"Flags":             uint32(0),
		"PreviousTxnID":     "0000000000000000000000000000000000000000000000000000000000000000",
		"PreviousTxnLgrSeq": uint32(0),
	})
	if err != nil {
		t.Fatalf("binarycodec.Encode: %v", err)
	}
	b, err := hex.DecodeString(hexStr)
	if err != nil {
		t.Fatalf("hex.DecodeString: %v", err)
	}
	return b
}

func usdAmount(value string) map[string]any {
	return map[string]any{"currency": "USD", "issuer": addrIssuer, "value": value}
}

func mptOfferAmount(value string) map[string]any {
	return map[string]any{
		"mpt_issuance_id": "00000001B5F762798A53D543A014CAF8B297CFF8F2F937E8",
		"value":           value,
	}
}

// TestNoBadOffers_ZeroAmountsAccepted: rippled's isBad accepts zero amounts; an
// offer with zero XRP on one side and an IOU on the other must NOT trip the
// invariant (the old code raised a false tecINVARIANT_FAILED here).
// Reference: rippled InvariantCheck.cpp:228-245.
func TestNoBadOffers_ZeroAmountsAccepted(t *testing.T) {
	entries := []InvariantEntry{{
		EntryType: entry.TypeOffer,
		After:     offerSLE(t, "0", usdAmount("5")),
	}}
	if v := checkNoBadOffers(entries); v != nil {
		t.Fatalf("zero-XRP offer must be accepted, got violation %v", v)
	}

	// Zero on the IOU side is equally acceptable.
	entries = []InvariantEntry{{
		EntryType: entry.TypeOffer,
		After:     offerSLE(t, "1000000", usdAmount("0")),
	}}
	if v := checkNoBadOffers(entries); v != nil {
		t.Fatalf("zero-IOU offer must be accepted, got violation %v", v)
	}
}

// TestNoBadOffers_NegativeXRP: a negative native amount is produced by clearing
// the sign bit (bit 62) of the serialized TakerGets. rippled flags pays<0 ||
// gets<0; the old sign-masking parser was blind to it.
// Reference: rippled InvariantCheck.cpp:230-234.
func TestNoBadOffers_NegativeXRP(t *testing.T) {
	blob := offerSLE(t, usdAmount("5"), "1000000")
	negateNativeAmount(t, blob)

	entries := []InvariantEntry{{EntryType: entry.TypeOffer, After: blob}}
	if v := checkNoBadOffers(entries); v == nil {
		t.Fatal("expected NoBadOffers violation for negative XRP TakerGets")
	} else if v.Name != "NoBadOffers" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

// TestNoBadOffers_NegativeIOU: a negative IOU amount (encodable directly) on a
// leg must trip the invariant. The old parser skipped IOU amounts entirely.
// Reference: rippled InvariantCheck.cpp:230-234.
func TestNoBadOffers_NegativeIOU(t *testing.T) {
	entries := []InvariantEntry{{
		EntryType: entry.TypeOffer,
		After:     offerSLE(t, usdAmount("-5"), "1000000"),
	}}
	if v := checkNoBadOffers(entries); v == nil {
		t.Fatal("expected NoBadOffers violation for negative IOU TakerPays")
	} else if v.Name != "NoBadOffers" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

// TestNoBadOffers_XRPForXRP: an offer native on both sides is still forbidden,
// even when both magnitudes are positive.
// Reference: rippled InvariantCheck.cpp:237.
func TestNoBadOffers_XRPForXRP(t *testing.T) {
	entries := []InvariantEntry{{
		EntryType: entry.TypeOffer,
		After:     offerSLE(t, "1000000", "2000000"),
	}}
	if v := checkNoBadOffers(entries); v == nil {
		t.Fatal("expected NoBadOffers violation for XRP-for-XRP offer")
	}
}

func TestNoBadOffers_MPTIsNotXRP(t *testing.T) {
	entries := []InvariantEntry{{
		EntryType: entry.TypeOffer,
		After:     offerSLE(t, "1000000", mptOfferAmount("5")),
	}}
	if v := checkNoBadOffers(entries); v != nil {
		t.Fatalf("positive XRP/MPT offer must be accepted, got violation %v", v)
	}

	entries[0].After = offerSLE(t, "1000000", mptOfferAmount("-5"))
	if v := checkNoBadOffers(entries); v == nil {
		t.Fatal("expected NoBadOffers violation for negative MPT TakerGets")
	}
}

// TestNoBadOffers_ParseFailure: a corrupt Offer SLE must fail the invariant
// rather than silently continuing.
func TestNoBadOffers_ParseFailure(t *testing.T) {
	entries := []InvariantEntry{{EntryType: entry.TypeOffer, After: []byte{0x01}}}
	if v := checkNoBadOffers(entries); v == nil {
		t.Fatal("expected NoBadOffers violation for unparseable Offer SLE")
	} else if v.Name != "NoBadOffers" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

// negateNativeAmount clears the sign bit on the first native (XRP) Amount field
// in an SLE blob, turning a positive drops value into a negative one. The walker
// yields a sub-slice of the backing array, so mutating it mutates data in place.
func negateNativeAmount(t *testing.T, data []byte) {
	t.Helper()
	found := false
	err := state.WalkFields(data, func(f state.Field) error {
		if f.TypeCode != 6 || len(f.Value) < 8 || f.Value[0]&0x80 != 0 {
			return nil // not a native Amount
		}
		raw := binary.BigEndian.Uint64(f.Value[:8])
		raw &^= 0x4000000000000000 // clear sign bit → negative
		binary.BigEndian.PutUint64(f.Value[:8], raw)
		found = true
		return errStopWalk
	})
	if err != nil && err != errStopWalk {
		t.Fatalf("negateNativeAmount: could not walk SLE: %v", err)
	}
	if !found {
		t.Fatal("negateNativeAmount: no native Amount field found")
	}
}

// TestTransfersNotFrozen_SameIssuerLineEnforced: a frozen transfer routed
// through an issuer whose trust lines were once skipped by the (now removed)
// LowLimit.Issuer==HighLimit.Issuer guard is now caught. The lines here use
// distinct low/high issuers — the shape every RippleState actually serializes
// to — and a global freeze must trip the checker.
func TestTransfersNotFrozen_SameIssuerLineEnforced(t *testing.T) {
	rules := amendment.AllSupportedRules()
	tx := stubTx{txType: protocol.TxTypePayment}

	frozen := frozenTransferEntries(t, state.LsfGlobalFreeze)
	if v := checkTransfersNotFrozen(tx, frozen, stubView{}, rules); v == nil {
		t.Fatal("expected TransfersNotFrozen violation now that the same-issuer skip is gone")
	} else if v.Name != "TransfersNotFrozen" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

// TestTransfersNotFrozen_ParseFailure: a corrupt RippleState in the entry set
// fails the invariant when enforcing, and is ignored when not enforcing
// (matching the checker's amendment-gated enforcement model).
func TestTransfersNotFrozen_ParseFailure(t *testing.T) {
	tx := stubTx{txType: protocol.TxTypePayment}
	corrupt := mustEncode(t, map[string]any{"LedgerEntryType": "RippleState"})
	corrupt = append(corrupt, 0xFF) // trailing junk → ParseRippleState fails
	entries := []InvariantEntry{{EntryType: entry.TypeRippleState, After: corrupt}}

	if v := checkTransfersNotFrozen(tx, entries, stubView{}, amendment.AllSupportedRules()); v == nil {
		t.Fatal("expected TransfersNotFrozen violation for unparseable RippleState (enforcing)")
	}
	if v := checkTransfersNotFrozen(tx, entries, stubView{}, amendment.EmptyRules()); v != nil {
		t.Fatalf("deep freeze disabled: unexpected violation %v", v)
	}
}

// ammPoolView returns AMM-account holdings keyed by keylet: the AMM
// AccountRoot (XRP side) and the AMM↔issuer trust line (USD side).
type ammPoolView struct {
	stubView
	entries map[[32]byte][]byte
}

func (v ammPoolView) Read(k keylet.Keylet) ([]byte, error) { return v.entries[k.Key], nil }

func TestAMMAccountHoldsForInvariantReadsMPTBalance(t *testing.T) {
	ammID, err := state.DecodeAccountID(addrHolderA)
	if err != nil {
		t.Fatal(err)
	}
	issuerID, err := state.DecodeAccountID(addrIssuer)
	if err != nil {
		t.Fatal(err)
	}
	id := keylet.MakeMPTID(7, issuerID)
	holding, err := state.SerializeMPToken(&state.MPTokenData{
		Account:           ammID,
		MPTokenIssuanceID: id,
		MPTAmount:         125,
	})
	if err != nil {
		t.Fatal(err)
	}
	view := ammPoolView{entries: map[[32]byte][]byte{
		keylet.Account(ammID).Key: mustSerializeAccount(t, &state.AccountRoot{
			Account: addrHolderA,
			Balance: 999,
		}),
		keylet.MPTokenByID(id, ammID).Key: holding,
	}}

	got := ammAccountHoldsForInvariant(view, ammID, Asset{MPTIssuanceID: hex.EncodeToString(id[:])})
	raw, ok := got.MPTRaw()
	if !ok || raw != 125 {
		t.Fatalf("MPT AMM holding = (%d, %t), want (125, true)", raw, ok)
	}
}

// ammCreateTx supplies the two pool assets for finalizeAMMCreate (XRP + USD).
type ammCreateTx struct {
	stubTx
}

func (t ammCreateTx) GetAmountAsset() Asset { return Asset{Currency: "XRP"} }
func (t ammCreateTx) GetAmount2Asset() Asset {
	return Asset{Currency: "USD", Issuer: addrIssuer}
}

func fundedAMMPoolView(t *testing.T) ammPoolView {
	t.Helper()
	ammID, err := state.DecodeAccountID(addrHolderA)
	if err != nil {
		t.Fatalf("DecodeAccountID: %v", err)
	}
	issuerID, err := state.DecodeAccountID(addrIssuer)
	if err != nil {
		t.Fatalf("DecodeAccountID: %v", err)
	}

	acctBlob := mustSerializeAccount(t, &state.AccountRoot{
		Account: addrHolderA, Balance: 25_000_000, Sequence: 1,
	})

	ammIsLow := state.CompareAccountIDs(ammID, issuerID) < 0
	bal, _ := state.NewIssuedAmountFromDecimalString("250000000", "USD", state.AccountOneAddress)
	if !ammIsLow {
		bal = bal.Negate()
	}
	low, high := addrHolderA, addrIssuer
	if !ammIsLow {
		low, high = addrIssuer, addrHolderA
	}
	lowLimitAmt, _ := state.NewIssuedAmountFromDecimalString("0", "USD", low)
	highLimitAmt, _ := state.NewIssuedAmountFromDecimalString("0", "USD", high)
	rsBlob, err := state.SerializeRippleState(&state.RippleState{
		Balance:   bal,
		LowLimit:  lowLimitAmt,
		HighLimit: highLimitAmt,
		Flags:     state.LsfAMMNode,
	})
	if err != nil {
		t.Fatalf("SerializeRippleState: %v", err)
	}

	return ammPoolView{entries: map[[32]byte][]byte{
		keylet.Account(ammID).Key:               acctBlob,
		keylet.Line(ammID, issuerID, "USD").Key: rsBlob,
	}}
}

type ammBidTx struct{ stubTx }

func (ammBidTx) GetAMMAsset() Asset  { return Asset{Currency: "XRP"} }
func (ammBidTx) GetAMMAsset2() Asset { return Asset{Currency: "USD", Issuer: addrIssuer} }

func TestAMMBidFloorAfterSupplyCheck(t *testing.T) {
	rules := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_5_0})
	bid := ammBidTx{stubTx{txType: protocol.TxTypeAMMBid}}
	view := fundedAMMPoolView(t)
	for _, tc := range []struct {
		before        string
		wantViolation bool
	}{
		{before: "2", wantViolation: true},
		{before: "0.5", wantViolation: false},
	} {
		entries := []InvariantEntry{{
			EntryType: entry.TypeAMM,
			Before:    ammSLE(t, addrHolderA, tc.before),
			After:     ammSLE(t, addrHolderA, "1"),
		}}
		v := checkValidAMM(bid, TesSUCCESS, entries, view, rules)
		if (v != nil) != tc.wantViolation {
			t.Errorf("supply %s -> 1: violation = %v, want violation %t", tc.before, v, tc.wantViolation)
		}
	}
}

func TestValidAMM_CreateRequiresExactLPTokenBalance(t *testing.T) {
	rules := amendment.AllSupportedRules()
	tx := ammCreateTx{stubTx: stubTx{txType: protocol.TxTypeAMMCreate}}

	view := fundedAMMPoolView(t)

	exact := []InvariantEntry{{EntryType: entry.TypeAMM, After: ammSLE(t, addrHolderA, "79056941.50420948")}}
	if v := checkValidAMM(tx, TesSUCCESS, exact, view, rules); v != nil {
		t.Fatalf("exact LP token balance rejected: %v", v)
	}

	ulpDrift := []InvariantEntry{{EntryType: entry.TypeAMM, After: ammSLE(t, addrHolderA, "79056941.50420947")}}
	if v := checkValidAMM(tx, TesSUCCESS, ulpDrift, view, rules); v == nil {
		t.Fatal("expected ValidAMM violation for one-ULP LP-token mismatch")
	}

	gross := []InvariantEntry{{EntryType: entry.TypeAMM, After: ammSLE(t, addrHolderA, "80000000")}}
	if v := checkValidAMM(tx, TesSUCCESS, gross, view, rules); v == nil {
		t.Fatal("expected ValidAMM violation for a gross LP-token mismatch")
	} else if v.Name != "ValidAMM" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

// corruptRippleState returns a blob whose LedgerEntryType header decodes as
// RippleState but whose body is too short for ParseRippleState to succeed.
func corruptRippleState(t *testing.T) []byte {
	t.Helper()
	return append(mustEncode(t, map[string]any{"LedgerEntryType": "RippleState"}), 0xFF)
}

// TestParseError_HardFails verifies the parse-error hygiene fixes: an
// unparseable SLE in an affected node set fails the invariant instead of being
// silently skipped. The basic.go checkers already follow this rule; these
// checkers now match.
func TestParseError_HardFails(t *testing.T) {
	rsBad := corruptRippleState(t)
	acctBad := []byte{0x01} // too short for ParseAccountRoot

	t.Run("NoXRPTrustLines", func(t *testing.T) {
		entries := []InvariantEntry{{EntryType: entry.TypeRippleState, After: rsBad}}
		if v := checkNoXRPTrustLines(entries, nil); v == nil {
			t.Fatal("expected NoXRPTrustLines violation for unparseable RippleState")
		}
	})

	t.Run("NoDeepFreeze", func(t *testing.T) {
		entries := []InvariantEntry{{EntryType: entry.TypeRippleState, After: rsBad}}
		if v := checkNoDeepFreezeTrustLinesWithoutFreeze(entries, nil); v == nil {
			t.Fatal("expected NoDeepFreezeTrustLinesWithoutFreeze violation for unparseable RippleState")
		}
	})

	t.Run("NFTokenCountTracking", func(t *testing.T) {
		entries := []InvariantEntry{{EntryType: entry.TypeAccountRoot, After: acctBad}}
		if v := checkNFTokenCountTracking("Payment", TesSUCCESS, entries); v == nil {
			t.Fatal("expected NFTokenCountTracking violation for unparseable AccountRoot")
		}
	})

	t.Run("ValidClawback", func(t *testing.T) {
		amount, _ := state.NewIssuedAmountFromDecimalString("1", "USD", addrHolderA)
		tx := clawbackTx{
			account: addrIssuer,
			amount:  amount,
		}
		entries := []InvariantEntry{{EntryType: entry.TypeRippleState, Before: rsBad, After: rsBad}}
		if v := checkValidClawback(tx, TesSUCCESS, entries, lineView{line: rsBad}, nil); v == nil {
			t.Fatal("expected ValidClawback violation for unparseable trust line")
		}
	})

	t.Run("ValidPermissionedDomain", func(t *testing.T) {
		pdBad := append(mustEncode(t, map[string]any{"LedgerEntryType": "PermissionedDomain"}), 0xFF)
		entries := []InvariantEntry{{EntryType: entry.TypePermissionedDomain, After: pdBad}}
		if v := checkValidPermissionedDomain(stubTx{txType: protocol.TxTypePermissionedDomainSet}, TesSUCCESS, entries, nil); v == nil {
			t.Fatal("expected ValidPermissionedDomain violation for unparseable PermissionedDomain")
		}
	})

	t.Run("ValidPermissionedDEX", func(t *testing.T) {
		offerBad := append(mustEncode(t, map[string]any{"LedgerEntryType": "Offer"}), 0xFF)
		entries := []InvariantEntry{{EntryType: entry.TypeOffer, After: offerBad}}
		tx := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}}
		if v := checkValidPermissionedDEX(tx, TesSUCCESS, entries, existsView{exists: true}, nil); v == nil {
			t.Fatal("expected ValidPermissionedDEX violation for unparseable Offer")
		}
	})
}
