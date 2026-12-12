package invariants

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// vvTx is a stub transaction exposing a type, account, and flattened fields for
// the ValidVault checker.
type vvTx struct {
	txType            TxType
	acct              string
	flat              map[string]any
	feePayer          [20]byte
	feePayerKnown     bool
	feePayerPreFunded bool
	currentCloseTime  uint32
	closeTimeKnown    bool
}

func (x vvTx) TxType() TxType    { return x.txType }
func (x vvTx) TxAccount() string { return x.acct }
func (x vvTx) TxHasField(name string) bool {
	_, ok := x.flat[name]
	return ok
}
func (x vvTx) Flatten() (map[string]any, error) { return x.flat, nil }
func (x vvTx) FeePayer() ([20]byte, bool, bool) {
	return x.feePayer, x.feePayerPreFunded, x.feePayerKnown
}
func (x vvTx) CurrentCloseTime() (uint32, bool) { return x.currentCloseTime, x.closeTimeKnown }

type vvTxNoContext struct {
	txType TxType
	acct   string
	flat   map[string]any
}

func (x vvTxNoContext) TxType() TxType    { return x.txType }
func (x vvTxNoContext) TxAccount() string { return x.acct }
func (x vvTxNoContext) TxHasField(name string) bool {
	_, ok := x.flat[name]
	return ok
}
func (x vvTxNoContext) Flatten() (map[string]any, error) { return x.flat, nil }

func vvTestIDs() (owner, pseudo [20]byte, ownerAddr, pseudoAddr string, shareMPTID [24]byte) {
	for i := range owner {
		owner[i] = 0x11
		pseudo[i] = 0x22
	}
	ownerAddr, _ = state.EncodeAccountID(owner)
	pseudoAddr, _ = state.EncodeAccountID(pseudo)
	// The share issuance is issued by the pseudo-account at sequence 1.
	shareMPTID = keylet.MakeMPTID(1, pseudo)
	return
}

func vvTestAccount(t *testing.T, fill byte) ([20]byte, string) {
	t.Helper()
	var id [20]byte
	for i := range id {
		id[i] = fill
	}
	addr, err := state.EncodeAccountID(id)
	if err != nil {
		t.Fatalf("EncodeAccountID: %v", err)
	}
	return id, addr
}

func vvCraftVaultAsset(t *testing.T, ownerAddr, pseudoAddr string, asset map[string]any, shareMPTID [24]byte, total, available, maximum, loss string) []byte {
	t.Helper()
	m := map[string]any{
		"LedgerEntryType":   "Vault",
		"Flags":             0,
		"Sequence":          1,
		"OwnerNode":         "0",
		"Owner":             ownerAddr,
		"Account":           pseudoAddr,
		"Asset":             asset,
		"ShareMPTID":        strings.ToUpper(hex.EncodeToString(shareMPTID[:])),
		"WithdrawalPolicy":  1,
		"PreviousTxnID":     strings.Repeat("0", 64),
		"PreviousTxnLgrSeq": uint32(0),
	}
	if total != "" && total != "0" {
		m["AssetsTotal"] = total
	}
	if available != "" && available != "0" {
		m["AssetsAvailable"] = available
	}
	if maximum != "" && maximum != "0" {
		m["AssetsMaximum"] = maximum
	}
	if loss != "" && loss != "0" {
		m["LossUnrealized"] = loss
	}
	return mustEncode(t, m)
}

func vvCraftVault(t *testing.T, ownerAddr, pseudoAddr string, shareMPTID [24]byte, total, available, maximum, loss string) []byte {
	t.Helper()
	return vvCraftVaultAsset(
		t, ownerAddr, pseudoAddr, map[string]any{"currency": "XRP"},
		shareMPTID, total, available, maximum, loss)
}

func vvCraftIOUVault(t *testing.T, ownerAddr, pseudoAddr, issuerAddr string, shareMPTID [24]byte, total, available string) []byte {
	t.Helper()
	return vvCraftVaultAsset(
		t, ownerAddr, pseudoAddr,
		map[string]any{"currency": "USD", "issuer": issuerAddr},
		shareMPTID, total, available, "", "")
}

func vvCraftIssuance(t *testing.T, issuer [20]byte, seq uint32, outstanding uint64) []byte {
	t.Helper()
	return mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{
		Issuer:            issuer,
		Sequence:          seq,
		OutstandingAmount: outstanding,
		Flags:             0,
		OwnerNode:         0,
	})
}

func vvCraftMPToken(t *testing.T, account [20]byte, shareMPTID [24]byte, amount uint64) []byte {
	t.Helper()
	b, err := state.SerializeMPToken(&state.MPTokenData{
		Account:           account,
		MPTokenIssuanceID: shareMPTID,
		MPTAmount:         amount,
	})
	if err != nil {
		t.Fatalf("SerializeMPToken: %v", err)
	}
	return b
}

func vvIssuanceEntry(t *testing.T, pseudo [20]byte, shareMPTID [24]byte, before, after uint64) InvariantEntry {
	t.Helper()
	return InvariantEntry{
		Key:       keylet.MPTIssuance(shareMPTID).Key,
		EntryType: entry.TypeMPTokenIssuance,
		Before:    vvCraftIssuance(t, pseudo, 1, before),
		After:     vvCraftIssuance(t, pseudo, 1, after),
	}
}

func vvMPTokenEntry(t *testing.T, account [20]byte, shareMPTID [24]byte, before, after uint64) InvariantEntry {
	t.Helper()
	return InvariantEntry{
		Key:       keylet.MPTokenByID(shareMPTID, account).Key,
		EntryType: entry.TypeMPToken,
		Before:    vvCraftMPToken(t, account, shareMPTID, before),
		After:     vvCraftMPToken(t, account, shareMPTID, after),
	}
}

func vvIOULineEntry(t *testing.T, account, issuer [20]byte, before, after string) InvariantEntry {
	t.Helper()
	low, high := account, issuer
	if state.CompareAccountIDs(low, high) > 0 {
		low, high = high, low
	}
	lowAddr, err := state.EncodeAccountID(low)
	if err != nil {
		t.Fatalf("EncodeAccountID(low): %v", err)
	}
	highAddr, err := state.EncodeAccountID(high)
	if err != nil {
		t.Fatalf("EncodeAccountID(high): %v", err)
	}
	encode := func(value string) []byte {
		balance, err := state.NewIssuedAmountFromDecimalString(value, "USD", state.AccountOneAddress)
		if err != nil {
			t.Fatalf("NewIssuedAmountFromDecimalString(%q): %v", value, err)
		}
		if account == high {
			balance = balance.Negate()
		}
		lowLimit, err := state.NewIssuedAmountFromDecimalString("100000000000000000", "USD", lowAddr)
		if err != nil {
			t.Fatalf("low limit: %v", err)
		}
		highLimit, err := state.NewIssuedAmountFromDecimalString("100000000000000000", "USD", highAddr)
		if err != nil {
			t.Fatalf("high limit: %v", err)
		}
		b, err := state.SerializeRippleState(&state.RippleState{
			Balance: balance, LowLimit: lowLimit, HighLimit: highLimit,
		})
		if err != nil {
			t.Fatalf("SerializeRippleState: %v", err)
		}
		return b
	}
	return InvariantEntry{
		Key:       keylet.Line(account, issuer, "USD").Key,
		EntryType: entry.TypeRippleState,
		Before:    encode(before),
		After:     encode(after),
	}
}

func savRules() *amendment.Rules {
	return amendment.NewRules([][32]byte{amendment.FeatureSingleAssetVault, amendment.FeatureFixCleanup3_1_3})
}

func savFixedRules() *amendment.Rules {
	return amendment.NewRules([][32]byte{
		amendment.FeatureSingleAssetVault,
		amendment.FeatureFixCleanup3_1_3,
		amendment.FeatureFixCleanup3_2_0,
	})
}

func vvInvariantResult(violation *InvariantViolation) ter.Result {
	if violation != nil {
		return ter.TecINVARIANT_FAILED
	}
	return ter.TesSUCCESS
}

// TestValidVault_StructuralViolations crafts vault-modifying transactions that
// break a specific structural invariant and asserts ValidVault reports it, while
// the well-formed baseline passes.
func TestValidVault_StructuralViolations(t *testing.T) {
	_, pseudo, ownerAddr, pseudoAddr, shareMPTID := vvTestIDs()
	// The share issuance carries 1000 shares, consistent with a vault holding
	// 1000 assets (a zero-share vault must hold no assets).
	issuance := vvCraftIssuance(t, pseudo, 1, 1000)
	deletedIssuance := vvCraftIssuance(t, pseudo, 1, 0)

	// A modify entry for the share issuance, so updatedShares is found in the
	// after-set without a view read.
	issuanceEntry := InvariantEntry{EntryType: entry.TypeMPTokenIssuance, Before: issuance, After: issuance}

	setTx := vvTx{txType: protocol.TxTypeVaultSet, acct: ownerAddr}

	cases := []struct {
		name    string
		tx      Transaction
		entries []InvariantEntry
		wantMsg string // "" ⇒ expect no violation
	}{
		{
			name: "valid set no-op",
			tx:   setTx,
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault,
					Before: vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", ""),
					After:  vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", "")},
				issuanceEntry,
			},
			wantMsg: "",
		},
		{
			name: "assets available exceeds assets outstanding",
			tx:   setTx,
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault,
					Before: vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", ""),
					After:  vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "2000", "", "")},
				issuanceEntry,
			},
			wantMsg: "assets available must not be greater than assets outstanding",
		},
		{
			name: "loss unrealized changed by non-loan transaction",
			tx:   setTx,
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault,
					Before: vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "800", "", ""),
					After:  vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "800", "", "100")},
				issuanceEntry,
			},
			wantMsg: "vault transaction must not change loss unrealized",
		},
		{
			name: "immutable data (pseudo-account) changed",
			tx:   setTx,
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault,
					Before: vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", ""),
					After:  vvCraftVault(t, ownerAddr, ownerAddr, shareMPTID, "1000", "1000", "", "")},
				issuanceEntry,
			},
			wantMsg: "violation of vault immutable data",
		},
		{
			name: "wrong transaction type touches a vault",
			tx:   vvTx{txType: protocol.TxTypePayment, acct: ownerAddr},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault,
					Before: vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", ""),
					After:  vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", "")},
			},
			wantMsg: "vault updated by a wrong transaction type",
		},
		{
			name: "deleted vault still holds assets",
			tx:   vvTx{txType: protocol.TxTypeVaultDelete, acct: ownerAddr},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, IsDelete: true,
					Before: vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", "")},
				{EntryType: entry.TypeMPTokenIssuance, IsDelete: true, Before: deletedIssuance},
			},
			wantMsg: "deleted vault must have no assets outstanding",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := checkValidVault(tc.tx, TesSUCCESS, 0, tc.entries, stubView{}, savRules())
			got := ""
			if v != nil {
				got = v.Message
			}
			if got != tc.wantMsg {
				t.Fatalf("checkValidVault = %q, want %q", got, tc.wantMsg)
			}
		})
	}
}

// TestValidVault_EnforceGate asserts a detected violation only fails the
// transaction when SingleAssetVault is enabled (rippled's `return !enforce`).
func TestValidVault_EnforceGate(t *testing.T) {
	_, pseudo, ownerAddr, pseudoAddr, shareMPTID := vvTestIDs()
	issuance := vvCraftIssuance(t, pseudo, 1, 0)

	entries := []InvariantEntry{
		{EntryType: entry.TypeVault,
			Before: vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "1000", "", ""),
			After:  vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, "1000", "2000", "", "")},
		{EntryType: entry.TypeMPTokenIssuance, Before: issuance, After: issuance},
	}
	setTx := vvTx{txType: protocol.TxTypeVaultSet, acct: ownerAddr}

	// SAV on: violation fails the transaction.
	if v := checkValidVault(setTx, TesSUCCESS, 0, entries, stubView{}, savRules()); v == nil {
		t.Fatal("expected a violation with SingleAssetVault enabled")
	}
	// SAV off: the same broken state is not enforced.
	off := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_1_3})
	if v := checkValidVault(setTx, TesSUCCESS, 0, entries, stubView{}, off); v != nil {
		t.Fatalf("expected no enforcement with SingleAssetVault disabled, got %q", v.Message)
	}
}

// TestVaultMinScale_AmendmentGate pins the fixCleanup3_2_0 scale selection:
// post-amendment reconciliation uses the posterior AssetsTotal scale while the
// legacy path uses the coarsest modified-value scale.
func TestVaultMinScale_AmendmentGate(t *testing.T) {
	fixOn := amendment.NewRules([][32]byte{amendment.FeatureSingleAssetVault, amendment.FeatureFixCleanup3_2_0})
	fixOff := amendment.NewRules([][32]byte{amendment.FeatureSingleAssetVault})

	iou := vvAsset{currency: "USD", issuer: [20]byte{1}}
	afterIOU := vvVault{asset: iou, assetsTotal: state.NewXRPLNumber(1000000, 0)}
	iouDelta := iou.makeDelta(state.NewXRPLNumber(0, 0), state.NewXRPLNumber(25, -1))
	if want := iou.scaleOf(state.NewXRPLNumber(25, -1)); iouDelta.scale != want {
		t.Fatalf("zero-to-nonzero IOU delta scale = %d, want %d", iouDelta.scale, want)
	}

	on := (&vvChecker{rules: fixOn}).vaultMinScale(iou, afterIOU, iouDelta)
	off := (&vvChecker{rules: fixOff}).vaultMinScale(iou, afterIOU, iouDelta)
	if on == off {
		t.Fatalf("IOU min-scale must differ by amendment: on=%d off=%d", on, off)
	}
	if want := iou.scaleOf(afterIOU.assetsTotal); on != want {
		t.Fatalf("post-amendment IOU min-scale = %d, want AssetsTotal scale %d", on, want)
	}

	xrp := vvAsset{isXRP: true}
	afterXRP := vvVault{asset: xrp, assetsTotal: state.NewXRPLNumber(100, 0)}
	xrpDelta := xrp.makeDelta(state.NewXRPLNumber(0, 0), state.NewXRPLNumber(100, 0))
	if on, off := (&vvChecker{rules: fixOn}).vaultMinScale(xrp, afterXRP, xrpDelta),
		(&vvChecker{rules: fixOff}).vaultMinScale(xrp, afterXRP, xrpDelta); on != 0 || off != 0 {
		t.Fatalf("integral min-scale must be 0 in both eras: on=%d off=%d", on, off)
	}
}

func TestValidVault_IOUAssetReconciliation(t *testing.T) {
	owner, ownerAddr := vvTestAccount(t, 0x11)
	pseudo, pseudoAddr := vvTestAccount(t, 0x22)
	issuer, issuerAddr := vvTestAccount(t, 0x33)
	shareMPTID := keylet.MakeMPTID(1, pseudo)
	vault := func(total, available string) []byte {
		return vvCraftIOUVault(t, ownerAddr, pseudoAddr, issuerAddr, shareMPTID, total, available)
	}
	issuance := func(before, after uint64) InvariantEntry {
		return vvIssuanceEntry(t, pseudo, shareMPTID, before, after)
	}
	holderShares := func(before, after uint64) InvariantEntry {
		return vvMPTokenEntry(t, owner, shareMPTID, before, after)
	}
	amount := func(value string) map[string]any {
		return map[string]any{"currency": "USD", "issuer": issuerAddr, "value": value}
	}

	tests := []struct {
		name    string
		tx      vvTx
		entries []InvariantEntry
		wantMsg string
	}{
		{
			name: "set rejects canonical vault line movement",
			tx:   vvTx{txType: protocol.TxTypeVaultSet, acct: ownerAddr},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, Before: vault("1000", "1000"), After: vault("1000", "1000")},
				issuance(1000, 1000),
				vvIOULineEntry(t, pseudo, issuer, "1000", "1001"),
			},
			wantMsg: "set must not change vault balance",
		},
		{
			name: "deposit reconciles canonical issuer lines",
			tx: vvTx{txType: protocol.TxTypeVaultDeposit, acct: ownerAddr, flat: map[string]any{
				"Amount": amount("5"),
			}},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, Before: vault("1000", "1000"), After: vault("1005", "1005")},
				issuance(1000, 1005),
				holderShares(1000, 1005),
				vvIOULineEntry(t, pseudo, issuer, "1000", "1005"),
				vvIOULineEntry(t, owner, issuer, "100", "95"),
			},
		},
		{
			name: "deposit rejects unequal canonical issuer line movements",
			tx: vvTx{txType: protocol.TxTypeVaultDeposit, acct: ownerAddr, flat: map[string]any{
				"Amount": amount("5"),
			}},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, Before: vault("1000", "1000"), After: vault("1005", "1005")},
				issuance(1000, 1005),
				holderShares(1000, 1005),
				vvIOULineEntry(t, pseudo, issuer, "1000", "1004"),
				vvIOULineEntry(t, owner, issuer, "100", "95"),
			},
			wantMsg: "deposit must change vault and depositor balance by equal amount",
		},
		{
			name: "withdraw reconciles canonical vault line",
			tx: vvTx{txType: protocol.TxTypeVaultWithdraw, acct: ownerAddr, flat: map[string]any{
				"Destination": issuerAddr,
			}},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, Before: vault("1000", "1000"), After: vault("995", "995")},
				issuance(1000, 995),
				holderShares(1000, 995),
				vvIOULineEntry(t, pseudo, issuer, "1000", "995"),
			},
		},
		{
			name: "withdraw rejects vault total mismatch",
			tx: vvTx{txType: protocol.TxTypeVaultWithdraw, acct: ownerAddr, flat: map[string]any{
				"Destination": issuerAddr,
			}},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, Before: vault("1000", "1000"), After: vault("995", "995")},
				issuance(1000, 995),
				holderShares(1000, 995),
				vvIOULineEntry(t, pseudo, issuer, "1000", "996"),
			},
			wantMsg: "withdrawal and assets outstanding must add up",
		},
		{
			name: "clawback reconciles canonical vault line",
			tx: vvTx{txType: protocol.TxTypeVaultClawback, acct: issuerAddr, flat: map[string]any{
				"Holder": ownerAddr,
			}},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, Before: vault("1000", "1000"), After: vault("995", "995")},
				issuance(1000, 995),
				holderShares(1000, 995),
				vvIOULineEntry(t, pseudo, issuer, "1000", "995"),
			},
		},
		{
			name: "clawback rejects vault total mismatch",
			tx: vvTx{txType: protocol.TxTypeVaultClawback, acct: issuerAddr, flat: map[string]any{
				"Holder": ownerAddr,
			}},
			entries: []InvariantEntry{
				{EntryType: entry.TypeVault, Before: vault("1000", "1000"), After: vault("995", "995")},
				issuance(1000, 995),
				holderShares(1000, 995),
				vvIOULineEntry(t, pseudo, issuer, "1000", "996"),
			},
			wantMsg: "clawback and assets outstanding must add up",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			violation := checkValidVault(tc.tx, TesSUCCESS, 0, tc.entries, stubView{}, savFixedRules())
			got := ""
			if violation != nil {
				got = violation.Message
			}
			if got != tc.wantMsg {
				t.Fatalf("checkValidVault = %q, want %q", got, tc.wantMsg)
			}
		})
	}
}

func TestValidVault_IOUScaleBoundaryAmendment(t *testing.T) {
	owner, ownerAddr := vvTestAccount(t, 0x11)
	pseudo, pseudoAddr := vvTestAccount(t, 0x22)
	issuer, issuerAddr := vvTestAccount(t, 0x33)
	shareMPTID := keylet.MakeMPTID(1, pseudo)
	vault := func(total string) []byte {
		return vvCraftIOUVault(t, ownerAddr, pseudoAddr, issuerAddr, shareMPTID, total, total)
	}
	baseEntries := func() []InvariantEntry {
		return []InvariantEntry{
			{
				EntryType: entry.TypeVault,
				Before:    vault("10000000000000000"),
				After:     vault("9999999999999995"),
			},
			vvIssuanceEntry(t, pseudo, shareMPTID, 1000, 995),
			vvMPTokenEntry(t, owner, shareMPTID, 1000, 995),
			vvIOULineEntry(t, pseudo, issuer, "10000000000000000", "9999999999999995"),
		}
	}
	tests := []struct {
		name       string
		tx         vvTx
		rules      *amendment.Rules
		wantResult ter.Result
	}{
		{
			name: "withdraw pre-fix",
			tx: vvTx{txType: protocol.TxTypeVaultWithdraw, acct: ownerAddr, flat: map[string]any{
				"Destination": issuerAddr,
			}},
			rules: savRules(), wantResult: ter.TecINVARIANT_FAILED,
		},
		{
			name: "withdraw post-fix",
			tx: vvTx{txType: protocol.TxTypeVaultWithdraw, acct: ownerAddr, flat: map[string]any{
				"Destination": issuerAddr,
			}},
			rules: savFixedRules(), wantResult: ter.TesSUCCESS,
		},
		{
			name: "clawback pre-fix",
			tx: vvTx{txType: protocol.TxTypeVaultClawback, acct: issuerAddr, flat: map[string]any{
				"Holder": ownerAddr,
			}},
			rules: savRules(), wantResult: ter.TecINVARIANT_FAILED,
		},
		{
			name: "clawback post-fix",
			tx: vvTx{txType: protocol.TxTypeVaultClawback, acct: issuerAddr, flat: map[string]any{
				"Holder": ownerAddr,
			}},
			rules: savFixedRules(), wantResult: ter.TesSUCCESS,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			violation := checkValidVault(tc.tx, TesSUCCESS, 0, baseEntries(), stubView{}, tc.rules)
			message := ""
			if violation != nil {
				message = violation.Message
			}
			result := vvInvariantResult(violation)
			if result != tc.wantResult {
				t.Fatalf("result = %s, want %s (violation %q)", result, tc.wantResult, message)
			}
		})
	}
}

func TestValidVault_IOUWithdrawDestinationRounding(t *testing.T) {
	owner, ownerAddr := vvTestAccount(t, 0x11)
	pseudo, pseudoAddr := vvTestAccount(t, 0x22)
	issuer, issuerAddr := vvTestAccount(t, 0x33)
	destination, destinationAddr := vvTestAccount(t, 0x44)
	shareMPTID := keylet.MakeMPTID(1, pseudo)
	vault := func(total string) []byte {
		return vvCraftIOUVault(t, ownerAddr, pseudoAddr, issuerAddr, shareMPTID, total, total)
	}
	entries := func(after string, shares uint64) []InvariantEntry {
		return []InvariantEntry{
			{EntryType: entry.TypeVault, Before: vault("1000"), After: vault(after)},
			vvIssuanceEntry(t, pseudo, shareMPTID, 1000, shares),
			vvMPTokenEntry(t, owner, shareMPTID, 1000, shares),
			vvIOULineEntry(t, pseudo, issuer, "1000", after),
			vvIOULineEntry(t, destination, issuer, "9999999999999995", "10000000000000000"),
		}
	}
	tx := vvTx{txType: protocol.TxTypeVaultWithdraw, acct: ownerAddr, flat: map[string]any{
		"Destination": destinationAddr,
	}}
	tests := []struct {
		name       string
		rules      *amendment.Rules
		entries    []InvariantEntry
		wantResult ter.Result
		wantMsg    string
	}{
		{
			name:       "pre-fix zero-rounded destination",
			rules:      savRules(),
			entries:    entries("994", 994),
			wantResult: ter.TecINVARIANT_FAILED,
			wantMsg:    "withdrawal must increase destination balance",
		},
		{
			name:       "post-fix sub-ULP destruction",
			rules:      savFixedRules(),
			entries:    entries("994", 994),
			wantResult: ter.TesSUCCESS,
		},
		{
			name:       "post-fix exact-ULP destruction",
			rules:      savFixedRules(),
			entries:    entries("985", 985),
			wantResult: ter.TecINVARIANT_FAILED,
			wantMsg:    "withdrawal must change vault and destination balance by equal amount",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			violation := checkValidVault(tx, TesSUCCESS, 0, tc.entries, stubView{}, tc.rules)
			message := ""
			if violation != nil {
				message = violation.Message
			}
			result := vvInvariantResult(violation)
			if result != tc.wantResult {
				t.Fatalf("result = %s, want %s (violation %q)", result, tc.wantResult, message)
			}
			if message != tc.wantMsg {
				t.Fatalf("violation = %q, want %q", message, tc.wantMsg)
			}
		})
	}
}

func TestValidVault_IOUWithdrawDevnetReplays(t *testing.T) {
	decodeAccount := func(address string) [20]byte {
		t.Helper()
		id, err := state.DecodeAccountID(address)
		if err != nil {
			t.Fatalf("DecodeAccountID(%q): %v", address, err)
		}
		return id
	}

	ownerAddr := "r46WNXDDAtSHdh9Rvm5J41j4Ti3GyzM5Sp"
	pseudoAddr := "rLRMvHBbB6JTEBBhehM1JPUVWQMZD4z3Xz"
	issuerAddr := "rKdn3RpnuzPET9woCQuk2SgkbELy6H6W1R"
	pseudo := decodeAccount(pseudoAddr)
	issuer := decodeAccount(issuerAddr)
	shareMPTID := keylet.MakeMPTID(1, pseudo)
	rules := amendment.NewRules([][32]byte{
		amendment.FeatureSingleAssetVault,
		amendment.FeatureFixCleanup3_1_3,
		amendment.FeatureFixCleanup3_2_0,
		amendment.FeatureFixCleanup3_3_0,
	})

	tests := []struct {
		name              string
		depositor         string
		totalBefore       string
		totalAfter        string
		availableBefore   string
		availableAfter    string
		sharesBefore      uint64
		sharesAfter       uint64
		holderBefore      uint64
		holderAfter       uint64
		destinationBefore string
		destinationAfter  string
	}{
		{
			name:              "ledger 4578582 tx 4 D0AE3BBD",
			depositor:         "rsA1zaXz9HQxB4d2fBGUu9r3Ygb2UNNXKv",
			totalBefore:       "54808762.11826391",
			totalAfter:        "52723329.09645424",
			availableBefore:   "54808762.11826391",
			availableAfter:    "52723329.09645424",
			sharesBefore:      54806520867600,
			sharesAfter:       52721173123727,
			holderBefore:      19352057169703,
			holderAfter:       17266709425830,
			destinationBefore: "647862.6713233182",
			destinationAfter:  "2733295.693132984",
		},
		{
			name:              "ledger 4580939 tx 0 966DA1AE",
			depositor:         "rhTUoerSbHpZ5E8FeUCAutQzcfHfRdziRi",
			totalBefore:       "50691895.9212125",
			totalAfter:        "49631799.29673517",
			availableBefore:   "41607962.51892146",
			availableAfter:    "40547865.89444413",
			sharesBefore:      50689501511014,
			sharesAfter:       49629454959751,
			holderBefore:      19005255421867,
			holderAfter:       17945208870604,
			destinationBefore: "994666.4983692964",
			destinationAfter:  "2054763.122846622",
		},
		{
			name:              "ledger 4581017 tx 1 06DF8E74",
			depositor:         "r4VEHkgBRH2iMoBU67MtowpEhSpZ6MWgz2",
			totalBefore:       "54413672.32739238",
			totalAfter:        "53066747.76670765",
			availableBefore:   "53131632.44966958",
			availableAfter:    "51784707.88898485",
			sharesBefore:      54411096988060,
			sharesAfter:       53064236175835,
			holderBefore:      19094084839304,
			holderAfter:       17747224027079,
			destinationBefore: "905825.8066623792",
			destinationAfter:  "2252750.367347105",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			depositor := decodeAccount(tc.depositor)
			entries := []InvariantEntry{
				{
					EntryType: entry.TypeVault,
					Before: vvCraftIOUVault(
						t, ownerAddr, pseudoAddr, issuerAddr, shareMPTID,
						tc.totalBefore, tc.availableBefore),
					After: vvCraftIOUVault(
						t, ownerAddr, pseudoAddr, issuerAddr, shareMPTID,
						tc.totalAfter, tc.availableAfter),
				},
				vvIssuanceEntry(t, pseudo, shareMPTID, tc.sharesBefore, tc.sharesAfter),
				vvMPTokenEntry(t, depositor, shareMPTID, tc.holderBefore, tc.holderAfter),
				vvIOULineEntry(t, pseudo, issuer, tc.availableBefore, tc.availableAfter),
				vvIOULineEntry(t, depositor, issuer, tc.destinationBefore, tc.destinationAfter),
			}
			tx := vvTx{txType: protocol.TxTypeVaultWithdraw, acct: tc.depositor}

			if violation := checkValidVault(tx, TesSUCCESS, 1, entries, stubView{}, rules); violation != nil {
				t.Fatalf("checkValidVault = %q", violation.Message)
			}
		})
	}
}

func TestValidVault_FeePayerAttributionAndZeroNormalization(t *testing.T) {
	account, _ := vvTestAccount(t, 0x11)
	delegate, delegateAddr := vvTestAccount(t, 0x22)
	sponsor, sponsorAddr := vvTestAccount(t, 0x33)
	destination, _ := vvTestAccount(t, 0x44)
	const fee = uint64(10)
	const scale = state.MantissaScaleSmall
	asset := vvAsset{isXRP: true, numberScale: scale}
	fixedRules := amendment.NewRules([][32]byte{
		amendment.FeatureSingleAssetVault,
		amendment.FeatureFixCleanup3_2_0,
		amendment.FeatureFixCleanup3_4_0,
	})
	legacyRules := savRules()
	negativeFeeDelta := vvDelta{delta: vvNumFromI64(-int64(fee), scale)}
	zeroDelta := vvDelta{delta: vvZero(scale)}

	tests := []struct {
		name           string
		rules          *amendment.Rules
		flat           map[string]any
		payer          [20]byte
		payerKnown     bool
		payerPreFunded bool
		id             [20]byte
		delta          vvDelta
		wantPresent    bool
		wantSign       int
	}{
		{
			name:        "legacy ordinary sender is corrected",
			rules:       legacyRules,
			payer:       account,
			id:          account,
			delta:       negativeFeeDelta,
			wantPresent: false,
		},
		{
			name:        "legacy delegate leaves transaction account untouched",
			rules:       legacyRules,
			flat:        map[string]any{"Delegate": delegateAddr},
			payer:       delegate,
			id:          account,
			delta:       negativeFeeDelta,
			wantPresent: true,
			wantSign:    -1,
		},
		{
			name:        "legacy delegate payer is not corrected",
			rules:       legacyRules,
			flat:        map[string]any{"Delegate": delegateAddr},
			payer:       delegate,
			id:          delegate,
			delta:       negativeFeeDelta,
			wantPresent: true,
			wantSign:    -1,
		},
		{
			name:        "fixed ordinary sender is corrected",
			rules:       fixedRules,
			payer:       account,
			id:          account,
			delta:       negativeFeeDelta,
			wantPresent: false,
		},
		{
			name:        "fixed delegate payer is corrected",
			rules:       fixedRules,
			flat:        map[string]any{"Delegate": delegateAddr},
			payer:       delegate,
			id:          delegate,
			delta:       negativeFeeDelta,
			wantPresent: false,
		},
		{
			name:        "zero-length delegate pays the fee",
			rules:       fixedRules,
			flat:        map[string]any{"Delegate": ""},
			id:          [20]byte{},
			delta:       negativeFeeDelta,
			wantPresent: false,
		},
		{
			name:        "zero-length fee sponsor takes precedence over delegate",
			rules:       fixedRules,
			flat:        map[string]any{"Sponsor": "", "SponsorFlags": txcore.SpfSponsorFee, "Delegate": delegateAddr},
			id:          [20]byte{},
			delta:       negativeFeeDelta,
			wantPresent: false,
		},
		{
			name:        "fixed sender remains fee debit under delegation",
			rules:       fixedRules,
			flat:        map[string]any{"Delegate": delegateAddr},
			payer:       delegate,
			id:          account,
			delta:       negativeFeeDelta,
			wantPresent: true,
			wantSign:    -1,
		},
		{
			name:  "fixed co-signed sponsor is corrected",
			rules: fixedRules,
			flat: map[string]any{
				"Sponsor":      sponsorAddr,
				"SponsorFlags": txcore.SpfSponsorFee,
			},
			payer:       sponsor,
			id:          sponsor,
			delta:       negativeFeeDelta,
			wantPresent: false,
		},
		{
			name:           "fixed pre-funded sponsor is not corrected",
			rules:          fixedRules,
			payer:          sponsor,
			payerKnown:     true,
			payerPreFunded: true,
			id:             sponsor,
			delta:          negativeFeeDelta,
			wantPresent:    true,
			wantSign:       -1,
		},
		{
			name:        "fixed unknown third-party zero is normalized",
			rules:       fixedRules,
			payer:       account,
			id:          destination,
			delta:       zeroDelta,
			wantPresent: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checker := &vvChecker{
				deltas:            map[[32]byte]vvDelta{keylet.Account(tc.id).Key: tc.delta},
				fee:               fee,
				flat:              tc.flat,
				txAccountID:       account,
				feePayerID:        tc.payer,
				feePayerKnown:     tc.payerKnown,
				feePayerPreFunded: tc.payerPreFunded,
				rules:             tc.rules,
				numberScale:       scale,
			}
			got, present := checker.deltaAssetsForParty(asset, tc.id)
			if present != tc.wantPresent {
				t.Fatalf("present = %v, want %v (delta=%v)", present, tc.wantPresent, got.delta)
			}
			if present && got.delta.Signum() != tc.wantSign {
				t.Fatalf("delta sign = %d, want %d (delta=%v)", got.delta.Signum(), tc.wantSign, got.delta)
			}
		})
	}
}

func TestValidVault_DirectCheckWithoutFeeContextDoesNotCreditDestination(t *testing.T) {
	owner, ownerAddr := vvTestAccount(t, 0x11)
	pseudo, pseudoAddr := vvTestAccount(t, 0x22)
	destination, destinationAddr := vvTestAccount(t, 0x33)
	shareMPTID := keylet.MakeMPTID(1, pseudo)
	vaultKey := [32]byte{0x55}
	vault := func(total string) []byte {
		return vvCraftVault(t, ownerAddr, pseudoAddr, shareMPTID, total, total, "", "")
	}
	account := func(address string, balance uint64, linkedVault ...[32]byte) []byte {
		ar := &state.AccountRoot{Account: address, Balance: balance, Sequence: 1}
		if len(linkedVault) != 0 {
			ar.Sequence = 0
			ar.VaultID = linkedVault[0]
			ar.Flags = state.LsfDisableMaster | state.LsfDefaultRipple | state.LsfDepositAuth
		}
		return mustSerializeAccount(t, ar)
	}
	entries := []InvariantEntry{
		{Key: vaultKey, EntryType: entry.TypeVault, Before: vault("100"), After: vault("90")},
		vvIssuanceEntry(t, pseudo, shareMPTID, 100, 90),
		vvMPTokenEntry(t, owner, shareMPTID, 100, 90),
		{
			Key:       keylet.Account(pseudo).Key,
			EntryType: entry.TypeAccountRoot,
			Before:    account(pseudoAddr, 100, vaultKey),
			After:     account(pseudoAddr, 90, vaultKey),
		},
		{
			Key:       keylet.Account(destination).Key,
			EntryType: entry.TypeAccountRoot,
			Before:    account(destinationAddr, 0),
			After:     account(destinationAddr, 0),
		},
	}
	tx := vvTxNoContext{
		txType: protocol.TxTypeVaultWithdraw,
		acct:   ownerAddr,
		flat:   map[string]any{"Destination": destinationAddr},
	}
	view := mapView{data: map[[32]byte][]byte{
		keylet.MPTIssuance(shareMPTID).Key: vvCraftIssuance(t, pseudo, 1, 90),
	}}
	violation := CheckInvariants(tx, TesSUCCESS, 10, 10, entries, view, amendment.NewRules([][32]byte{
		amendment.FeatureSingleAssetVault,
		amendment.FeatureFixCleanup3_2_0,
		amendment.FeatureFixCleanup3_4_0,
	}), state.NewNumberContext(state.MantissaScaleSmall, true))
	if violation == nil || !strings.Contains(violation.Message, "one destination balance") {
		t.Fatalf("direct invariant check = %v, want missing destination movement", violation)
	}
}

func TestValidVault_SetCapUsesFlattenedFieldPresence(t *testing.T) {
	const total = int64(100)
	checker := &vvChecker{
		beforeVault: []vvVault{{
			assetsTotal:   vvNumFromI64(total, state.MantissaScaleSmall),
			assetsMaximum: vvNumFromI64(50, state.MantissaScaleSmall),
		}},
		afterVault: []vvVault{{
			assetsTotal:   vvNumFromI64(total, state.MantissaScaleSmall),
			assetsMaximum: vvNumFromI64(50, state.MantissaScaleSmall),
		}},
		flat:  map[string]any{"AssetsMaximum": uint32(50)},
		rules: savFixedRules(),
	}
	if got := checker.finalizeSet(checker.afterVault[0], vvShares{}, nil); got == "" {
		t.Fatal("VaultSet with explicit AssetsMaximum must reject a cap below AssetsTotal")
	}
}

func TestFixedPrecisionAssetsDeployedRepresentability(t *testing.T) {
	scale := state.MantissaScaleLarge
	tests := []struct {
		name  string
		asset vvAsset
		value state.XRPLNumber
		want  bool
	}{
		{
			name:  "xrp represented",
			asset: vvAsset{isXRP: true},
			value: state.NewXRPLNumberScaled(1, 0, scale, state.RoundToNearest),
			want:  true,
		},
		{
			name:  "xrp maximum",
			asset: vvAsset{isXRP: true},
			value: state.NewXRPLNumberScaled(int64(state.MaxNativeDrops), 0, scale, state.RoundToNearest),
			want:  true,
		},
		{
			name:  "xrp above maximum",
			asset: vvAsset{isXRP: true},
			value: state.NewXRPLNumberScaled(int64(state.MaxNativeDrops)+1, 0, scale, state.RoundToNearest),
			want:  false,
		},
		{
			name:  "xrp fractional",
			asset: vvAsset{isXRP: true},
			value: state.NewXRPLNumberScaled(1, -1, scale, state.RoundToNearest),
			want:  false,
		},
		{
			name:  "mpt represented",
			asset: vvAsset{isMPT: true},
			value: state.NewXRPLNumberScaled(7, 0, scale, state.RoundToNearest),
			want:  true,
		},
		{
			name:  "mpt int64 maximum",
			asset: vvAsset{isMPT: true},
			value: state.NewXRPLNumberScaled(9_223_372_036_854_775_807, 0, scale, state.RoundToNearest),
			want:  true,
		},
		{
			name:  "mpt fractional",
			asset: vvAsset{isMPT: true},
			value: state.NewXRPLNumberScaled(7, -1, scale, state.RoundToNearest),
			want:  false,
		},
		{
			name:  "iou represented",
			asset: vvAsset{currency: "USD"},
			value: state.NewXRPLNumberScaled(1_234_567_890_123_456, -15, scale, state.RoundToNearest),
			want:  true,
		},
		{
			name:  "iou seventeen digits",
			asset: vvAsset{currency: "USD"},
			value: state.NewXRPLNumberScaled(12_345_678_901_234_567, -16, scale, state.RoundToNearest),
			want:  false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fixedPrecisionAmountRepresentable(tt.asset, tt.value); got != tt.want {
				t.Fatalf("fixedPrecisionAmountRepresentable(%s) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestValidVault_FixedPrecisionLossUsesDeployedBalance(t *testing.T) {
	_, pseudo, _, _, shareID := vvTestIDs()
	cash := state.NewXRPLNumberScaled(1, 18, state.MantissaScaleLarge, state.RoundToNearest)
	one := state.NewXRPLNumberScaled(1, 0, state.MantissaScaleLarge, state.RoundToNearest)
	account := vvVault{
		asset:      vvAsset{currency: "USD", issuer: pseudo, numberScale: state.MantissaScaleLarge},
		shareMPTID: shareID, leVersion: vault.VaultVersionFixedPrecision,
		assetsAvailable: cash, assetsTotal: cash, assetsDeployed: one, lossUnrealized: one,
	}
	checker := vvChecker{
		beforeVault: []vvVault{account},
		afterVault:  []vvVault{account},
		afterShares: []vvShares{{shareMPTID: shareID, sharesTotal: 1, sharesMax: 1}},
		txType:      protocol.TxTypeLoanManage,
		rules:       amendment.EmptyRules(),
	}
	if got := checker.finalizeUpdate(); got != "" {
		t.Fatalf("loss equal to deployed balance was rejected: %s", got)
	}
}

func TestValidVault_FixedPrecisionCreateStartsWithZeroYield(t *testing.T) {
	checker := vvChecker{view: stubView{}}
	created := vvVault{
		leVersion:       vault.VaultVersionFixedPrecision,
		yieldUnrealized: state.NewXRPLNumberScaled(1, 0, state.MantissaScaleLarge, state.RoundToNearest),
	}
	if got := checker.finalizeCreate(created, vvShares{}); got != "created vault must be empty" {
		t.Fatalf("vault created with yield returned %q", got)
	}
}

func TestValidVault_FixedPrecisionRejectsUnrepresentableAssetsDeployed(t *testing.T) {
	_, pseudo, _, _, shareMPTID := vvTestIDs()
	zero := state.NewXRPLNumberScaled(0, 0, state.MantissaScaleLarge, state.RoundToNearest)
	deployed := state.NewXRPLNumberScaled(1, -1, state.MantissaScaleLarge, state.RoundToNearest)
	asset := vvAsset{isXRP: true, numberScale: state.MantissaScaleLarge}
	vaultState := vvVault{
		asset:           asset,
		pseudoID:        pseudo,
		shareMPTID:      shareMPTID,
		assetsTotal:     zero,
		assetsAvailable: zero,
		assetsDeployed:  deployed,
		leVersion:       vault.VaultVersionFixedPrecision,
	}
	checker := &vvChecker{
		beforeVault: []vvVault{vaultState},
		afterVault:  []vvVault{vaultState},
		afterShares: []vvShares{{shareMPTID: shareMPTID, sharesTotal: 1, sharesMax: 1}},
		txType:      protocol.TxTypeVaultSet,
		rules:       savFixedRules(),
	}
	if got := checker.finalizeUpdate(); !strings.Contains(got, "exactly representable") {
		t.Fatalf("finalizeUpdate() = %q, want exact-representability violation", got)
	}
}

func TestValidVault_FixedPrecisionZeroSharesRejectsAssetsDeployed(t *testing.T) {
	_, pseudo, _, _, shareMPTID := vvTestIDs()
	zero := state.NewXRPLNumberScaled(0, 0, state.MantissaScaleLarge, state.RoundToNearest)
	vaultState := vvVault{
		asset:           vvAsset{isXRP: true, numberScale: state.MantissaScaleLarge},
		pseudoID:        pseudo,
		shareMPTID:      shareMPTID,
		assetsTotal:     zero,
		assetsAvailable: zero,
		assetsDeployed:  state.NewXRPLNumberScaled(1, 0, state.MantissaScaleLarge, state.RoundToNearest),
		leVersion:       vault.VaultVersionFixedPrecision,
	}
	checker := &vvChecker{
		beforeVault: []vvVault{vaultState},
		afterVault:  []vvVault{vaultState},
		afterShares: []vvShares{{shareMPTID: shareMPTID, sharesMax: 1}},
		txType:      protocol.TxTypeVaultSet,
		rules:       savFixedRules(),
	}
	if got := checker.finalizeUpdate(); !strings.Contains(got, "zero sized vault must have no AssetsDeployed") {
		t.Fatalf("finalizeUpdate() = %q, want zero-share AssetsDeployed violation", got)
	}
}

func TestValidVault_FixedPrecisionBalanceWriters(t *testing.T) {
	_, _, _, _, shareMPTID := vvTestIDs()
	scale := state.MantissaScaleLarge
	value := func(mantissa int64) state.XRPLNumber {
		return state.NewXRPLNumberScaled(mantissa, 0, scale, state.RoundToNearest)
	}
	before := vvVault{
		asset:           vvAsset{isXRP: true, numberScale: scale},
		shareMPTID:      shareMPTID,
		assetsTotal:     value(3),
		assetsAvailable: value(2),
		assetsDeployed:  value(1),
		leVersion:       vault.VaultVersionFixedPrecision,
	}
	after := before
	after.assetsTotal = value(4)
	after.assetsDeployed = value(2)
	after.yieldUnrealized = value(1)
	for _, test := range []struct {
		name   string
		txType TxType
		want   string
	}{
		{name: "VaultSet cannot write", txType: protocol.TxTypeVaultSet, want: "must not change AssetsDeployed"},
		{name: "LoanSet can write", txType: protocol.TxTypeLoanSet},
		{name: "LoanPay can write", txType: protocol.TxTypeLoanPay},
		{name: "LoanManage can write", txType: protocol.TxTypeLoanManage},
	} {
		t.Run(test.name, func(t *testing.T) {
			checker := &vvChecker{
				beforeVault: []vvVault{before},
				afterVault:  []vvVault{after},
				afterShares: []vvShares{{shareMPTID: shareMPTID, sharesTotal: 1, sharesMax: 1}},
				txType:      test.txType,
				rules:       savFixedRules(),
			}
			got := checker.finalizeUpdate()
			if test.want == "" {
				if got != "" {
					t.Fatalf("finalizeUpdate() = %q, want success", got)
				}
				return
			}
			if !strings.Contains(got, test.want) {
				t.Fatalf("finalizeUpdate() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestValidVault_LegacyLossWriterRestrictionsRemain(t *testing.T) {
	_, _, _, _, shareMPTID := vvTestIDs()
	scale := state.MantissaScaleSmall
	value := func(mantissa int64) state.XRPLNumber {
		return state.NewXRPLNumberScaled(mantissa, 0, scale, state.RoundToNearest)
	}
	before := vvVault{
		asset:           vvAsset{isXRP: true, numberScale: scale},
		shareMPTID:      shareMPTID,
		assetsTotal:     value(3),
		assetsAvailable: value(2),
		lossUnrealized:  value(0),
		leVersion:       vault.VaultVersionCashBasis,
	}
	after := before
	after.lossUnrealized = value(1)
	for _, test := range []struct {
		name   string
		txType TxType
		want   string
	}{
		{name: "VaultSet cannot write loss", txType: protocol.TxTypeVaultSet, want: "must not change loss unrealized"},
		{name: "LoanPay can write loss", txType: protocol.TxTypeLoanPay},
		{name: "LoanManage can write loss", txType: protocol.TxTypeLoanManage},
	} {
		t.Run(test.name, func(t *testing.T) {
			checker := &vvChecker{
				beforeVault: []vvVault{before},
				afterVault:  []vvVault{after},
				afterShares: []vvShares{{shareMPTID: shareMPTID, sharesTotal: 1, sharesMax: 1}},
				txType:      test.txType,
				rules:       savRules(),
			}
			got := checker.finalizeUpdate()
			if test.want == "" {
				if got != "" {
					t.Fatalf("finalizeUpdate() = %q, want success", got)
				}
				return
			}
			if !strings.Contains(got, test.want) {
				t.Fatalf("finalizeUpdate() = %q, want %q", got, test.want)
			}
		})
	}
}
