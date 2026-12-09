package invariants

import (
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

type confidentialMPTView struct {
	stubView
	entries map[keylet.Keylet][]byte
	readErr error
}

func (v confidentialMPTView) Read(k keylet.Keylet) ([]byte, error) {
	if v.readErr != nil {
		return nil, v.readErr
	}
	return v.entries[k], nil
}

func mustSerializeConfidentialToken(t *testing.T, token *state.MPTokenData) []byte {
	t.Helper()
	data, err := state.SerializeMPToken(token)
	if err != nil {
		t.Fatalf("SerializeMPToken: %v", err)
	}
	return data
}

func TestValidConfidentialMPTokenConservation(t *testing.T) {
	issuer := [20]byte{1}
	holder := [20]byte{2}
	id := keylet.MakeMPTID(3, issuer)
	beforeIssuance := mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 3, OutstandingAmount: 100,
		Flags: entry.LsfMPTCanHoldConfidentialBalance,
	})
	afterIssuance := mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 3, OutstandingAmount: 100, ConfidentialOutstandingAmount: 10,
		Flags: entry.LsfMPTCanHoldConfidentialBalance,
	})
	beforeToken := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: holder, MPTokenIssuanceID: id, MPTAmount: 100,
	})
	afterToken := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: holder, MPTokenIssuanceID: id, MPTAmount: 90,
		ConfidentialBalanceInbox:    []byte{1},
		ConfidentialBalanceSpending: []byte{2},
		IssuerEncryptedBalance:      []byte{3},
		HolderEncryptionKey:         []byte{4},
	})
	changes := []InvariantEntry{
		{EntryType: entry.TypeMPTokenIssuance, Before: beforeIssuance, After: afterIssuance},
		{EntryType: entry.TypeMPToken, Before: beforeToken, After: afterToken},
	}
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypeConfidentialMPTConvert}, TesSUCCESS, changes, stubView{}, nil); violation != nil {
		t.Fatalf("balanced Convert invariant = %v", violation)
	}

	afterIssuance = mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 3, OutstandingAmount: 100, ConfidentialOutstandingAmount: 9,
		Flags: entry.LsfMPTCanHoldConfidentialBalance,
	})
	changes[0].After = afterIssuance
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypeConfidentialMPTConvert}, TesSUCCESS, changes, stubView{}, nil); violation == nil {
		t.Fatal("unbalanced Convert passed")
	}

	changes[0].After = beforeIssuance
	rules := mptTransferRules(amendment.FeatureMPTokensV2)
	for _, kind := range []TxType{protocol.TxTypeConfidentialMPTMirrorUpdate, protocol.TxTypeConfidentialMPTHolderKeyUpdate} {
		t.Run(kind.String(), func(t *testing.T) {
			tx := stubTx{txType: kind}
			if violation := checkValidMPTBalanceChanges(tx, TesSUCCESS, changes, stubView{}, rules); violation != nil {
				t.Fatalf("ordinary MPT invariant ran for %v: %v", kind, violation)
			}
			if violation := checkValidConfidentialMPToken(tx, TesSUCCESS, changes, stubView{}, rules); violation == nil {
				t.Fatal("confidential MPT invariant allowed a public balance change")
			}
		})
	}
}

func TestValidConfidentialMPTokenStateRules(t *testing.T) {
	issuer := [20]byte{1}
	holder := [20]byte{2}
	id := keylet.MakeMPTID(3, issuer)
	issuance := &state.MPTokenIssuanceData{Issuer: issuer, Sequence: 3, OutstandingAmount: 100}
	view := confidentialMPTView{entries: map[keylet.Keylet][]byte{
		keylet.MPTIssuance(id): mustSerializeMPTIssuance(t, issuance),
	}}

	inconsistent := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: holder, MPTokenIssuanceID: id, ConfidentialBalanceInbox: []byte{1},
	})
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypePayment}, TesSUCCESS,
		[]InvariantEntry{{EntryType: entry.TypeMPToken, After: inconsistent}}, view, nil); violation == nil {
		t.Fatal("inconsistent confidential fields passed")
	}

	before := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: holder, MPTokenIssuanceID: id,
		ConfidentialBalanceInbox: []byte{1}, ConfidentialBalanceSpending: []byte{2},
		IssuerEncryptedBalance: []byte{3}, ConfidentialBalanceVersion: 7,
	})
	after := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: holder, MPTokenIssuanceID: id,
		ConfidentialBalanceInbox: []byte{1}, ConfidentialBalanceSpending: []byte{4},
		IssuerEncryptedBalance: []byte{3}, ConfidentialBalanceVersion: 7,
	})
	issuance.Flags = entry.LsfMPTCanHoldConfidentialBalance
	view.entries[keylet.MPTIssuance(id)] = mustSerializeMPTIssuance(t, issuance)
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypeConfidentialMPTMergeInbox}, TesSUCCESS,
		[]InvariantEntry{{EntryType: entry.TypeMPToken, Before: before, After: after}}, view, nil); violation == nil {
		t.Fatal("spending change without version increment passed")
	}
}

func TestConfidentialMPTEmptyBalanceFields(t *testing.T) {
	issuer := [20]byte{1}
	id := keylet.MakeMPTID(3, issuer)
	encode := func(token state.MPTokenData) []byte {
		token.Account = [20]byte{2}
		token.MPTokenIssuanceID = id
		return mustSerializeConfidentialToken(t, &token)
	}
	noBalances := encode(state.MPTokenData{})
	coreBalances := state.MPTokenData{
		ConfidentialBalanceInbox: []byte{}, ConfidentialBalanceSpending: []byte{}, IssuerEncryptedBalance: []byte{},
	}
	core := encode(coreBalances)
	withAuditor := coreBalances
	withAuditor.AuditorEncryptedBalance = []byte{}

	for _, tc := range []struct {
		name            string
		before, after   []byte
		capable, erased bool
		want            string
	}{
		{name: "inbox alone", after: encode(state.MPTokenData{ConfidentialBalanceInbox: []byte{}}), capable: true, want: "MPToken encrypted field existence inconsistency"},
		{name: "auditor alone", after: encode(state.MPTokenData{AuditorEncryptedBalance: []byte{}}), capable: true, want: "MPToken encrypted field existence inconsistency"},
		{name: "core fields with capability", after: core, capable: true},
		{name: "add empty auditor without capability", before: core, after: encode(withAuditor), want: "MPToken encrypted fields changed without issuance capability"},
		{name: "unchanged core fields", before: core, after: core},
		{name: "remove empty spending without changing version", before: core, after: noBalances, capable: true, want: "ConfidentialBalanceSpending changed without ConfidentialBalanceVersion"},
		{name: "remove empty spending with new version", before: core, after: encode(state.MPTokenData{ConfidentialBalanceVersion: 1}), capable: true},
		{name: "erase with confidential outstanding", before: core, after: core, capable: true, erased: true, want: "MPToken deleted with encrypted fields while ConfidentialOutstandingAmount is non-zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuance := state.MPTokenIssuanceData{Issuer: issuer, Sequence: 3, OutstandingAmount: 1, ConfidentialOutstandingAmount: 1}
			if tc.capable {
				issuance.Flags = entry.LsfMPTCanHoldConfidentialBalance
			}
			view := confidentialMPTView{entries: map[keylet.Keylet][]byte{
				keylet.MPTIssuance(id): mustSerializeMPTIssuance(t, &issuance),
			}}
			change := InvariantEntry{EntryType: entry.TypeMPToken, Before: tc.before, After: tc.after}
			if tc.erased {
				change.IsDelete, change.DeleteFinal, change.After = true, tc.after, nil
			}
			changes := withImageCaches([]InvariantEntry{change})
			v := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypePayment}, TesSUCCESS, changes, view, nil)
			if tc.want == "" {
				if v != nil {
					t.Fatalf("unexpected violation: %v", v)
				}
			} else if v == nil || v.Message != tc.want {
				t.Fatalf("violation = %v, want %q", v, tc.want)
			}
		})
	}
}

func TestValidConfidentialMPTokenDeletionGuard(t *testing.T) {
	issuer := [20]byte{1}
	holder := [20]byte{2}
	id := keylet.MakeMPTID(3, issuer)
	token := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: holder, MPTokenIssuanceID: id, MPTAmount: 5,
	})
	deleted := []InvariantEntry{{EntryType: entry.TypeMPToken, Before: token, IsDelete: true}}
	issuance := &state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 3, OutstandingAmount: 100,
		Flags: entry.LsfMPTCanHoldConfidentialBalance,
	}
	view := confidentialMPTView{entries: map[keylet.Keylet][]byte{
		keylet.MPTIssuance(id): mustSerializeMPTIssuance(t, issuance),
	}}
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypeMPTokenAuthorize}, TesSUCCESS, deleted, view, nil); violation != nil {
		t.Fatalf("deletion with zero confidential outstanding = %v", violation)
	}

	issuance.ConfidentialOutstandingAmount = 1
	view.entries[keylet.MPTIssuance(id)] = mustSerializeMPTIssuance(t, issuance)
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypeMPTokenAuthorize}, TesSUCCESS, deleted, view, nil); violation == nil {
		t.Fatal("deletion with non-zero confidential outstanding passed")
	}
}

func TestValidConfidentialMPTokenDeletionGuardIsOrderIndependent(t *testing.T) {
	issuer := [20]byte{1}
	id := keylet.MakeMPTID(3, issuer)
	nonempty := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: [20]byte{2}, MPTokenIssuanceID: id, ConfidentialBalanceInbox: []byte{1},
		ConfidentialBalanceSpending: []byte{2}, IssuerEncryptedBalance: []byte{3},
	})
	empty := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: [20]byte{3}, MPTokenIssuanceID: id,
	})
	issuance := mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 3, OutstandingAmount: 100, ConfidentialOutstandingAmount: 1,
		Flags: entry.LsfMPTCanHoldConfidentialBalance,
	})
	view := confidentialMPTView{entries: map[keylet.Keylet][]byte{keylet.MPTIssuance(id): issuance}}
	deleted := func(data []byte) InvariantEntry {
		return InvariantEntry{EntryType: entry.TypeMPToken, Before: data, DeleteFinal: data, IsDelete: true}
	}

	orders := [][]InvariantEntry{{deleted(nonempty), deleted(empty)}, {deleted(empty), deleted(nonempty)}}
	for i, changes := range orders {
		if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypeMPTokenAuthorize}, TesSUCCESS, changes, view, nil); violation == nil {
			t.Fatalf("deletion order %d passed", i)
		}
	}
}

func TestValidConfidentialMPTokenChecksDeleteFinalImage(t *testing.T) {
	issuer := [20]byte{1}
	id := keylet.MakeMPTID(3, issuer)
	before := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: [20]byte{2}, MPTokenIssuanceID: id,
	})
	final := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: [20]byte{2}, MPTokenIssuanceID: id, ConfidentialBalanceInbox: []byte{1},
	})
	issuance := mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{
		Issuer: issuer, Sequence: 3, OutstandingAmount: 100,
		Flags: entry.LsfMPTCanHoldConfidentialBalance,
	})
	view := confidentialMPTView{entries: map[keylet.Keylet][]byte{keylet.MPTIssuance(id): issuance}}
	changes := []InvariantEntry{{
		EntryType: entry.TypeMPToken, Before: before, DeleteFinal: final, IsDelete: true,
	}}
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypeMPTokenAuthorize}, TesSUCCESS, changes, view, nil); violation == nil {
		t.Fatal("inconsistent final pre-delete image passed")
	}
}

func TestValidConfidentialMPTokenReadError(t *testing.T) {
	issuer := [20]byte{1}
	id := keylet.MakeMPTID(3, issuer)
	after := mustSerializeConfidentialToken(t, &state.MPTokenData{
		Account: [20]byte{2}, MPTokenIssuanceID: id,
	})
	view := confidentialMPTView{readErr: errors.New("read failed")}
	changes := []InvariantEntry{{EntryType: entry.TypeMPToken, After: after}}
	if violation := checkValidConfidentialMPToken(stubTx{txType: protocol.TxTypePayment}, TesSUCCESS, changes, view, nil); violation == nil {
		t.Fatal("issuance read error passed")
	}
}

func TestValidConfidentialMPTokenPublicBalanceErase(t *testing.T) {
	issuer := [20]byte{1}
	holder := [20]byte{2}
	id := keylet.MakeMPTID(3, issuer)
	view := confidentialMPTView{entries: map[keylet.Keylet][]byte{
		keylet.MPTIssuance(id): mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{
			Issuer: issuer, Sequence: 3, OutstandingAmount: 100, ConfidentialOutstandingAmount: 10,
			Flags: entry.LsfMPTCanHoldConfidentialBalance,
		}),
	}}
	// A holder with no confidential state drains and erases its MPToken while
	// another holder of the issuance keeps a confidential balance.
	erased := []InvariantEntry{{
		EntryType:   entry.TypeMPToken,
		Before:      mustSerializeConfidentialToken(t, &state.MPTokenData{Account: holder, MPTokenIssuanceID: id, MPTAmount: 5}),
		DeleteFinal: mustSerializeConfidentialToken(t, &state.MPTokenData{Account: holder, MPTokenIssuanceID: id}),
		IsDelete:    true,
	}}
	withdraw := stubTx{txType: protocol.TxTypeAMMWithdraw}
	if violation := checkValidConfidentialMPToken(withdraw, TesSUCCESS, erased, view, amendment.NewRules(nil)); violation == nil {
		t.Fatal("pre-fixCleanup3_5_0 drain-then-erase must trip the confidential gate")
	}
	fixed := amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_5_0})
	if violation := checkValidConfidentialMPToken(withdraw, TesSUCCESS, erased, view, fixed); violation != nil {
		t.Fatalf("fixCleanup3_5_0 drain-then-erase: unexpected violation %v", violation)
	}
}
