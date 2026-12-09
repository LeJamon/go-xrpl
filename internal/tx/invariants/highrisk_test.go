package invariants

// highrisk_test.go — dedicated trip/satisfy tests for the six high-risk
// invariants that were previously only registered in CheckInvariants but never
// exercised by a unit test: TransfersNotFrozen, ValidAMM (semantic finalize
// paths), ValidClawback, ValidMPTIssuance, ValidNFTokenPage and
// ValidPermissionedDEX. Reference: issue #623.

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// Distinct, round-trippable test addresses (re-used across the file).
const (
	addrIssuer  = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
	addrHolderA = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	addrHolderB = "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn"
)

// mustEncode encodes a JSON-shaped SLE map to its binary form via the codec.
func mustEncode(t *testing.T, obj map[string]any) []byte {
	t.Helper()
	hexStr, err := binarycodec.Encode(obj)
	if err != nil {
		t.Fatalf("binarycodec.Encode: %v", err)
	}
	b, err := hex.DecodeString(hexStr)
	if err != nil {
		t.Fatalf("hex.DecodeString: %v", err)
	}
	return b
}

// acctEntry builds an AccountRoot InvariantEntry (used to seed possible
// issuers for the frozen-transfer checker).
func acctEntry(t *testing.T, addr string, flags uint32) InvariantEntry {
	t.Helper()
	b := mustSerializeAccount(t, &state.AccountRoot{
		Account: addr, Balance: 1_000_000, Sequence: 1, Flags: flags,
	})
	return InvariantEntry{EntryType: entry.TypeAccountRoot, After: b}
}

// frozenLine builds a RippleState InvariantEntry between low and high accounts
// whose Balance moves from beforeVal to afterVal (in the low account's terms).
func frozenLine(t *testing.T, low, high, beforeVal, afterVal string, flags uint32) InvariantEntry {
	t.Helper()
	mk := func(val string) []byte {
		balanceAmt, _ := state.NewIssuedAmountFromDecimalString(val, "USD", state.AccountOneAddress)
		lowLimitAmt, _ := state.NewIssuedAmountFromDecimalString("1000", "USD", low)
		highLimitAmt, _ := state.NewIssuedAmountFromDecimalString("1000", "USD", high)
		rs := &state.RippleState{
			Balance:   balanceAmt,
			LowLimit:  lowLimitAmt,
			HighLimit: highLimitAmt,
			Flags:     flags,
		}
		b, err := state.SerializeRippleState(rs)
		if err != nil {
			t.Fatalf("SerializeRippleState: %v", err)
		}
		return b
	}
	return InvariantEntry{EntryType: entry.TypeRippleState, Before: mk(beforeVal), After: mk(afterVal)}
}

// frozenTransferEntries models a USD transfer routed through addrIssuer: holder
// A sends (balance 10→5) and holder B receives (balance 10→15). The issuer
// carries issuerFlags so callers can toggle a global freeze.
func frozenTransferEntries(t *testing.T, issuerFlags uint32) []InvariantEntry {
	t.Helper()
	return []InvariantEntry{
		acctEntry(t, addrIssuer, issuerFlags),
		acctEntry(t, addrHolderA, 0),
		acctEntry(t, addrHolderB, 0),
		frozenLine(t, addrHolderA, addrIssuer, "10", "5", 0),
		frozenLine(t, addrHolderB, addrIssuer, "10", "15", 0),
	}
}

func TestFrozenAccountHoldingTwoIssuers(t *testing.T) {
	entries := []InvariantEntry{
		acctEntry(t, addrIssuer, state.LsfGlobalFreeze), acctEntry(t, addrHolderA, 0), acctEntry(t, addrHolderB, 0),
		frozenLine(t, addrIssuer, addrHolderA, "10", "5", 0), frozenLine(t, addrIssuer, addrHolderB, "2", "7", 0),
	}
	check := func(rules *amendment.Rules) *InvariantViolation {
		return checkTransfersNotFrozen(stubTx{txType: protocol.TxTypePayment}, entries, stubView{}, rules)
	}
	historical := amendment.NewRules([][32]byte{amendment.FeatureDeepFreeze})
	active := amendment.NewRules([][32]byte{amendment.FeatureDeepFreeze, amendment.FeatureFixCleanup3_5_0})
	if check(historical) == nil || check(active) != nil {
		t.Fatal("holder-only group did not follow its activation boundary")
	}
	entries[3] = frozenLine(t, addrIssuer, addrHolderA, "0", "-5", 0)
	if check(active) == nil {
		t.Fatal("transfer through an issuer omitted its receiving leg")
	}
}

// TestTransfersNotFrozen_GlobalFreeze: funds flowing through a globally frozen
// issuer (both a sender and a receiver on its currency) must trip
// TransfersNotFrozen once featureDeepFreeze is enabled.
// Reference: rippled InvariantCheck.cpp TransfersNotFrozen (lines 652-926).
func TestTransfersNotFrozen_GlobalFreeze(t *testing.T) {
	rules := amendment.AllSupportedRules() // DeepFreeze enabled → enforced
	tx := stubTx{txType: protocol.TxTypePayment}

	frozen := frozenTransferEntries(t, state.LsfGlobalFreeze)
	if v := checkTransfersNotFrozen(tx, frozen, stubView{}, rules); v == nil {
		t.Fatal("expected TransfersNotFrozen violation for transfer through a globally frozen issuer")
	} else if v.Name != "TransfersNotFrozen" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}

	// Same flows, issuer not frozen → permitted.
	unfrozen := frozenTransferEntries(t, 0)
	if v := checkTransfersNotFrozen(tx, unfrozen, stubView{}, rules); v != nil {
		t.Fatalf("unfrozen issuer: unexpected violation %v", v)
	}
}

// TestTransfersNotFrozen_AmendmentGate: with featureDeepFreeze disabled the
// checker never enforces, even for a globally frozen issuer.
// Reference: rippled InvariantCheck.cpp lines 706-707.
func TestTransfersNotFrozen_AmendmentGate(t *testing.T) {
	rules := amendment.EmptyRules() // DeepFreeze disabled → not enforced
	tx := stubTx{txType: protocol.TxTypePayment}

	frozen := frozenTransferEntries(t, state.LsfGlobalFreeze)
	if v := checkTransfersNotFrozen(tx, frozen, stubView{}, rules); v != nil {
		t.Fatalf("deep freeze disabled: unexpected violation %v", v)
	}
}

// ammSLE builds an AMM ledger entry carrying the two soeREQUIRED fields the
// invariant reads: Account and LPTokenBalance.
func ammSLE(t *testing.T, account, lptValue string) []byte {
	t.Helper()
	return mustEncode(t, map[string]any{
		"LedgerEntryType": "AMM",
		"Account":         account,
		"LPTokenBalance": map[string]any{
			"currency": "USD", "issuer": account, "value": lptValue,
		},
		"Asset":     map[string]any{"currency": "XRP"},
		"Asset2":    map[string]any{"currency": "USD", "issuer": addrIssuer},
		"OwnerNode": "0",
		"Flags":     uint32(0),
	})
}

// TestValidAMM_VoteMustNotChangePool: AMMVote may not move LP tokens or the
// pool; a changed LPTokenBalance must trip ValidAMM under fixAMMv1_3.
// Reference: rippled InvariantCheck.cpp finalizeVote (lines 1774-1790).
func TestValidAMM_VoteMustNotChangePool(t *testing.T) {
	rules := amendment.AllSupportedRules() // fixAMMv1_3 enabled → enforced
	tx := stubTx{txType: protocol.TxTypeAMMVote}

	changed := []InvariantEntry{{
		EntryType: entry.TypeAMM,
		Before:    ammSLE(t, addrIssuer, "1000"),
		After:     ammSLE(t, addrIssuer, "2000"),
	}}
	if v := checkValidAMM(tx, TesSUCCESS, changed, stubView{}, rules); v == nil {
		t.Fatal("expected ValidAMM violation: AMMVote changed LP tokens")
	} else if v.Name != "ValidAMM" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}

	unchanged := []InvariantEntry{{
		EntryType: entry.TypeAMM,
		Before:    ammSLE(t, addrIssuer, "1000"),
		After:     ammSLE(t, addrIssuer, "1000"),
	}}
	if v := checkValidAMM(tx, TesSUCCESS, unchanged, stubView{}, rules); v != nil {
		t.Fatalf("AMMVote with unchanged LP tokens: unexpected violation %v", v)
	}

	// Amendment gate: with fixAMMv1_3 off the same change is not enforced.
	if v := checkValidAMM(tx, TesSUCCESS, changed, stubView{}, amendment.EmptyRules()); v != nil {
		t.Fatalf("fixAMMv1_3 disabled: unexpected violation %v", v)
	}
}

// TestValidAMM_VoteRejectsLPTokenIssueChange: an LP token whose numeric value is
// unchanged but whose issue (currency/issuer) changed must still trip ValidAMM —
// rippled's STAmount != compares the issue, not just the magnitude.
// Reference: rippled InvariantCheck.cpp finalizeVote (line 1776).
func TestValidAMM_VoteRejectsLPTokenIssueChange(t *testing.T) {
	rules := amendment.AllSupportedRules()
	tx := stubTx{txType: protocol.TxTypeAMMVote}

	before := ammSLE(t, addrIssuer, "1000")
	after := mustEncode(t, map[string]any{
		"LedgerEntryType": "AMM",
		"Account":         addrIssuer,
		"LPTokenBalance": map[string]any{
			"currency": "USD", "issuer": addrHolderA, "value": "1000",
		},
		"Asset":     map[string]any{"currency": "XRP"},
		"Asset2":    map[string]any{"currency": "USD", "issuer": addrIssuer},
		"OwnerNode": "0",
		"Flags":     uint32(0),
	})
	changed := []InvariantEntry{{EntryType: entry.TypeAMM, Before: before, After: after}}
	if v := checkValidAMM(tx, TesSUCCESS, changed, stubView{}, rules); v == nil {
		t.Fatal("expected ValidAMM violation: LP token issue changed at constant value")
	} else if v.Name != "ValidAMM" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

func TestValidAMM_VoteDetectsMPTPoolChange(t *testing.T) {
	rules := amendment.NewRules([][32]byte{amendment.FeatureFixAMMv1_3})
	accountID, err := state.DecodeAccountID(addrHolderA)
	if err != nil {
		t.Fatal(err)
	}
	token, err := state.SerializeMPToken(&state.MPTokenData{
		Account: accountID,
		Flags:   entry.LsfMPTAMM,
	})
	if err != nil {
		t.Fatal(err)
	}
	changes := []InvariantEntry{{EntryType: entry.TypeMPToken, After: token}}
	if v := checkValidAMM(stubTx{txType: protocol.TxTypeAMMVote}, TesSUCCESS, changes, stubView{}, rules); v == nil {
		t.Fatal("expected ValidAMM violation: AMMVote changed MPT pool holding")
	}
}

func TestValidAMM_VoteDetectsPresentZeroAMMID(t *testing.T) {
	rules := amendment.NewRules([][32]byte{amendment.FeatureFixAMMv1_3})
	zero := strings.Repeat("0", 64)
	account := mustEncode(t, map[string]any{
		"LedgerEntryType":   "AccountRoot",
		"Account":           addrHolderA,
		"Balance":           "0",
		"Sequence":          uint32(0),
		"OwnerCount":        uint32(0),
		"Flags":             uint32(0),
		"AMMID":             zero,
		"PreviousTxnID":     zero,
		"PreviousTxnLgrSeq": uint32(0),
	})
	entries := []InvariantEntry{{EntryType: entry.TypeAccountRoot, After: account}}
	if v := checkValidAMM(stubTx{txType: protocol.TxTypeAMMVote}, TesSUCCESS, entries, stubView{}, rules); v == nil {
		t.Fatal("present zero AMMID did not mark the AMM pool changed")
	}
}

// TestValidAMM_DeleteMustRemoveObject: a successful AMMDelete that leaves the
// AMM object behind must trip ValidAMM; a delete that removes it satisfies.
// Reference: rippled InvariantCheck.cpp finalizeDelete (lines 1864-1880).
func TestValidAMM_DeleteMustRemoveObject(t *testing.T) {
	rules := amendment.AllSupportedRules()
	tx := stubTx{txType: protocol.TxTypeAMMDelete}

	stillThere := []InvariantEntry{{EntryType: entry.TypeAMM, After: ammSLE(t, addrIssuer, "1000")}}
	if v := checkValidAMM(tx, TesSUCCESS, stillThere, stubView{}, rules); v == nil {
		t.Fatal("expected ValidAMM violation: AMM object not deleted on AMMDelete")
	} else if v.Name != "ValidAMM" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}

	// A cleanup-gated AMMDelete may only erase an AMM whose LP balance was zero.
	removed := []InvariantEntry{{
		EntryType: entry.TypeAMM,
		Before:    ammSLE(t, addrIssuer, "0"),
		IsDelete:  true,
	}}
	if v := checkValidAMM(tx, TesSUCCESS, removed, stubView{}, rules); v != nil {
		t.Fatalf("AMM deleted cleanly: unexpected violation %v", v)
	}
}

func TestValidAMM_LastWithdrawDeletionBeforeCleanup(t *testing.T) {
	rules := amendment.NewRules([][32]byte{amendment.FeatureFixAMMv1_3})
	removed := []InvariantEntry{{
		EntryType: entry.TypeAMM,
		Before:    ammSLE(t, addrIssuer, "0"),
		IsDelete:  true,
	}}
	if v := checkValidAMM(stubTx{txType: protocol.TxTypeAMMWithdraw}, TesSUCCESS, removed, stubView{}, rules); v != nil {
		t.Fatalf("last withdraw with cleanup disabled: unexpected violation %v", v)
	}
}

// clawbackTx is a Clawback transaction stub exposing Account and Amount so the
// holder-balance branch of ValidClawback can run.
type clawbackTx struct {
	account string
	holder  string
	amount  Amount
}

func (t clawbackTx) TxType() TxType                   { return protocol.TxTypeClawback }
func (t clawbackTx) TxAccount() string                { return t.account }
func (t clawbackTx) TxHasField(string) bool           { return false }
func (t clawbackTx) Flatten() (map[string]any, error) { return map[string]any{}, nil }
func (t clawbackTx) ClawbackAmount() Amount           { return t.amount }
func (t clawbackTx) ClawbackHolder() string           { return t.holder }

// lineView returns the same trust-line bytes for every Read, enough for the
// single accountHolds() lookup ValidClawback performs.
type lineView struct {
	stubView
	line []byte
}

func (v lineView) Read(k keylet.Keylet) ([]byte, error) { return v.line, nil }

// TestValidClawback_TooManyEntries: on success a Clawback may touch at most one
// trust line and one MPToken; more than one of either trips ValidClawback.
// Reference: rippled InvariantCheck.cpp ValidClawback (lines 1288-1362).
func TestValidClawback_TooManyEntries(t *testing.T) {
	tx := stubTx{txType: protocol.TxTypeClawback}
	line := clawbackLine(t, 1)

	twoLines := []InvariantEntry{
		{Key: [32]byte{1}, EntryType: entry.TypeRippleState, Before: line},
		{Key: [32]byte{2}, EntryType: entry.TypeRippleState, Before: line},
	}
	if v := checkValidClawback(tx, TesSUCCESS, twoLines, stubView{}, nil); v == nil {
		t.Fatal("expected ValidClawback violation: more than one trustline changed")
	} else if v.Name != "ValidClawback" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}

	issuer, err := state.DecodeAccountID(addrIssuer)
	if err != nil {
		t.Fatalf("DecodeAccountID: %v", err)
	}
	id := keylet.MakeMPTID(1, issuer)
	value := uint64(1)
	twoMPTokens := []InvariantEntry{
		clawbackMPTEntry(t, addrHolderA, id, &value, nil),
		clawbackMPTEntry(t, addrHolderB, id, &value, nil),
	}
	if v := checkValidClawback(tx, TesSUCCESS, twoMPTokens, stubView{}, nil); v == nil {
		t.Fatal("expected ValidClawback violation: more than one mptoken changed")
	}

	// Exactly one trust line and no Amount provider: the ==1 branch skips the
	// balance check and the invariant is satisfied.
	oneLine := []InvariantEntry{{EntryType: entry.TypeRippleState, Before: line}}
	if v := checkValidClawback(tx, TesSUCCESS, oneLine, stubView{}, nil); v != nil {
		t.Fatalf("single trustline: unexpected violation %v", v)
	}
}

// TestValidClawback_ChangesOnFailure: a failed Clawback must not have modified
// any trust line or MPToken.
// Reference: rippled InvariantCheck.cpp lines 1344-1361.
func TestValidClawback_ChangesOnFailure(t *testing.T) {
	tx := stubTx{txType: protocol.TxTypeClawback}
	const failure Result = 100 // any non-tesSUCCESS result

	changed := []InvariantEntry{{EntryType: entry.TypeRippleState, Before: clawbackLine(t, 1)}}
	if v := checkValidClawback(tx, failure, changed, stubView{}, nil); v == nil {
		t.Fatal("expected ValidClawback violation: trustline changed despite failure")
	}

	if v := checkValidClawback(tx, failure, nil, stubView{}, nil); v != nil {
		t.Fatalf("failed clawback with no changes: unexpected violation %v", v)
	}
}

// TestValidClawback_HolderBalanceSign: when exactly one trust line changed, the
// holder's post-clawback balance must be non-negative.
// Reference: rippled InvariantCheck.cpp lines 1328-1342 (accountHolds()).
func TestValidClawback_HolderBalanceSign(t *testing.T) {
	holderID, err := state.DecodeAccountID(addrHolderA)
	if err != nil {
		t.Fatalf("DecodeAccountID: %v", err)
	}
	issuerID, err := state.DecodeAccountID(addrIssuer)
	if err != nil {
		t.Fatalf("DecodeAccountID: %v", err)
	}

	// line builds a trust line whose holder-terms balance has the requested
	// sign. accountHolds negates the stored balance when holder > issuer, so we
	// pre-negate to land on the intended sign regardless of address ordering.
	line := func(negative bool) []byte {
		bal, _ := state.NewIssuedAmountFromDecimalString("5", "USD", state.AccountOneAddress)
		holderTermsNegated := state.CompareAccountIDs(holderID, issuerID) > 0
		if negative != holderTermsNegated {
			bal = bal.Negate()
		}
		lowLimitAmt, _ := state.NewIssuedAmountFromDecimalString("0", "USD", addrHolderA)
		highLimitAmt, _ := state.NewIssuedAmountFromDecimalString("0", "USD", addrIssuer)
		rs := &state.RippleState{
			Balance:   bal,
			LowLimit:  lowLimitAmt,
			HighLimit: highLimitAmt,
		}
		b, err := state.SerializeRippleState(rs)
		if err != nil {
			t.Fatalf("SerializeRippleState: %v", err)
		}
		return b
	}

	amount, _ := state.NewIssuedAmountFromDecimalString("1", "USD", addrHolderA)
	tx := clawbackTx{
		account: addrIssuer,
		amount:  amount,
	}
	entries := func(b []byte) []InvariantEntry {
		return []InvariantEntry{{EntryType: entry.TypeRippleState, Before: b, After: b}}
	}

	neg := line(true)
	if v := checkValidClawback(tx, TesSUCCESS, entries(neg), lineView{line: neg}, nil); v == nil {
		t.Fatal("expected ValidClawback violation: negative holder balance")
	} else if v.Name != "ValidClawback" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}

	pos := line(false)
	if v := checkValidClawback(tx, TesSUCCESS, entries(pos), lineView{line: pos}, nil); v != nil {
		t.Fatalf("non-negative holder balance: unexpected violation %v", v)
	}
}

// holderTx is an MPTokenAuthorize stub whose HasHolder reports whether the
// issuer (Holder field present) or the holder submitted the transaction.
type holderTx struct {
	stubTx
	hasHolder bool
}

func (t holderTx) HasHolder() bool { return t.hasHolder }

type holderFieldTx struct{ stubTx }

func (t holderFieldTx) TxHasField(name string) bool { return name == "Holder" }

func mptIssuanceInvariantEntry(t *testing.T, referenceHolding *string, deleted bool) InvariantEntry {
	t.Helper()
	issuer, err := state.DecodeAccountID(addrIssuer)
	if err != nil {
		t.Fatalf("decode MPT issuer: %v", err)
	}
	data, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
		Issuer:           issuer,
		Sequence:         1,
		ReferenceHolding: referenceHolding,
	})
	if err != nil {
		t.Fatalf("serialize MPTokenIssuance: %v", err)
	}
	if deleted {
		return InvariantEntry{EntryType: entry.TypeMPTokenIssuance, Before: data, DeleteFinal: data, IsDelete: true}
	}
	return InvariantEntry{EntryType: entry.TypeMPTokenIssuance, After: data}
}

func mptInvariantEntry(t *testing.T, account, issuer string, deleted bool) InvariantEntry {
	t.Helper()
	accountID, err := state.DecodeAccountID(account)
	if err != nil {
		t.Fatalf("decode MPToken account: %v", err)
	}
	issuerID, err := state.DecodeAccountID(issuer)
	if err != nil {
		t.Fatalf("decode MPToken issuer: %v", err)
	}
	var issuanceID [24]byte
	issuanceID[3] = 1
	copy(issuanceID[4:], issuerID[:])
	data, err := state.SerializeMPToken(&state.MPTokenData{
		Account:           accountID,
		MPTokenIssuanceID: issuanceID,
	})
	if err != nil {
		t.Fatalf("serialize MPToken: %v", err)
	}
	if deleted {
		return InvariantEntry{EntryType: entry.TypeMPToken, Before: data, DeleteFinal: data, IsDelete: true}
	}
	return InvariantEntry{EntryType: entry.TypeMPToken, After: data}
}

// TestValidMPTIssuance_CreateAndDestroy: a successful MPTokenIssuanceCreate must
// create exactly one issuance; destroy must delete exactly one.
// Reference: rippled InvariantCheck.cpp ValidMPTIssuance (lines 1366-1534).
func TestValidMPTIssuance_CreateAndDestroy(t *testing.T) {
	created := mptIssuanceInvariantEntry(t, nil, false)
	deleted := mptIssuanceInvariantEntry(t, nil, true)

	create := stubTx{txType: protocol.TxTypeMPTokenIssuanceCreate}
	if v := checkValidMPTIssuance(create, TesSUCCESS, []InvariantEntry{created}, stubView{}, amendment.AllSupportedRules()); v != nil {
		t.Fatalf("create exactly one issuance: unexpected violation %v", v)
	}
	if v := checkValidMPTIssuance(create, TesSUCCESS, []InvariantEntry{created, created}, stubView{}, amendment.AllSupportedRules()); v == nil {
		t.Fatal("expected ValidMPTIssuance violation: created two issuances")
	} else if v.Name != "ValidMPTIssuance" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}

	destroy := stubTx{txType: protocol.TxTypeMPTokenIssuanceDestroy}
	if v := checkValidMPTIssuance(destroy, TesSUCCESS, []InvariantEntry{deleted}, stubView{}, amendment.AllSupportedRules()); v != nil {
		t.Fatalf("destroy exactly one issuance: unexpected violation %v", v)
	}
	if v := checkValidMPTIssuance(destroy, TesSUCCESS, nil, stubView{}, amendment.AllSupportedRules()); v == nil {
		t.Fatal("expected ValidMPTIssuance violation: destroy deleted no issuance")
	}
}

func TestValidMPTIssuance_ClearedIssuanceFlags(t *testing.T) {
	issuer, err := state.DecodeAccountID(addrIssuer)
	if err != nil {
		t.Fatalf("decode MPT issuer: %v", err)
	}
	issuance := func(flags uint32) []byte {
		data, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{Issuer: issuer, Sequence: 1, Flags: flags})
		if err != nil {
			t.Fatalf("serialize MPTokenIssuance: %v", err)
		}
		return data
	}
	issuanceFlags := []uint32{
		entry.LsfMPTLocked, entry.LsfMPTCanLock, entry.LsfMPTRequireAuth, entry.LsfMPTCanEscrow,
		entry.LsfMPTCanTrade, entry.LsfMPTCanTransfer, entry.LsfMPTCanClawback, entry.LsfMPTCanHoldConfidentialBalance,
	}
	var all uint32
	for _, flag := range issuanceFlags {
		all |= flag
	}
	accountSet := stubTx{txType: protocol.TxTypeAccountSet}
	fixed := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_5_0})
	legacy := amendment.NewRules(nil)

	for _, flag := range issuanceFlags {
		cleared := []InvariantEntry{{EntryType: entry.TypeMPTokenIssuance, Before: issuance(all), After: issuance(all &^ flag)}}
		if v := checkValidMPTIssuance(accountSet, TesSUCCESS, cleared, stubView{}, legacy); v != nil {
			t.Fatalf("flag %#x cleared without fixCleanup3_5_0: unexpected violation %v", flag, v)
		}
		v := checkValidMPTIssuance(accountSet, TesSUCCESS, cleared, stubView{}, fixed)
		if flag == entry.LsfMPTLocked {
			if v != nil {
				t.Fatalf("lsfMPTLocked cleared: unexpected violation %v", v)
			}
			continue
		}
		if v == nil || v.Name != "ValidMPTIssuance" {
			t.Fatalf("flag %#x cleared under fixCleanup3_5_0: violation = %v, want ValidMPTIssuance", flag, v)
		}
	}
}

func TestValidMPTIssuance_DeletedMPTokenBalance(t *testing.T) {
	token := func(amount uint64) []byte {
		accountID, err := state.DecodeAccountID(addrHolderA)
		if err != nil {
			t.Fatalf("decode MPToken account: %v", err)
		}
		issuerID, err := state.DecodeAccountID(addrIssuer)
		if err != nil {
			t.Fatalf("decode MPToken issuer: %v", err)
		}
		var issuanceID [24]byte
		issuanceID[3] = 1
		copy(issuanceID[4:], issuerID[:])
		data, err := state.SerializeMPToken(&state.MPTokenData{Account: accountID, MPTokenIssuanceID: issuanceID, MPTAmount: amount})
		if err != nil {
			t.Fatalf("serialize MPToken: %v", err)
		}
		return data
	}
	unauthorize := holderTx{stubTx: stubTx{txType: protocol.TxTypeMPTokenAuthorize}}
	fixed := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_5_0})
	funded := []InvariantEntry{{EntryType: entry.TypeMPToken, Before: token(5), DeleteFinal: token(5), IsDelete: true}}
	drained := []InvariantEntry{{EntryType: entry.TypeMPToken, Before: token(5), DeleteFinal: token(0), IsDelete: true}}

	if v := checkValidMPTIssuance(unauthorize, TesSUCCESS, funded, stubView{}, amendment.NewRules(nil)); v != nil {
		t.Fatalf("funded erase without fixCleanup3_5_0: unexpected violation %v", v)
	}
	if v := checkValidMPTIssuance(unauthorize, TesSUCCESS, funded, stubView{}, fixed); v == nil || v.Name != "ValidMPTIssuance" {
		t.Fatalf("funded erase under fixCleanup3_5_0: violation = %v, want ValidMPTIssuance", v)
	}
	if v := checkValidMPTIssuance(unauthorize, TesSUCCESS, drained, stubView{}, fixed); v != nil {
		t.Fatalf("drained erase under fixCleanup3_5_0: unexpected violation %v", v)
	}

	sibling := []InvariantEntry{funded[0], drained[0]}
	for _, order := range [][]InvariantEntry{sibling, {sibling[1], sibling[0]}} {
		if v := checkValidMPTIssuance(stubTx{txType: protocol.TxTypeAMMWithdraw}, TesSUCCESS, order, stubView{}, fixed); v == nil || !strings.Contains(v.Message, "non-zero balance") {
			t.Fatalf("funded erase beside an empty sibling under fixCleanup3_5_0: violation = %v", v)
		}
	}
}

// TestValidMPTIssuance_AuthorizeByActor: MPTokenAuthorize from the holder must
// create or delete exactly one MPToken; the same change submitted by the issuer
// (Holder field present) is forbidden.
// Reference: rippled InvariantCheck.cpp lines 1455-1499.
func TestValidMPTIssuance_AuthorizeByActor(t *testing.T) {
	mptoken := []InvariantEntry{mptInvariantEntry(t, addrHolderA, addrIssuer, false)}

	byHolder := holderTx{stubTx: stubTx{txType: protocol.TxTypeMPTokenAuthorize}, hasHolder: false}
	if v := checkValidMPTIssuance(byHolder, TesSUCCESS, mptoken, stubView{}, amendment.AllSupportedRules()); v != nil {
		t.Fatalf("holder authorize creating one mptoken: unexpected violation %v", v)
	}

	byIssuer := holderTx{stubTx: stubTx{txType: protocol.TxTypeMPTokenAuthorize}, hasHolder: true}
	if v := checkValidMPTIssuance(byIssuer, TesSUCCESS, mptoken, stubView{}, amendment.AllSupportedRules()); v == nil {
		t.Fatal("expected ValidMPTIssuance violation: issuer authorize created an mptoken")
	} else if v.Name != "ValidMPTIssuance" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

func TestValidMPTIssuance_MayCreatePrivilege(t *testing.T) {
	created := mptInvariantEntry(t, addrHolderA, addrIssuer, false)
	deleted := mptInvariantEntry(t, addrHolderA, addrIssuer, true)
	checkCash := stubTx{txType: protocol.TxTypeCheckCash}
	rules := amendment.AllSupportedRules()

	if v := checkValidMPTIssuance(checkCash, TesSUCCESS, []InvariantEntry{created}, stubView{}, rules); v != nil {
		t.Fatalf("CheckCash creating one MPToken: unexpected violation %v", v)
	}
	if v := checkValidMPTIssuance(checkCash, TesSUCCESS, []InvariantEntry{created, created}, stubView{}, rules); v == nil {
		t.Fatal("expected CheckCash creating two MPToken entries to violate ValidMPTIssuance")
	}
	if v := checkValidMPTIssuance(checkCash, TesSUCCESS, []InvariantEntry{deleted}, stubView{}, rules); v == nil {
		t.Fatal("expected CheckCash deleting an MPToken to violate ValidMPTIssuance")
	}
	issuance := mptIssuanceInvariantEntry(t, nil, false)
	if v := checkValidMPTIssuance(checkCash, TesSUCCESS, []InvariantEntry{issuance}, stubView{}, rules); v == nil {
		t.Fatal("expected CheckCash creating an issuance to violate ValidMPTIssuance")
	}
	issuerCheckCash := holderFieldTx{stubTx: checkCash}
	if v := checkValidMPTIssuance(issuerCheckCash, TesSUCCESS, nil, stubView{}, rules); v == nil {
		t.Fatal("expected issuer-submitted CheckCash to violate ValidMPTIssuance")
	}
}

func TestValidMPTIssuance_AMMPrivileges(t *testing.T) {
	created := mptInvariantEntry(t, addrHolderA, addrIssuer, false)
	deleted := mptInvariantEntry(t, addrHolderA, addrIssuer, true)
	rules := amendment.NewRulesBuilder().Enable(amendment.FeatureMPTokensV2).Build()

	for _, txType := range []TxType{protocol.TxTypeAMMWithdraw, protocol.TxTypeAMMClawback} {
		transaction := stubTx{txType: txType}
		for name, entries := range map[string][]InvariantEntry{
			"create one": {created},
			"create two": {created, created},
			"delete two": {deleted, deleted},
		} {
			t.Run(txType.String()+"/"+name, func(t *testing.T) {
				if v := checkValidMPTIssuance(transaction, TesSUCCESS, entries, stubView{}, rules); v != nil {
					t.Fatalf("unexpected violation: %v", v)
				}
			})
		}
		if v := checkValidMPTIssuance(transaction, TesSUCCESS, []InvariantEntry{created, created, created}, stubView{}, rules); v == nil {
			t.Fatalf("expected %s creating three MPToken entries to violate ValidMPTIssuance", txType)
		}
		if v := checkValidMPTIssuance(transaction, TesSUCCESS, []InvariantEntry{deleted, deleted, deleted}, stubView{}, rules); v == nil {
			t.Fatalf("expected %s deleting three MPToken entries to violate ValidMPTIssuance", txType)
		}
	}

	issuerWithdraw := holderTx{stubTx: stubTx{txType: protocol.TxTypeAMMWithdraw}, hasHolder: true}
	if v := checkValidMPTIssuance(issuerWithdraw, TesSUCCESS, []InvariantEntry{created}, stubView{}, rules); v == nil {
		t.Fatal("expected issuer-submitted AMMWithdraw creating an MPToken to violate ValidMPTIssuance")
	}

	ammDelete := stubTx{txType: protocol.TxTypeAMMDelete}
	for _, result := range []Result{TesSUCCESS, TecINCOMPLETE} {
		for count := 0; count <= 2; count++ {
			entries := make([]InvariantEntry, count)
			for i := range entries {
				entries[i] = deleted
			}
			if v := checkValidMPTIssuance(ammDelete, result, entries, stubView{}, rules); v != nil {
				t.Fatalf("AMMDelete result %d deleting %d MPToken entries: unexpected violation %v", result, count, v)
			}
		}
	}
	if v := checkValidMPTIssuance(ammDelete, TesSUCCESS, []InvariantEntry{deleted, deleted, deleted}, stubView{}, rules); v == nil {
		t.Fatal("expected AMMDelete deleting three MPToken entries to violate ValidMPTIssuance")
	}
	if v := checkValidMPTIssuance(ammDelete, TecINCOMPLETE, []InvariantEntry{deleted}, stubView{}, amendment.EmptyRules()); v == nil {
		t.Fatal("expected pre-MPTokensV2 tecINCOMPLETE deletion to violate ValidMPTIssuance")
	}
}

func TestValidMPTIssuance_MayAuthorizePrivilege(t *testing.T) {
	created := mptInvariantEntry(t, addrHolderA, addrIssuer, false)
	deleted := mptInvariantEntry(t, addrHolderA, addrIssuer, true)
	loanBrokerSet := stubTx{txType: protocol.TxTypeLoanBrokerSet}
	lendingRules := amendment.NewRulesBuilder().Enable(amendment.FeatureLendingProtocol).Build()

	for name, entries := range map[string][]InvariantEntry{
		"no MPT change": nil,
		"create one":    {created},
		"delete one":    {deleted},
	} {
		t.Run(name, func(t *testing.T) {
			if v := checkValidMPTIssuance(loanBrokerSet, TesSUCCESS, entries, stubView{}, lendingRules); v != nil {
				t.Fatalf("unexpected violation: %v", v)
			}
		})
	}

	if v := checkValidMPTIssuance(
		loanBrokerSet,
		TesSUCCESS,
		[]InvariantEntry{created, deleted},
		stubView{},
		lendingRules,
	); v == nil {
		t.Fatal("expected ValidMPTIssuance violation for two MPToken changes")
	}

	issuance := []InvariantEntry{mptIssuanceInvariantEntry(t, nil, false)}
	if v := checkValidMPTIssuance(loanBrokerSet, TesSUCCESS, issuance, stubView{}, lendingRules); v == nil {
		t.Fatal("expected ValidMPTIssuance violation for issuance creation")
	}

	withoutLending := amendment.NewRulesBuilder().Enable(amendment.FeatureSingleAssetVault).Build()
	vaultDeposit := stubTx{txType: protocol.TxTypeVaultDeposit}
	if v := checkValidMPTIssuance(
		vaultDeposit,
		TesSUCCESS,
		[]InvariantEntry{created, deleted},
		stubView{},
		withoutLending,
	); v != nil {
		t.Fatalf("lending-disabled MayAuthorizeMPT count was capped: %v", v)
	}

	selfHolding := []InvariantEntry{mptInvariantEntry(t, addrIssuer, addrIssuer, false)}
	if v := checkValidMPTIssuance(loanBrokerSet, TesSUCCESS, selfHolding, stubView{}, lendingRules); v == nil {
		t.Fatal("expected ValidMPTIssuance violation for an issuer self-holding")
	}
}

func TestValidMPTIssuance_EscrowFinishFeatureGate(t *testing.T) {
	issuance := []InvariantEntry{mptIssuanceInvariantEntry(t, nil, false)}
	escrowFinish := stubTx{txType: protocol.TxTypeEscrowFinish}

	if v := checkValidMPTIssuance(escrowFinish, TesSUCCESS, issuance, stubView{}, amendment.EmptyRules()); v != nil {
		t.Fatalf("pre-amendment EscrowFinish was constrained: %v", v)
	}
	rules := amendment.NewRulesBuilder().Enable(amendment.FeatureSingleAssetVault).Build()
	if v := checkValidMPTIssuance(escrowFinish, TesSUCCESS, issuance, stubView{}, rules); v == nil {
		t.Fatal("expected amended EscrowFinish issuance creation to violate ValidMPTIssuance")
	}
}

func TestValidMPTIssuance_ReferenceHolding(t *testing.T) {
	rules := amendment.NewRulesBuilder().Enable(amendment.FeatureFixCleanup3_2_0).Build()
	referenceA := strings.Repeat("11", 32)
	referenceB := strings.Repeat("22", 32)
	created := mptIssuanceInvariantEntry(t, &referenceA, false)

	if v := checkValidMPTIssuance(
		stubTx{txType: protocol.TxTypeMPTokenIssuanceCreate},
		TesSUCCESS,
		[]InvariantEntry{created},
		stubView{},
		rules,
	); v == nil {
		t.Fatal("expected non-VaultCreate ReferenceHolding initialization to violate ValidMPTIssuance")
	}
	if v := checkValidMPTIssuance(
		stubTx{txType: protocol.TxTypeVaultCreate},
		TesSUCCESS,
		[]InvariantEntry{created},
		stubView{},
		rules,
	); v != nil {
		t.Fatalf("VaultCreate ReferenceHolding initialization failed: %v", v)
	}

	before := mptIssuanceInvariantEntry(t, &referenceA, false).After
	after := mptIssuanceInvariantEntry(t, &referenceB, false).After
	modified := InvariantEntry{EntryType: entry.TypeMPTokenIssuance, Before: before, After: after}
	if v := checkValidMPTIssuance(
		stubTx{txType: protocol.TxTypePayment},
		TesSUCCESS,
		[]InvariantEntry{modified},
		stubView{},
		rules,
	); v == nil {
		t.Fatal("expected ReferenceHolding mutation to violate ValidMPTIssuance")
	}
}

func TestValidMPTIssuance_VaultPseudoHoldingDeletion(t *testing.T) {
	pseudoID, err := state.DecodeAccountID(addrHolderA)
	if err != nil {
		t.Fatalf("decode vault pseudo-account: %v", err)
	}
	var vaultID [32]byte
	vaultID[31] = 1
	accountData, err := state.SerializeAccountRoot(&state.AccountRoot{
		Account:  addrHolderA,
		Balance:  1,
		VaultID:  vaultID,
		Sequence: 0,
	})
	if err != nil {
		t.Fatalf("serialize vault pseudo-account: %v", err)
	}
	view := mapView{data: map[[32]byte][]byte{keylet.Account(pseudoID).Key: accountData}}
	rules := amendment.NewRulesBuilder().Enable(amendment.FeatureFixCleanup3_2_0).Build()

	deletedToken := mptInvariantEntry(t, addrHolderA, addrIssuer, true)
	if v := checkValidMPTIssuance(
		stubTx{txType: protocol.TxTypeVaultClawback},
		TesSUCCESS,
		[]InvariantEntry{deletedToken},
		view,
		rules,
	); v == nil {
		t.Fatal("expected non-VaultDelete MPToken removal from a vault pseudo-account to violate ValidMPTIssuance")
	}

	line := frozenLine(t, addrHolderA, addrIssuer, "0", "0", 0)
	deletedLine := InvariantEntry{EntryType: entry.TypeRippleState, Before: line.After, DeleteFinal: line.After, IsDelete: true}
	if v := checkValidMPTIssuance(
		stubTx{txType: protocol.TxTypePayment},
		TesSUCCESS,
		[]InvariantEntry{deletedLine},
		view,
		rules,
	); v == nil {
		t.Fatal("expected non-VaultDelete trust-line removal from a vault pseudo-account to violate ValidMPTIssuance")
	}
	finalLine := frozenLine(t, addrHolderB, addrIssuer, "0", "0", 0)
	deletedLine = InvariantEntry{EntryType: entry.TypeRippleState, Before: line.Before, DeleteFinal: finalLine.After, IsDelete: true}
	if v := checkValidMPTIssuance(
		stubTx{txType: protocol.TxTypePayment},
		TesSUCCESS,
		[]InvariantEntry{deletedLine},
		view,
		rules,
	); v != nil {
		t.Fatalf("trust-line deletion should inspect its final image: %v", v)
	}

	deletedIssuance := mptIssuanceInvariantEntry(t, nil, true)
	if v := checkValidMPTIssuance(
		stubTx{txType: protocol.TxTypeVaultDelete},
		TesSUCCESS,
		[]InvariantEntry{deletedToken, deletedIssuance},
		view,
		rules,
	); v != nil {
		t.Fatalf("VaultDelete holding cleanup failed: %v", v)
	}
}

// TestValidMPTIssuance_UnexpectedChanges: a transaction type that should never
// touch MPT objects (here Payment) must trip when one is created.
// Reference: rippled InvariantCheck.cpp lines 1524-1533.
func TestValidMPTIssuance_UnexpectedChanges(t *testing.T) {
	tx := stubTx{txType: protocol.TxTypePayment}

	created := []InvariantEntry{mptIssuanceInvariantEntry(t, nil, false)}
	if v := checkValidMPTIssuance(tx, TesSUCCESS, created, stubView{}, amendment.AllSupportedRules()); v == nil {
		t.Fatal("expected ValidMPTIssuance violation: Payment created an MPTokenIssuance")
	}
	if v := checkValidMPTIssuance(tx, TesSUCCESS, nil, stubView{}, amendment.AllSupportedRules()); v != nil {
		t.Fatalf("Payment with no MPT changes: unexpected violation %v", v)
	}
}

// nftPageKey returns a page key whose low-96 bits are the maximum (final page),
// so every test token's page bits stay within the page bounds.
func nftPageKey() [32]byte {
	var key [32]byte
	for i := range 20 {
		key[i] = 0xAA
	}
	for i := 20; i < 32; i++ {
		key[i] = 0xFF
	}
	return key
}

// nftPage encodes an NFTokenPage holding the given token IDs (each with a
// non-empty URI so the empty-URI check stays quiet).
func nftPage(t *testing.T, ids ...[32]byte) []byte {
	t.Helper()
	arr := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		arr = append(arr, map[string]any{
			"NFToken": map[string]any{
				"NFTokenID": strings.ToUpper(hex.EncodeToString(id[:])),
				"URI":       "ABCD",
			},
		})
	}
	return mustEncode(t, map[string]any{
		"LedgerEntryType":   "NFTokenPage",
		"NFTokens":          arr,
		"Flags":             uint32(0),
		"PreviousTxnID":     strings.Repeat("0", 64),
		"PreviousTxnLgrSeq": uint32(0),
	})
}

// nftToken returns a 32-byte NFToken ID whose low-96 bits equal low.
func nftToken(low byte) [32]byte {
	var id [32]byte
	id[31] = low
	return id
}

// TestValidNFTokenPage_Sorting: NFTokens on a page must be sorted by ID; an
// out-of-order page trips ValidNFTokenPage while a sorted page satisfies it.
// Reference: rippled InvariantCheck.cpp ValidNFTokenPage (badSort branch).
func TestValidNFTokenPage_Sorting(t *testing.T) {
	rules := amendment.AllSupportedRules()
	key := nftPageKey()
	lo, hi := nftToken(0x02), nftToken(0x05)

	sorted := []InvariantEntry{{EntryType: entry.TypeNFTokenPage, Key: key, After: nftPage(t, lo, hi)}}
	if v := checkValidNFTokenPage(sorted, stubView{}, rules); v != nil {
		t.Fatalf("sorted page: unexpected violation %v", v)
	}

	unsorted := []InvariantEntry{{EntryType: entry.TypeNFTokenPage, Key: key, After: nftPage(t, hi, lo)}}
	if v := checkValidNFTokenPage(unsorted, stubView{}, rules); v == nil {
		t.Fatal("expected ValidNFTokenPage violation: NFTokens not sorted")
	} else if v.Name != "ValidNFTokenPage" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

// domainTx is a DEX transaction stub that optionally carries a DomainID.
type domainTx struct {
	stubTx
	domain *[32]byte
}

func (t domainTx) GetDomainID() (*[32]byte, bool) {
	if t.domain == nil {
		return nil, false
	}
	return t.domain, true
}

// existsView reports a fixed result for Exists (the domain-existence probe).
type existsView struct {
	stubView
	exists bool
}

func (v existsView) Exists(k keylet.Keylet) (bool, error) { return v.exists, nil }

// dirNodeWithDomain encodes a minimal DirectoryNode carrying a DomainID, the
// shape ValidPermissionedDEX inspects when collecting touched domains.
func dirNodeWithDomain(t *testing.T, domain [32]byte) []byte {
	t.Helper()
	return mustEncode(t, map[string]any{
		"LedgerEntryType": "DirectoryNode",
		"DomainID":        strings.ToUpper(hex.EncodeToString(domain[:])),
	})
}

func domainHash(b byte) [32]byte {
	var d [32]byte
	d[0] = b
	return d
}

// TestValidPermissionedDEX_DomainExistence: a domain transaction whose DomainID
// is absent from the ledger trips ValidPermissionedDEX; one with no DomainID,
// or whose domain exists, satisfies it.
// Reference: rippled InvariantCheck.cpp ValidPermissionedDEX (lines 1690-1696).
func TestValidPermissionedDEX_DomainExistence(t *testing.T) {
	d := domainHash(0x01)
	withDomain := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}, domain: &d}
	noDomain := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}}

	if v := checkValidPermissionedDEX(withDomain, TesSUCCESS, nil, existsView{exists: false}, nil); v == nil {
		t.Fatal("expected ValidPermissionedDEX violation: domain doesn't exist")
	} else if v.Name != "ValidPermissionedDEX" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}

	if v := checkValidPermissionedDEX(noDomain, TesSUCCESS, nil, existsView{exists: false}, nil); v != nil {
		t.Fatalf("no DomainID on tx: unexpected violation %v", v)
	}

	if v := checkValidPermissionedDEX(withDomain, TesSUCCESS, nil, existsView{exists: true}, nil); v != nil {
		t.Fatalf("existing domain: unexpected violation %v", v)
	}
}

// TestValidPermissionedDEX_WrongDomain: a directory touched by the transaction
// that belongs to a different domain than the tx's DomainID trips the checker.
// Reference: rippled InvariantCheck.cpp lines 1700-1708.
func TestValidPermissionedDEX_WrongDomain(t *testing.T) {
	d1, d2 := domainHash(0x01), domainHash(0x02)
	tx := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}, domain: &d1}
	view := existsView{exists: true}

	matching := []InvariantEntry{{EntryType: entry.TypeDirectoryNode, After: dirNodeWithDomain(t, d1)}}
	if v := checkValidPermissionedDEX(tx, TesSUCCESS, matching, view, nil); v != nil {
		t.Fatalf("matching domain directory: unexpected violation %v", v)
	}

	wrong := []InvariantEntry{{EntryType: entry.TypeDirectoryNode, After: dirNodeWithDomain(t, d2)}}
	if v := checkValidPermissionedDEX(tx, TesSUCCESS, wrong, view, nil); v == nil {
		t.Fatal("expected ValidPermissionedDEX violation: consumed wrong domains")
	} else if v.Name != "ValidPermissionedDEX" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}

// TestValidPermissionedDEX_PresentZeroDomain: a DirectoryNode whose DomainID is
// present but all-zero must be treated as present (not absent), so a tx whose
// DomainID differs from it trips "consumed wrong domains". rippled keys on
// isFieldPresent, not on the value being non-zero.
// Reference: rippled InvariantCheck.cpp:1645.
func TestValidPermissionedDEX_PresentZeroDomain(t *testing.T) {
	d1 := domainHash(0x01)
	tx := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}, domain: &d1}
	view := existsView{exists: true}

	var zero [32]byte
	dir := []InvariantEntry{{EntryType: entry.TypeDirectoryNode, After: dirNodeWithDomain(t, zero)}}
	if v := checkValidPermissionedDEX(tx, TesSUCCESS, dir, view, nil); v == nil {
		t.Fatal("expected ValidPermissionedDEX violation: present-but-zero domain differs from tx domain")
	} else if v.Name != "ValidPermissionedDEX" {
		t.Fatalf("unexpected violation name %q", v.Name)
	}
}
