package mpt

import (
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	xrpllog "github.com/LeJamon/go-xrpl/log"
)

const (
	mptDomainNonZero = "1111111111111111111111111111111111111111111111111111111111111111"
	mptDomainZero    = "0000000000000000000000000000000000000000000000000000000000000000"
	mptIssuanceID    = "000000000000000000000000000000000000000000000001"
)

func mptDomainGate(amendments [][32]byte) bool {
	var domains, vault bool
	for _, id := range amendments {
		domains = domains || id == amendment.FeaturePermissionedDomains
		vault = vault || id == amendment.FeatureSingleAssetVault
	}
	return domains && vault
}

func parsedSetDomain(t *testing.T, domain string) *MPTokenIssuanceSet {
	t.Helper()
	m := &MPTokenIssuanceSet{}
	data := []byte(`{"TransactionType":"MPTokenIssuanceSet","Account":"rAlice","MPTokenIssuanceID":"` + mptIssuanceID + `","DomainID":"` + domain + `"}`)
	if err := json.Unmarshal(data, m); err != nil {
		t.Fatalf("parse set: %v", err)
	}
	return m
}

func TestMPTokenIssuanceCreateDomainPresence(t *testing.T) {
	requireAuth := ptrUint32AccountSet(MPTokenIssuanceCreateFlagRequireAuth)
	tests := []struct {
		name string
		m    *MPTokenIssuanceCreate
		want string
	}{
		{"typed nonzero", func() *MPTokenIssuanceCreate {
			m := NewMPTokenIssuanceCreate("rAlice")
			m.DomainID, m.Flags = ptrStringMPT(mptDomainNonZero), requireAuth
			return m
		}(), ""},
		{"typed zero", func() *MPTokenIssuanceCreate {
			m := NewMPTokenIssuanceCreate("rAlice")
			m.DomainID, m.Flags = ptrStringMPT(mptDomainZero), requireAuth
			return m
		}(), "temMALFORMED: 256-bit hash must be non-zero"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.m.DomainID == nil || !mptDomainGate(tt.m.RequiredAmendments()) {
				t.Fatal("DomainID presence did not select both amendment gates")
			}
			err := preflightMPTFlags(tt.m, amendment.AllSupportedRules())
			if (err == nil && tt.want != "") || (err != nil && err.Error() != tt.want) {
				t.Fatalf("Validate() = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestMPTokenIssuanceCreateTypedDomainApply(t *testing.T) {
	accountID, sequence := [20]byte{1}, uint32(1)
	flags := MPTokenIssuanceCreateFlagRequireAuth
	m := NewMPTokenIssuanceCreate(state.EncodeAccountIDSafe(accountID))
	m.Sequence, m.Flags, m.DomainID = &sequence, &flags, ptrStringMPT(mptDomainNonZero)
	view := &confidentialAuthorizeView{entries: map[[32]byte][]byte{}, rules: amendment.EmptyRules()}
	ctx := &tx.ApplyContext{
		View: view, Account: &state.AccountRoot{Account: state.EncodeAccountIDSafe(accountID), Balance: 1_000_000_000}, AccountID: accountID,
		Config: tx.EngineConfig{Rules: view.rules}, Log: xrpllog.Discard(),
	}
	if got := m.Apply(ctx); got != ter.TesSUCCESS {
		t.Fatalf("Apply() = %v", got)
	}
	key := keylet.MPTIssuance(keylet.MakeMPTID(sequence, accountID))
	issuance, err := state.ParseMPTokenIssuance(view.entries[key.Key])
	if err != nil || issuance.DomainID == nil || *issuance.DomainID != mptDomainNonZero {
		t.Fatalf("persisted DomainID = %v, want %q (err=%v)", issuance.DomainID, mptDomainNonZero, err)
	}
}

func TestMPTokenIssuanceSetDomainPresenceAndMutation(t *testing.T) {
	sav := amendment.NewRules([][32]byte{amendment.FeatureSingleAssetVault})
	typed := NewMPTokenIssuanceSet("rAlice", mptIssuanceID)
	typed.DomainID = ptrStringMPT(mptDomainNonZero)
	parsedZero := parsedSetDomain(t, mptDomainZero)
	parsedAbsent := &MPTokenIssuanceSet{}
	if err := json.Unmarshal([]byte(`{"TransactionType":"MPTokenIssuanceSet","Account":"rAlice","MPTokenIssuanceID":"`+mptIssuanceID+`"}`), parsedAbsent); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		m    *MPTokenIssuanceSet
		want string
	}{
		{"typed update", typed, ""},
		{"parsed clear", parsedZero, ""},
		{"parsed absent", parsedAbsent, "temMALFORMED: MPTokenIssuanceSet changes nothing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if (tt.m.DomainID != nil) != mptDomainGate(tt.m.RequiredAmendments()) {
				t.Fatalf("DomainID=%v amendment gate mismatch", tt.m.DomainID != nil)
			}
			err := preflightMPTSet(tt.m, sav)
			if (err == nil && tt.want != "") || (err != nil && err.Error() != tt.want) {
				t.Fatalf("preflight = %v, want %q", err, tt.want)
			}
		})
	}

	for _, tt := range []struct {
		name    string
		m       *MPTokenIssuanceSet
		initial *string
		want    *string
	}{
		{"typed update", typed, nil, ptrStringMPT(mptDomainNonZero)},
		{"parsed clear", parsedZero, ptrStringMPT(mptDomainNonZero), nil},
	} {
		t.Run(tt.name+" state", func(t *testing.T) {
			key := keylet.MPTIssuance([24]byte{1})
			view := &confidentialAuthorizeView{entries: map[[32]byte][]byte{}, rules: amendment.AllSupportedRules()}
			issuance := &state.MPTokenIssuanceData{Issuer: [20]byte{1}, Sequence: 1, DomainID: tt.initial}
			ctx := &tx.ApplyContext{View: view, Config: tx.EngineConfig{Rules: view.rules}, Log: xrpllog.Discard()}
			if got := tt.m.setIssuance(ctx, key, issuance, 0); got != ter.TesSUCCESS {
				t.Fatalf("setIssuance() = %v", got)
			}
			persisted, err := state.ParseMPTokenIssuance(view.entries[key.Key])
			if err != nil || (persisted.DomainID == nil) != (tt.want == nil) || tt.want != nil && *persisted.DomainID != *tt.want {
				t.Fatalf("persisted DomainID = %v, want %v (err=%v)", persisted.DomainID, tt.want, err)
			}
		})
	}
}

func TestMPTokenIssuanceDomainNullReuse(t *testing.T) {
	create, set := NewMPTokenIssuanceCreate("rAlice"), NewMPTokenIssuanceSet("rAlice", mptIssuanceID)
	for _, load := range []func([]byte) error{
		func(data []byte) error { return json.Unmarshal(data, create) },
		func(data []byte) error { return json.Unmarshal(data, set) },
	} {
		if err := load([]byte(`{"DomainID":"` + mptDomainNonZero + `"}`)); err != nil {
			t.Fatal(err)
		}
		if err := load([]byte(`{"DomainID":null}`)); err != nil {
			t.Fatal(err)
		}
	}
	if create.DomainID != nil || set.DomainID != nil {
		t.Fatalf("null reuse left DomainID present: create=%v set=%v", create.DomainID, set.DomainID)
	}
}
