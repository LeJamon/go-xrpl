// Copyright (c) 2024-2025. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package amendment

import "testing"

// unknownAmendment is a hash not present in the registry.
var unknownAmendment = [32]byte{0xDE, 0xAD, 0xBE, 0xEF}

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

func TestTableFeatureLookupMembershipAndNilFallback(t *testing.T) {
	supported := FeatureByName("DID")
	unsupported := FeatureByName("MPTokensV2")
	if supported == nil || unsupported == nil {
		t.Fatal("DID and MPTokensV2 must be registered")
	}
	if supported.Supported != SupportedYes || unsupported.Supported != SupportedNo {
		t.Fatalf("unexpected support flags: supported=%v unsupported=%v", supported.Supported, unsupported.Supported)
	}

	var nilTable *Table
	if nilTable.FeatureByID(supported.ID) == nil || nilTable.FeatureByName(supported.Name) == nil {
		t.Fatal("nil table must expose supported registry defaults")
	}
	if nilTable.FeatureByID(unsupported.ID) != nil || nilTable.FeatureByName(unsupported.Name) != nil {
		t.Fatal("nil table must not expose unsupported registry entries")
	}
	nilFeatures := nilTable.Features()
	if len(nilFeatures) != len(SupportedFeatures()) {
		t.Fatalf("nil table returned %d features, want %d supported defaults", len(nilFeatures), len(SupportedFeatures()))
	}
	for _, feature := range nilFeatures {
		if feature.Supported != SupportedYes {
			t.Fatalf("nil table returned unsupported feature %x", feature.ID)
		}
	}

	tbl := NewTable()
	if tbl.FeatureByID(unsupported.ID) != nil || tbl.FeatureByName(unsupported.Name) != nil {
		t.Fatal("fresh table must not expose unsupported registry entries")
	}
	if len(tbl.Features()) != len(SupportedFeatures()) {
		t.Fatalf("fresh table returned %d features, want %d supported defaults", len(tbl.Features()), len(SupportedFeatures()))
	}

	tbl.Enable(unsupported.ID)
	dynamic := tbl.FeatureByID(unsupported.ID)
	if dynamic == nil || dynamic.Supported != SupportedNo || dynamic.Name != "" {
		t.Fatalf("enabled unsupported feature should be a dynamic empty-name record: %+v", dynamic)
	}
}

func TestTableFeaturePersistedNamesAndObsoletePreferences(t *testing.T) {
	tbl := NewTable()
	tbl.LoadVote(FeatureDID, "RenamedDID", true)
	if feature := tbl.FeatureByID(FeatureDID); feature == nil || feature.Name != "RenamedDID" {
		t.Fatalf("persisted name must replace a supported name: %+v", feature)
	}
	if feature := tbl.FeatureByName("RenamedDID"); feature == nil || feature.ID != FeatureDID {
		t.Fatalf("persisted name must be searchable: %+v", feature)
	}
	if tbl.FeatureByName("DID") != nil {
		t.Fatal("the replaced supported name must no longer resolve")
	}

	unsupported := FeatureByName("MPTokensV2")
	tbl.LoadVote(unsupported.ID, "FutureFeature", false)
	if feature := tbl.FeatureByID(unsupported.ID); feature == nil || feature.Supported != SupportedNo || feature.Name != "FutureFeature" {
		t.Fatalf("unsupported up-vote must create a named dynamic record: %+v", feature)
	}
	if feature := tbl.FeatureByName("FutureFeature"); feature == nil || feature.ID != unsupported.ID {
		t.Fatalf("dynamic persisted name must be searchable: %+v", feature)
	}

	for _, vetoed := range []bool{true, false} {
		obsolete := NewTable()
		obsolete.LoadVote(FeatureFixAMMOverflowOffer, "RetiredOverride", vetoed)
		feature := obsolete.FeatureByID(FeatureFixAMMOverflowOffer)
		if feature == nil || feature.Name != "RetiredOverride" || feature.Vote != VoteObsolete {
			t.Fatalf("obsolete preference %t changed state unexpectedly: %+v", vetoed, feature)
		}
		if obsolete.IsVetoed(FeatureFixAMMOverflowOffer) || obsolete.IsUpVoted(FeatureFixAMMOverflowOffer) {
			t.Fatalf("obsolete preference %t must not create a mutable vote", vetoed)
		}
		if byName := obsolete.FeatureByName("RetiredOverride"); byName == nil || byName.ID != FeatureFixAMMOverflowOffer {
			t.Fatalf("obsolete persisted name must be searchable: %+v", byName)
		}
	}
}

func TestTableFeatureCopiesAndEmptyNameLookup(t *testing.T) {
	tbl := NewTable()
	unknown := [32]byte{0x10, 0x20, 0x30, 0x40}
	tbl.LoadVote(unknown, "", false)
	if feature := tbl.FeatureByName(""); feature == nil || feature.ID != unknown {
		t.Fatalf("empty dynamic name must resolve exactly: %+v", feature)
	}

	feature := tbl.FeatureByID(unknown)
	feature.Name = "mutated"
	if got := tbl.FeatureByID(unknown); got == nil || got.Name != "" {
		t.Fatalf("FeatureByID must return an independent copy: %+v", got)
	}
	features := tbl.Features()
	for _, item := range features {
		if item.ID == unknown {
			item.Name = "mutated"
		}
	}
	if got := tbl.FeatureByID(unknown); got == nil || got.Name != "" {
		t.Fatalf("Features must return independent feature copies: %+v", got)
	}
}

func TestUnknownFeatureRecordsUseVoteAndEnableMaps(t *testing.T) {
	tbl := NewTable()
	unknown := [32]byte{0xAA, 0xBB, 0xCC, 0xDD}

	if tbl.FeatureByID(unknown) != nil {
		t.Fatal("an unknown ID without table state must not be addressable")
	}
	tbl.Veto(unknown)
	feature := tbl.FeatureByID(unknown)
	if feature == nil || feature.Supported != SupportedNo || !tbl.IsVetoed(unknown) {
		t.Fatalf("veto must create an unsupported dynamic record: %+v", feature)
	}

	// The public Unveto mutator retains its historical behavior; the RPC path
	// uses ApplyVote for the persisted up-vote transition.
	tbl.Unveto(unknown)
	if tbl.IsVetoed(unknown) || tbl.IsUpVoted(unknown) {
		t.Fatal("Unveto must clear the public veto without creating an up-vote")
	}

	const name = "UnknownFeature"
	named := [32]byte{0x11, 0x22, 0x33, 0x44}
	tbl.LoadVote(named, name, false)
	if feature := tbl.FeatureByName(name); feature == nil || feature.ID != named {
		t.Fatalf("named unknown up-vote not discoverable: %+v", feature)
	}
	if tbl.FeatureByName("unknownfeature") != nil {
		t.Fatal("unknown feature names must be case-sensitive")
	}

	unknownDown := [32]byte{0x55, 0x66, 0x77, 0x88}
	tbl.LoadVote(unknownDown, "IgnoredUnknownDown", true)
	if tbl.FeatureByID(unknownDown) != nil {
		t.Fatal("a persisted down-vote must not create an unknown record")
	}
}

func TestValidatedMajorityMaterializesUnknownFeature(t *testing.T) {
	tbl := NewTable()
	unknown := [32]byte{0x90, 0x91, 0x92, 0x93}
	tbl.DoValidatedLedger(256, nil, map[[32]byte]uint32{unknown: 1_000_000})
	if feature := tbl.FeatureByID(unknown); feature == nil || feature.Supported != SupportedNo {
		t.Fatalf("validated majority must materialize an unsupported default-down record: %+v", feature)
	}
	found := false
	for _, feature := range tbl.Features() {
		if feature.ID == unknown {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("Features must include the materialized majority record")
	}
	if _, ok := tbl.FirstUnsupportedExpected(); !ok {
		t.Fatal("unknown majority must still project an unsupported activation time")
	}
	clone := tbl.Clone()
	if clone.FeatureByID(unknown) == nil {
		t.Fatal("Clone must retain a materialized majority record")
	}

	// Losing majority clears only the projection; the state record remains
	// addressable, as rippled's amendment map is not pruned.
	tbl.DoValidatedLedger(512, nil, nil)
	if _, ok := tbl.FirstUnsupportedExpected(); ok {
		t.Fatal("lost majority must clear firstUnsupportedExpected")
	}
	if tbl.FeatureByID(unknown) == nil {
		t.Fatal("losing majority must not remove the materialized record")
	}
	tbl.Veto(unknown)
	tbl.Unveto(unknown)
	if tbl.FeatureByID(unknown) == nil {
		t.Fatal("public unveto must not remove the materialized record")
	}

	feature, changed := tbl.ApplyVote(unknown, false)
	if !changed || feature == nil || !tbl.IsUpVoted(unknown) {
		t.Fatalf("unveto must transition a materialized default-down record: feature=%+v changed=%t", feature, changed)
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
