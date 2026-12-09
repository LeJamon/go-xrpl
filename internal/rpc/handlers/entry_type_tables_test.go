package handlers

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/protocol"
)

// Account object types rippled's account_objects deletionBlockers list omits:
// AccountDelete removes the first nine with the account, and rippled does not
// list the rest.
var accountObjectNonBlockers = map[string]bool{
	"Offer":          true,
	"SignerList":     true,
	"Ticket":         true,
	"DepositPreauth": true,
	"NFTokenOffer":   true,
	"DID":            true,
	"Oracle":         true,
	"Credential":     true,
	"Delegate":       true,
	"AccountRoot":    true,
	"AMM":            true,
	"LoanBroker":     true,
	"Loan":           true,
}

// Account object types for which rippled's isLedgerEntrySupportedBySponsorship
// is false, so the sponsored filter treats them as unsponsored.
var unsponsoredAccountObjectTypes = map[string]bool{
	"AccountRoot":                     true,
	"AMM":                             true,
	"Bridge":                          true,
	"DID":                             true,
	"LoanBroker":                      true,
	"Loan":                            true,
	"NFTokenOffer":                    true,
	"Offer":                           true,
	"Oracle":                          true,
	"PermissionedDomain":              true,
	"Sponsorship":                     true,
	"Ticket":                          true,
	"Vault":                           true,
	"XChainOwnedClaimID":              true,
	"XChainOwnedCreateAccountClaimID": true,
}

// ledgerEntryAliases are the selectors rippled's ledger_entry accepts besides
// each type's RPC name and "index".
var ledgerEntryAliases = map[string]string{
	"account_root": "AccountRoot",
	"ripple_state": "RippleState",
}

func activeLedgerEntryTypes(t *testing.T) []protocol.LedgerEntryTypeInfo {
	t.Helper()
	var active []protocol.LedgerEntryTypeInfo
	for _, info := range protocol.LedgerEntryTypes() {
		if info.Deprecated {
			continue
		}
		if info.RPCName == "" {
			t.Errorf("%s has no RPC name, so no RPC filter can select it", info.Name)
			continue
		}
		active = append(active, info)
	}
	return active
}

func requireKnownTypes(t *testing.T, table string, names map[string]bool) {
	t.Helper()
	for name := range names {
		if info, ok := protocol.LedgerEntryTypeByName(name); !ok || info.Deprecated {
			t.Errorf("%s names %q, which is not an active ledger entry type", table, name)
		}
	}
}

func TestAccountObjectsTablesDecideEveryLedgerEntryType(t *testing.T) {
	for _, info := range activeLedgerEntryTypes(t) {
		raw, err := json.Marshal(info.RPCName)
		if err != nil {
			t.Fatal(err)
		}
		_, filterErr := accountObjectTypeFilter(raw, false)
		notAccountObject := filterErr != nil
		blocker := slices.Contains(deletionBlockerFilter, info.Type)
		if countTrue(notAccountObject, blocker, accountObjectNonBlockers[info.Name]) != 1 {
			t.Errorf("%s needs exactly one deletion_blockers_only decision: rejected by the type filter, in deletionBlockerFilter, or in accountObjectNonBlockers", info.Name)
		}
		// RippleState sponsorship is read from HighSponsor and LowSponsor.
		if countTrue(notAccountObject, info.Name == "RippleState", sponsorshipSupportedObjectTypes[info.Name], unsponsoredAccountObjectTypes[info.Name]) != 1 {
			t.Errorf("%s needs exactly one sponsored-filter decision: sponsorshipSupportedObjectTypes or unsponsoredAccountObjectTypes", info.Name)
		}
	}
	for _, typ := range deletionBlockerFilter {
		if info, ok := protocol.LedgerEntryTypeByCode(typ); !ok || info.Deprecated {
			t.Errorf("deletionBlockerFilter names %v, which is not an active ledger entry type", typ)
		}
	}
	requireKnownTypes(t, "sponsorshipSupportedObjectTypes", sponsorshipSupportedObjectTypes)
	requireKnownTypes(t, "accountObjectNonBlockers", accountObjectNonBlockers)
	requireKnownTypes(t, "unsponsoredAccountObjectTypes", unsponsoredAccountObjectTypes)
}

// rippled builds its ledger_entry selectors from every LEDGER_ENTRY in
// ledger_entries.macro, so no active type is exempt.
func TestLedgerEntrySelectorsCoverEveryLedgerEntryType(t *testing.T) {
	want := make(map[string]string)
	for _, info := range activeLedgerEntryTypes(t) {
		want[info.RPCName] = info.Name
	}
	for selector, name := range ledgerEntryAliases {
		want[selector] = name
	}

	got := make(map[string]string)
	for _, filter := range ledgerEntryFilterTypes {
		if _, duplicate := got[filter.key]; duplicate {
			t.Errorf("ledgerEntryFilterTypes lists %q twice", filter.key)
		}
		got[filter.key] = filter.typeName
	}
	for selector, name := range want {
		if got[selector] != name {
			t.Errorf("ledgerEntryFilterTypes[%q] = %q, want %s", selector, got[selector], name)
		}
	}
	for selector := range got {
		if _, ok := want[selector]; !ok {
			t.Errorf("ledgerEntryFilterTypes has unknown selector %q", selector)
		}
	}

	want["index"] = ""
	seen := make(map[string]bool)
	for _, selector := range ledgerEntrySelectorFields {
		if seen[selector] {
			t.Errorf("ledgerEntrySelectorFields lists %q twice", selector)
		}
		seen[selector] = true
		if _, ok := want[selector]; !ok {
			t.Errorf("ledgerEntrySelectorFields has unknown selector %q", selector)
		}
	}
	for selector, name := range want {
		if !seen[selector] {
			t.Errorf("ledgerEntrySelectorFields lacks %q (%s), so it is not counted as a selector", selector, name)
		}
	}
}

func countTrue(decisions ...bool) int {
	n := 0
	for _, decided := range decisions {
		if decided {
			n++
		}
	}
	return n
}
