// Copyright (c) 2024-2025. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package amendment

import "testing"

// unknownAmendment is a hash not present in the registry.
var unknownAmendment = [32]byte{0xDE, 0xAD, 0xBE, 0xEF}

func TestProvisionalAmendmentReplacement(t *testing.T) {
	table := NewTable()
	named, anonymous := [32]byte{1}, [32]byte{2}
	table.Enable(FeatureDID)
	table.SetProvisionalLedger(257,
		map[[32]byte]bool{FeatureDID: true, unknownAmendment: true},
		map[[32]byte]uint32{anonymous: 123, named: 456},
	)
	if !table.IsBlocked() || table.NeedValidatedLedger(257) {
		t.Fatal("the provisional ledger was not installed")
	}
	table.AddEntry(named, "operator")
	table.UpVote(named)
	confirmed := table.Clone()
	confirmed.ResolveProvisionalLedger(false)
	if !confirmed.IsBlocked() || confirmed.NeedValidatedLedger(257) {
		t.Fatal("confirming the same ledger lost its amendment state")
	}

	table.ResolveProvisionalLedger(true)
	if !table.IsBlocked() || !table.HasUnsupportedEnabled() || !table.NeedValidatedLedger(257) {
		t.Fatal("the startup block must remain until the replacement is available")
	}
	table.DoValidatedLedger(257, map[[32]byte]bool{FeatureAMM: true}, nil)
	if table.IsBlocked() || table.HasUnsupportedEnabled() || table.NeedValidatedLedger(257) || !table.IsEnabled(FeatureAMM) {
		t.Fatal("the rejected ledger still blocks validation or the replacement was not installed")
	}
	if _, ok := table.FirstUnsupportedExpected(); ok {
		t.Fatal("retained the rejected ledger's majority projection")
	}
	if _, ok := table.EntryName(anonymous); ok {
		t.Fatal("retained the rejected ledger's anonymous entry")
	}
	if name, ok := table.EntryName(named); !ok || name != "operator" || !table.IsUpVoted(named) {
		t.Fatal("replacement dropped the operator entry")
	}
	if !table.IsEnabled(FeatureDID) || table.IsEnabled(unknownAmendment) {
		t.Fatal("replacement must remove only provisional activations")
	}
}

func TestProvisionalParentAfterUnsupportedActivation(t *testing.T) {
	for _, replace := range []bool{false, true} {
		table := NewTable()
		table.SetProvisionalLedger(512, nil, nil)
		table.RecordFeatureActivations([][32]byte{unknownAmendment})
		if !table.IsBlocked() || !table.HasUnsupportedEnabled() {
			t.Fatal("activation must block immediately")
		}
		table.ResolveProvisionalLedger(replace)
		if replace {
			table.DoValidatedLedger(512, nil, nil)
		}
		if !table.IsBlocked() || !table.HasUnsupportedEnabled() || !table.FeatureSnapshot().IsEnabled(unknownAmendment) {
			t.Fatalf("lost activation when resolving provisional parent, replaced %t", replace)
		}
	}
}

func TestProvisionalMajorityWarning(t *testing.T) {
	table := NewTable()
	table.SetProvisionalLedger(257, nil, map[[32]byte]uint32{unknownAmendment: 123})
	confirmed := table.Clone()
	confirmed.ResolveProvisionalLedger(false)
	date, warned := confirmed.UnsupportedMajorityWarning()
	if !warned || date == nil || *date != 123+majorityTimeSeconds {
		t.Fatal("confirmation lost the startup warning")
	}
	*date = 0
	if at, ok := confirmed.FirstUnsupportedExpected(); !ok || at != 123+majorityTimeSeconds {
		t.Fatal("the warning exposed the table's projected date")
	}
	table.ResolveProvisionalLedger(true)
	table.DoValidatedLedger(257, nil, nil)
	if _, warned := table.UnsupportedMajorityWarning(); warned {
		t.Fatal("retained a rejected startup warning")
	}
	confirmed.DoValidatedLedger(513, nil, nil)
	confirmed.ApplyValidatedLedger(768, nil, true)
	if date, warned := confirmed.UnsupportedMajorityWarning(); !warned || date != nil {
		t.Fatal("a UNL block must defer the flag ledger warning check")
	}
	confirmed.ApplyValidatedLedger(769, &LedgerUpdate{}, false)
	if _, warned := confirmed.UnsupportedMajorityWarning(); !warned {
		t.Fatal("a non-flag ledger cleared the warning")
	}
	confirmed.ApplyValidatedLedger(1024, nil, false)
	if _, warned := confirmed.UnsupportedMajorityWarning(); warned {
		t.Fatal("retained the warning after the unblocked flag ledger")
	}
}

func TestAmendmentWarningDuringDeferredBlock(t *testing.T) {
	table := NewTable()
	table.DoValidatedLedger(257, nil, map[[32]byte]uint32{unknownAmendment: 123})
	table.ApplyValidatedLedger(513, &LedgerUpdate{Enabled: map[[32]byte]bool{unknownAmendment: true}}, true)
	if date, warned := table.UnsupportedMajorityWarning(); !warned || date != nil {
		t.Fatal("the existing warning must survive a UNL block without a stale date")
	}
	clone := table.Clone()
	if !clone.ApplyValidatedLedger(514, nil, false) || !clone.IsBlocked() {
		t.Fatal("lost the pending block on clone")
	}
	if _, warned := clone.UnsupportedMajorityWarning(); warned {
		t.Fatal("amendment block must suppress the warning")
	}
	if table.IsBlocked() || !table.HasUnsupportedEnabled() {
		t.Fatal("the clone altered the original deferred block")
	}
}

func TestProvisionalRollbackKeepsIndependentUpdates(t *testing.T) {
	table := NewTable()
	shared, startupOnly, accepted := [32]byte{1}, [32]byte{2}, [32]byte{3}
	table.SetProvisionalLedger(257,
		map[[32]byte]bool{unknownAmendment: true, FeatureDID: true},
		map[[32]byte]uint32{shared: 123, startupOnly: 234, accepted: 345},
	)
	table.DoValidatedLedger(514,
		map[[32]byte]bool{unknownAmendment: true, FeatureAMM: true},
		map[[32]byte]uint32{shared: 123},
	)
	if !table.IsEnabled(FeatureDID) {
		t.Fatal("rolled back the startup ledger without ancestry proof")
	}
	withActivation := table.Clone()
	withActivation.RecordFeatureActivations([][32]byte{accepted})
	for _, current := range []*Table{table, withActivation} {
		current.ResolveProvisionalLedger(true)
		current.DoValidatedLedger(515, nil, nil)
		if current.IsEnabled(FeatureDID) || !current.IsEnabled(FeatureAMM) || !current.IsEnabled(unknownAmendment) {
			t.Fatal("rollback must retain independently validated activations")
		}
		if !current.HasUnsupportedEnabled() || !current.IsBlocked() {
			t.Fatal("rollback cleared the independently confirmed block")
		}
		if _, ok := current.EntryName(shared); !ok {
			t.Fatal("lost the independently validated majority entry")
		}
		if _, ok := current.EntryName(startupOnly); ok {
			t.Fatal("retained a rejected majority entry")
		}
	}
	if _, ok := withActivation.EntryName(accepted); !ok || !withActivation.FeatureSnapshot().IsEnabled(accepted) {
		t.Fatal("lost an activation published while ancestry was unresolved")
	}
}

func TestProvisionalReplacementKeepsPublishedActivations(t *testing.T) {
	table := NewTable()
	activated := [32]byte{0xac}
	table.SetProvisionalLedger(257,
		map[[32]byte]bool{unknownAmendment: true},
		map[[32]byte]uint32{activated: 123},
	)
	table.RecordFeatureActivations([][32]byte{unknownAmendment, activated})
	table.ResolveProvisionalLedger(true)
	table.DoValidatedLedger(257, nil, nil)
	if !table.HasUnsupportedEnabled() || !table.IsBlocked() {
		t.Fatal("the replacement cleared a published unsupported activation before child quorum")
	}
	for _, id := range [][32]byte{unknownAmendment, activated} {
		if table.IsEnabled(id) || !table.FeatureSnapshot().IsEnabled(id) {
			t.Fatalf("lost published activation %x with the provisional ledger", id)
		}
		if _, ok := table.EntryName(id); !ok {
			t.Fatalf("lost published entry %x with the provisional ledger", id)
		}
	}
	table.DoValidatedLedger(258, map[[32]byte]bool{activated: true}, nil)
	if !table.IsEnabled(activated) || !table.HasUnsupportedEnabled() || !table.IsBlocked() {
		t.Fatal("confirmation did not block on the unsupported amendment")
	}
}

func TestUnsupportedActivationRemainsBlockedAcrossValidation(t *testing.T) {
	table := NewTable()
	table.DoValidatedLedger(256, nil, nil)
	table.Enable(unknownAmendment)
	if !table.IsBlocked() {
		t.Fatal("enabling an unsupported amendment did not block")
	}
	table.DoValidatedLedger(512, nil, map[[32]byte]uint32{unknownAmendment: 123})
	if !table.IsBlocked() {
		t.Fatal("late validation cleared an established block")
	}
	if !table.IsEnabled(unknownAmendment) || table.FindEntry("") != unknownAmendment {
		t.Fatal("lost the live amendment entry")
	}
	if _, ok := table.FirstUnsupportedExpected(); ok {
		t.Fatal("projected a future activation for a live amendment")
	}
	table.DoValidatedLedger(513, map[[32]byte]bool{unknownAmendment: true}, nil)
	if !table.IsBlocked() {
		t.Fatal("validated unsupported amendment did not block")
	}
	table.DoValidatedLedger(769, nil, nil)
	if !table.IsBlocked() {
		t.Fatal("lost an established amendment block")
	}
}

func TestFeatureSnapshotKeepsActivationAheadOfValidation(t *testing.T) {
	table := NewTable()
	table.DoValidatedLedger(256, nil, nil)
	table.RecordFeatureActivations([][32]byte{unknownAmendment})
	if !table.IsBlocked() || !table.HasUnsupportedEnabled() {
		t.Fatal("published activation did not block before quorum")
	}
	future := [32]byte{0xf3}
	table.DoValidatedLedger(512, nil, map[[32]byte]uint32{unknownAmendment: 123, future: 456})
	if !table.IsBlocked() || !table.HasUnsupportedEnabled() {
		t.Fatal("late parent cleared the published activation block")
	}
	if !table.FeatureSnapshot().IsEnabled(unknownAmendment) || table.FindEntry("") != unknownAmendment {
		t.Fatal("late parent hid a live feature")
	}
	if at, ok := table.FirstUnsupportedExpected(); !ok || at != 456+majorityTimeSeconds {
		t.Fatal("only the unactivated majority should contribute a future warning")
	}
	table.DoValidatedLedger(513, map[[32]byte]bool{unknownAmendment: true}, nil)
	if !table.IsBlocked() || !table.FeatureSnapshot().IsEnabled(unknownAmendment) {
		t.Fatal("lost the validated activation")
	}
}

func TestEnable_TracksUnsupported(t *testing.T) {
	tbl := NewTable()

	tbl.Enable(FeatureDID) // supported
	if tbl.unsupportedEnabled {
		t.Fatal("enabling a supported amendment must not set unsupportedEnabled")
	}
	if tbl.IsBlocked() {
		t.Fatal("supported amendment must not block")
	}

	tbl.Enable(FeatureMPTokensV2) // SupportedNo
	if !tbl.unsupportedEnabled {
		t.Fatal("enabling an unsupported amendment must set unsupportedEnabled")
	}

	tbl.Enable(unknownAmendment)
	if !tbl.unsupportedEnabled {
		t.Fatal("enabling an unknown amendment must set unsupportedEnabled")
	}
}

func TestDoValidatedLedger_EnablesAndBlocks(t *testing.T) {
	tbl := NewTable()

	enabled := map[[32]byte]bool{
		FeatureDID:        true,
		FeatureMPTokensV2: true, // unsupported
	}
	tbl.DoValidatedLedger(256, enabled, nil)

	if !tbl.IsEnabled(FeatureDID) || !tbl.IsEnabled(FeatureMPTokensV2) {
		t.Fatal("DoValidatedLedger must enable all amendments in the set")
	}
	if !tbl.HasUnsupportedEnabled() {
		t.Fatal("expected HasUnsupportedEnabled after enabling MPTokensV2")
	}
	if !tbl.IsBlocked() {
		t.Fatal("node must be blocked once an unsupported amendment activates")
	}
	if _, ok := tbl.FirstUnsupportedExpected(); ok {
		t.Fatal("no majorities supplied; firstUnsupportedExpected must be unset")
	}
}

func TestDoValidatedLedger_ActivationSupportBoundary(t *testing.T) {
	feature := FeatureByName("fixBatchV1_2")
	if feature == nil {
		t.Fatal("fixBatchV1_2 is not registered")
	}

	tests := []struct {
		name        string
		id          [32]byte
		wantBlocked bool
	}{
		{name: "supported fixBatchV1_2", id: feature.ID},
		{name: "unknown amendment", id: unknownAmendment, wantBlocked: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tbl := NewTable()
			tbl.DoValidatedLedger(256, map[[32]byte]bool{test.id: true}, nil)

			if !tbl.IsEnabled(test.id) {
				t.Fatalf("validated ledger did not enable %x", test.id)
			}
			if got := tbl.IsBlocked(); got != test.wantBlocked {
				t.Fatalf("IsBlocked = %v, want %v", got, test.wantBlocked)
			}
			if got := tbl.HasUnsupportedEnabled(); got != test.wantBlocked {
				t.Fatalf("HasUnsupportedEnabled = %v, want %v", got, test.wantBlocked)
			}
		})
	}
}

func TestDoValidatedLedger_FirstUnsupportedExpected(t *testing.T) {
	tbl := NewTable()

	const unsupportedMajorityTime uint32 = 1_000_000
	majorities := map[[32]byte]uint32{
		FeatureMPTokensV2: unsupportedMajorityTime,       // unsupported, not enabled
		FeatureDID:        unsupportedMajorityTime - 100, // supported → ignored
	}
	tbl.DoValidatedLedger(256, nil, majorities)

	exp, ok := tbl.FirstUnsupportedExpected()
	if !ok {
		t.Fatal("expected firstUnsupportedExpected to be set for an unsupported majority")
	}
	if want := unsupportedMajorityTime + majorityTimeSeconds; exp != want {
		t.Fatalf("firstUnsupportedExpected = %d, want %d (majority time + 14d)", exp, want)
	}
	if tbl.IsBlocked() {
		t.Fatal("an unsupported amendment only in majority (not enabled) must not block")
	}

	// Once the unsupported amendment is enabled and no longer in majority, the
	// projection clears.
	tbl.DoValidatedLedger(512, map[[32]byte]bool{FeatureMPTokensV2: true}, nil)
	if _, ok := tbl.FirstUnsupportedExpected(); ok {
		t.Fatal("firstUnsupportedExpected must clear once majority no longer holds")
	}
	if !tbl.IsBlocked() {
		t.Fatal("node must be blocked after the unsupported amendment activates")
	}
}

func TestDoValidatedLedger_KeepsMajorityEntries(t *testing.T) {
	tbl := NewTable()
	tbl.AddEntry(FeatureMPTokensV2, "MPTokensV2")
	tbl.UpVote(FeatureMPTokensV2)
	tbl.DoValidatedLedger(257, nil, map[[32]byte]uint32{
		FeatureMPTokensV2: 100,
		unknownAmendment:  200,
	})
	if at, ok := tbl.FirstUnsupportedExpected(); !ok || at != 100+majorityTimeSeconds {
		t.Fatalf("first projected activation = (%d, %t), want the earlier majority", at, ok)
	}
	tbl.DoValidatedLedger(513, nil, nil)
	if _, ok := tbl.FirstUnsupportedExpected(); ok {
		t.Fatal("lost majorities must clear the projected activation")
	}
	if name, ok := tbl.EntryName(unknownAmendment); !ok || name != "" {
		t.Fatalf("previous majority entry = (%q, %t), want an unnamed entry", name, ok)
	}
	if name, ok := tbl.EntryName(FeatureMPTokensV2); !ok || name != "MPTokensV2" {
		t.Fatalf("operator entry = (%q, %t), want the existing name", name, ok)
	}
	if !tbl.IsUpVoted(FeatureMPTokensV2) || tbl.IsSupported(FeatureMPTokensV2) || tbl.IsUpVoted(unknownAmendment) {
		t.Fatal("majority changes altered support or local votes")
	}
}

func TestLastVote_RoundTripAndDefensiveCopy(t *testing.T) {
	tbl := NewTable()
	if tbl.LastVote() != nil {
		t.Fatal("fresh table must have no last vote")
	}

	src := &LastVote{
		TrustedValidations: 5,
		Threshold:          4,
		Votes:              map[[32]byte]int{FeatureDID: 3},
	}
	tbl.SetLastVote(src)

	// Mutating the source after SetLastVote must not affect the stored copy.
	src.Votes[FeatureDID] = 99
	src.TrustedValidations = 0

	got := tbl.LastVote()
	if got == nil || got.TrustedValidations != 5 || got.Threshold != 4 || got.Votes[FeatureDID] != 3 {
		t.Fatalf("stored last vote not isolated from source: %+v", got)
	}

	// Mutating the returned copy must not affect the stored value.
	got.Votes[FeatureDID] = 1
	if again := tbl.LastVote(); again.Votes[FeatureDID] != 3 {
		t.Fatal("LastVote must return a defensive copy")
	}
}

func TestNeedValidatedLedger_Windowing(t *testing.T) {
	tbl := NewTable()

	// Fresh table (lastUpdateSeq 0) always needs the first sync.
	if !tbl.NeedValidatedLedger(100) {
		t.Fatal("fresh table must need a validated-ledger sync")
	}

	tbl.DoValidatedLedger(100, nil, nil)

	if tbl.NeedValidatedLedger(200) {
		t.Fatal("seq 200 is in the same 256-window as 100; no sync needed")
	}
	if !tbl.NeedValidatedLedger(300) {
		t.Fatal("seq 300 crosses into a new 256-window; sync needed")
	}
}
