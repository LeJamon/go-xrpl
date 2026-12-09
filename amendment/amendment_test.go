// Copyright (c) 2024-2025. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package amendment

import (
	"bytes"
	"encoding/hex"
	"slices"
	"testing"

	"github.com/LeJamon/go-xrpl/crypto/mptcrypto"
)

func TestFeatureID(t *testing.T) {
	// FeatureID should return consistent results
	id1 := FeatureID("Flow")
	id2 := FeatureID("Flow")

	if id1 != id2 {
		t.Error("FeatureID not consistent")
	}

	// Different names should give different IDs
	id3 := FeatureID("Checks")
	if id1 == id3 {
		t.Error("Different names gave same ID")
	}
}

func TestFixCleanup330Registration(t *testing.T) {
	f := FeatureByName("fixCleanup3_3_0")
	if f == nil {
		t.Fatal("fixCleanup3_3_0 is not registered")
	}
	const amendmentID = "3298D47E1F3A8A24FECAA30F699B8FE1DD234E072834BA099AD8180FFCE0FEC4"
	want, err := hex.DecodeString(amendmentID)
	if err != nil {
		t.Fatalf("decode fixCleanup3_3_0 amendment ID: %v", err)
	}
	if got := f.ID[:]; !bytes.Equal(got, want) {
		t.Fatalf("fixCleanup3_3_0 ID = %X, want %s", got, amendmentID)
	}
	if f.Supported != SupportedYes || f.Vote != VoteDefaultNo {
		t.Fatalf("fixCleanup3_3_0 status = (%v, %v), want (SupportedYes, VoteDefaultNo)", f.Supported, f.Vote)
	}
	if !AllSupportedRules().Enabled(FeatureFixCleanup3_3_0) {
		t.Fatal("fixCleanup3_3_0 must be enabled once all cleanup work is complete")
	}
}

func TestFixCleanup340Registration(t *testing.T) {
	f := FeatureByName("fixCleanup3_4_0")
	if f == nil {
		t.Fatal("fixCleanup3_4_0 is not registered")
	}
	const amendmentID = "98433DD001A5737F773D74F8CA2A25A065089C73B2E611C760BAF369E4FECA76"
	want, err := hex.DecodeString(amendmentID)
	if err != nil {
		t.Fatalf("decode fixCleanup3_4_0 amendment ID: %v", err)
	}
	if got := f.ID[:]; !bytes.Equal(got, want) {
		t.Fatalf("fixCleanup3_4_0 ID = %X, want %s", got, amendmentID)
	}
	if f.Supported != SupportedYes || f.Vote != VoteDefaultNo {
		t.Fatalf("fixCleanup3_4_0 status = (%v, %v), want (SupportedYes, VoteDefaultNo)", f.Supported, f.Vote)
	}
	if !AllSupportedRules().Enabled(FeatureFixCleanup3_4_0) {
		t.Fatal("supported fixCleanup3_4_0 must be enabled by all-supported rules")
	}
	if GenesisRules().Enabled(FeatureFixCleanup3_4_0) {
		t.Fatal("default-no fixCleanup3_4_0 must not be enabled by genesis rules")
	}
}

func TestFixBatchV12Registration(t *testing.T) {
	feature := FeatureByName("fixBatchV1_2")
	if feature == nil {
		t.Fatal("fixBatchV1_2 is not registered")
	}

	const amendmentID = "14A2B45E48A4A124D1BBA657AC7B0DC3D5EA8C256C89E8F0D8142D32960A7944"
	want, err := hex.DecodeString(amendmentID)
	if err != nil {
		t.Fatalf("decode fixBatchV1_2 amendment ID: %v", err)
	}
	if got := feature.ID[:]; !bytes.Equal(got, want) {
		t.Fatalf("fixBatchV1_2 ID = %X, want %s", got, amendmentID)
	}
	if feature.Supported != SupportedYes || feature.Vote != VoteDefaultYes {
		t.Fatalf("fixBatchV1_2 status = (%v, %v), want (SupportedYes, VoteDefaultYes)", feature.Supported, feature.Vote)
	}
	if !AllSupportedRules().Enabled(feature.ID) {
		t.Fatal("supported fixBatchV1_2 must be enabled by all-supported rules")
	}
	if !GenesisRules().Enabled(feature.ID) {
		t.Fatal("default-yes fixBatchV1_2 must be enabled by genesis rules")
	}
}

func TestFeatureRegistry(t *testing.T) {
	count := len(AllFeatures())
	if count < 80 {
		t.Errorf("Expected at least 80 features, got %d", count)
	}

	flow := FeatureByName("Flow")
	if flow == nil {
		t.Fatal("Flow feature not found")
	}
	if flow.Name != "Flow" {
		t.Errorf("Expected name 'Flow', got '%s'", flow.Name)
	}
	if flow.Supported != SupportedYes {
		t.Error("Flow should be supported")
	}
	// Flow was retired in the rippled 3.2.0 wave: still supported, but voted
	// Obsolete and permanently enabled.
	if !flow.Retired {
		t.Error("Flow should be retired")
	}
	if flow.Vote != VoteObsolete {
		t.Error("Flow should vote Obsolete after retirement")
	}

	amm := FeatureByName("AMM")
	if amm == nil {
		t.Fatal("AMM feature not found")
	}
	if amm.Vote != VoteDefaultNo {
		t.Error("AMM should be VoteDefaultNo")
	}

	multiSign := FeatureByName("MultiSign")
	if multiSign == nil {
		t.Fatal("MultiSign feature not found")
	}
	if !multiSign.Retired {
		t.Error("MultiSign should be retired")
	}

	nftV1 := FeatureByName("NonFungibleTokensV1")
	if nftV1 == nil {
		t.Fatal("NonFungibleTokensV1 feature not found")
	}
	if nftV1.IsSupported() || nftV1.Vote != VoteDefaultNo {
		t.Error("NonFungibleTokensV1 should be unsupported and default no")
	}
}

func TestFeatureIDMatches(t *testing.T) {
	// Verify the global IDs match the registered features
	flow := FeatureByName("Flow")
	if flow == nil {
		t.Fatal("Flow feature not found")
	}
	if flow.ID != FeatureFlow {
		t.Error("FeatureFlow ID mismatch")
	}

	amm := FeatureByName("AMM")
	if amm == nil {
		t.Fatal("AMM feature not found")
	}
	if amm.ID != FeatureAMM {
		t.Error("FeatureAMM ID mismatch")
	}

	sponsor := FeatureByName("Sponsor")
	if sponsor == nil {
		t.Fatal("Sponsor feature not found")
	}
	const sponsorID = "BE1F90581635DBCEBFC4678C4B54FEDDC1A17B50FD02CFE765A4132A342126AC"
	want, err := hex.DecodeString(sponsorID)
	if err != nil {
		t.Fatalf("decode Sponsor amendment ID: %v", err)
	}
	if got := sponsor.ID[:]; !bytes.Equal(got, want) {
		t.Errorf("Sponsor ID = %X, want %s", got, sponsorID)
	}
	if sponsor.Supported != SupportedYes || sponsor.Vote != VoteDefaultNo {
		t.Errorf("Sponsor support/vote = (%v, %v), want (SupportedYes, VoteDefaultNo)", sponsor.Supported, sponsor.Vote)
	}
	if !AllSupportedRules().Enabled(FeatureSponsor) {
		t.Error("supported Sponsor amendment must be enabled by the all-supported preset")
	}
}

func TestDynamicMPTFeatureRegistration(t *testing.T) {
	dynamic := FeatureByName("DynamicMPT")
	if dynamic == nil {
		t.Fatal("DynamicMPT feature not found")
	}
	if dynamic.Supported != SupportedYes || dynamic.Vote != VoteDefaultNo {
		t.Errorf("DynamicMPT support/vote = (%v, %v), want (SupportedYes, VoteDefaultNo)", dynamic.Supported, dynamic.Vote)
	}
	if !AllSupportedRules().Enabled(FeatureDynamicMPT) {
		t.Error("supported DynamicMPT amendment must be enabled by the all-supported preset")
	}
}

func TestConfidentialTransferFeatureRegistration(t *testing.T) {
	confidential := FeatureByName("ConfidentialTransfer")
	if confidential == nil {
		t.Fatal("ConfidentialTransfer feature not found")
	}
	wantSupported := mptcrypto.Available()
	wantSupport := SupportedNo
	if wantSupported {
		wantSupport = SupportedYes
	}
	if confidential.Supported != wantSupport || confidential.Vote != VoteDefaultNo {
		t.Errorf("ConfidentialTransfer support/vote = (%v, %v), want (%v, VoteDefaultNo)", confidential.Supported, confidential.Vote, wantSupport)
	}
	if got := AllSupportedRules().Enabled(FeatureConfidentialTransfer); got != wantSupported {
		t.Errorf("ConfidentialTransfer all-supported state = %v, want %v", got, wantSupported)
	}
	foundSupported := false
	for _, supported := range SupportedFeatures() {
		if supported.ID == FeatureConfidentialTransfer {
			foundSupported = true
			break
		}
	}
	if foundSupported != wantSupported {
		t.Errorf("ConfidentialTransfer SupportedFeatures membership = %v, want %v", foundSupported, wantSupported)
	}
	table := NewTable()
	if table.IsSupported(FeatureConfidentialTransfer) != wantSupported {
		t.Errorf("ConfidentialTransfer table support = %v, want %v", table.IsSupported(FeatureConfidentialTransfer), wantSupported)
	}
	if slices.Contains(table.Desired(), FeatureConfidentialTransfer) {
		t.Error("default-no ConfidentialTransfer was desired without an explicit upvote")
	}
	table.UpVote(FeatureConfidentialTransfer)
	if got := slices.Contains(table.Desired(), FeatureConfidentialTransfer); got != wantSupported {
		t.Errorf("upvoted ConfidentialTransfer desired state = %v, want %v", got, wantSupported)
	}
	table.Enable(FeatureConfidentialTransfer)
	if got := table.HasUnsupportedEnabled(); got != !wantSupported {
		t.Errorf("ConfidentialTransfer enabled table unsupported state = %v, want %v", got, !wantSupported)
	}
	if got := slices.Contains(table.UnsupportedEnabledIDs(), FeatureConfidentialTransfer); got != !wantSupported {
		t.Errorf("ConfidentialTransfer unsupported-enabled state = %v, want %v", got, !wantSupported)
	}
	table.DoValidatedLedger(1, map[[32]byte]bool{FeatureConfidentialTransfer: true}, nil)
	if got := table.IsBlocked(); got != !wantSupported {
		t.Errorf("ConfidentialTransfer validated table blocked state = %v, want %v", got, !wantSupported)
	}
}

func TestTable(t *testing.T) {
	table := NewTable()

	// Initially nothing should be enabled
	if table.IsEnabled(FeatureFlow) {
		t.Error("Flow should not be enabled initially")
	}

	// Enable Flow
	table.Enable(FeatureFlow)
	if !table.IsEnabled(FeatureFlow) {
		t.Error("Flow should be enabled after Enable()")
	}

	if !table.IsSupported(FeatureFlow) {
		t.Error("Flow should be supported")
	}

	if table.EnabledCount() != 1 {
		t.Errorf("Expected 1 enabled, got %d", table.EnabledCount())
	}

	// Disable
	table.Disable(FeatureFlow)
	if table.IsEnabled(FeatureFlow) {
		t.Error("Flow should be disabled after Disable()")
	}
}

func TestTableVoting(t *testing.T) {
	table := NewTable()

	// Veto an amendment
	table.Veto(FeatureAMM)
	if !table.IsVetoed(FeatureAMM) {
		t.Error("AMM should be vetoed")
	}

	// Unveto
	table.Unveto(FeatureAMM)
	if table.IsVetoed(FeatureAMM) {
		t.Error("AMM should not be vetoed after Unveto()")
	}

	// UpVote an amendment; this also clears any veto.
	table.UpVote(FeatureAMM)
	if !table.IsUpVoted(FeatureAMM) {
		t.Error("AMM should be upvoted")
	}
	if table.IsVetoed(FeatureAMM) {
		t.Error("UpVote should clear any veto")
	}
}

func TestTableDesired(t *testing.T) {
	table := NewTable()
	defaultYes := DefaultYesFeatures()[0].ID

	if !slices.Contains(table.Desired(), defaultYes) {
		t.Fatal("Desired omitted a default-yes amendment")
	}

	table.Veto(defaultYes)
	if slices.Contains(table.Desired(), defaultYes) {
		t.Fatal("Desired retained a vetoed amendment")
	}

	defaultNo := [][32]byte{FeatureAMM, FeatureFixCleanup3_4_0, FeatureLendingProtocolV1_1}
	for _, featureID := range defaultNo {
		if slices.Contains(table.Desired(), featureID) {
			t.Fatalf("Desired included default-no amendment %X before an explicit upvote", featureID)
		}
	}

	for _, featureID := range defaultNo {
		table.UpVote(featureID)
		if !slices.Contains(table.Desired(), featureID) {
			t.Fatalf("Desired omitted explicitly upvoted supported amendment %X", featureID)
		}
	}
}

func TestRetiredFeaturesVoteObsolete(t *testing.T) {
	// Retired features must vote Obsolete so the consensus adaptor's vote policy
	// never re-proposes amendments whose pre-amendment code no longer exists.
	for _, f := range AllFeatures() {
		if !f.Retired {
			continue
		}
		if f.Vote != VoteObsolete {
			t.Errorf("retired feature %s should vote Obsolete, got %v", f.Name, f.Vote)
		}
		if !f.IsObsolete() {
			t.Errorf("retired feature %s IsObsolete() should be true", f.Name)
		}
	}
}

func TestObsoleteBridgeAmendments(t *testing.T) {
	for _, id := range [][32]byte{FeatureXChainBridge, FeatureFixXChainRewardRounding} {
		f := FeatureByID(id)
		t.Run(f.Name, func(t *testing.T) {
			table := NewTable()
			table.UpVote(id)
			if slices.Contains(table.Desired(), id) {
				t.Fatal("explicit upvote proposed an obsolete amendment")
			}
			if !table.IsSupported(id) || GenesisRules().Enabled(id) || !NewRules([][32]byte{id}).Enabled(id) {
				t.Fatal("bridge amendment must follow the ledger's enabled set")
			}
		})
	}
}

func TestV330RetiredFeatures(t *testing.T) {
	tests := []struct {
		name  string
		id    [32]byte
		hexID string
	}{
		{"fixDisallowIncomingV1", FeatureFixDisallowIncomingV1, "15D61F0C6DB6A2F86BCF96F1E2444FEC54E705923339EC175BD3E517C8B3FF91"},
		{"fixInnerObjTemplate", FeatureFixInnerObjTemplate, "C393B3AEEBF575E475F0C60D5E4241B2070CC4D0EB6C4846B1A07508FAEFC485"},
		{"fixNFTokenReserve", FeatureFixNFTokenReserve, "03BDC0099C4E14163ADA272C1B6F6FABB448CC3E51F522F978041E4B57D9158C"},
		{"fixUniversalNumber", FeatureFixUniversalNumber, "2E2FB9CF8A44EB80F4694D38AADAE9B8B7ADAFD2F092E10068E61C98C4F092B0"},
		{"Clawback", FeatureClawback, "56B241D7A43D40354D02A9DC4C8DF5C7A1F930D92A9035C4E12291B3CA3E1C2B"},
	}

	permanent := PermanentlyEnabledIDs()
	genesis := GenesisRules()
	defaultYes := DefaultYesFeatures()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			feature := FeatureByName(test.name)
			if feature == nil {
				t.Fatal("feature is not registered")
			}

			decoded, err := hex.DecodeString(test.hexID)
			if err != nil {
				t.Fatal(err)
			}
			var expectedID [32]byte
			copy(expectedID[:], decoded)
			if feature.ID != expectedID || test.id != expectedID {
				t.Fatalf("feature ID = %X, exported ID = %X, want %s", feature.ID, test.id, test.hexID)
			}
			if feature.Supported != SupportedYes || feature.Vote != VoteObsolete || !feature.Retired {
				t.Fatalf("feature status = supported:%v vote:%v retired:%t", feature.Supported, feature.Vote, feature.Retired)
			}
			if !slices.Contains(permanent, expectedID) || !genesis.Enabled(expectedID) {
				t.Fatal("retired feature is not permanently enabled")
			}
			for _, candidate := range defaultYes {
				if candidate.ID == expectedID {
					t.Fatal("retired feature is included in default-yes voting")
				}
			}
		})
	}
}

func TestTableClone(t *testing.T) {
	table := NewTable()
	table.Enable(FeatureFlow)
	table.Veto(FeatureAMM)

	clone := table.Clone()

	if !clone.IsEnabled(FeatureFlow) {
		t.Error("Clone should have Flow enabled")
	}
	if !clone.IsVetoed(FeatureAMM) {
		t.Error("Clone should have AMM vetoed")
	}

	// Modify original, clone should not change
	table.Disable(FeatureFlow)
	if !clone.IsEnabled(FeatureFlow) {
		t.Error("Clone should still have Flow enabled")
	}
}

func TestRules(t *testing.T) {
	enabledIDs := [][32]byte{FeatureFlow, FeatureChecks}
	rules := NewRules(enabledIDs)

	if !rules.Enabled(FeatureFlow) {
		t.Error("Flow should be enabled")
	}
	if !rules.Enabled(FeatureChecks) {
		t.Error("Checks should be enabled")
	}
	if rules.Enabled(FeatureAMM) {
		t.Error("AMM should not be enabled")
	}
	if rules.EnabledCount() != 2 {
		t.Errorf("Expected 2 enabled, got %d", rules.EnabledCount())
	}
}

func TestGenesisRules(t *testing.T) {
	rules := GenesisRules()

	// Genesis rules should include all VoteDefaultYes features
	if !rules.Enabled(FeatureFlow) {
		t.Error("Genesis rules should have Flow enabled")
	}
	if !rules.Enabled(FeatureChecks) {
		t.Error("Genesis rules should have Checks enabled")
	}
	if !rules.Enabled(FeatureDepositAuth) {
		t.Error("Genesis rules should have DepositAuth enabled")
	}

	// Should not include VoteDefaultNo features
	if rules.Enabled(FeatureAMM) {
		t.Error("Genesis rules should not have AMM enabled")
	}
}

func TestEmptyRules(t *testing.T) {
	rules := EmptyRules()

	if rules.EnabledCount() != 0 {
		t.Errorf("Empty rules should have 0 enabled, got %d", rules.EnabledCount())
	}
	if rules.Enabled(FeatureFlow) {
		t.Error("Empty rules should not have Flow enabled")
	}
}

func TestAllSupportedRules(t *testing.T) {
	rules := AllSupportedRules()

	// Should include all supported features
	if !rules.Enabled(FeatureFlow) {
		t.Error("AllSupported rules should have Flow enabled")
	}
	if !rules.Enabled(FeatureAMM) {
		t.Error("AllSupported rules should have AMM enabled")
	}
	if !rules.Enabled(FeatureFixCleanup3_4_0) {
		t.Error("AllSupported rules should have fixCleanup3_4_0 enabled")
	}
	if !rules.Enabled(FeatureLendingProtocolV1_1) {
		t.Error("AllSupported rules should have LendingProtocolV1_1 enabled")
	}

	// Count should match supported features
	supportedCount := len(SupportedFeatures())
	if rules.EnabledCount() != supportedCount {
		t.Errorf("Expected %d enabled, got %d", supportedCount, rules.EnabledCount())
	}
}

func TestRulesBuilder(t *testing.T) {
	rules := NewRulesBuilder().
		FromPreset(PresetGenesis).
		EnableByName("AMM").
		DisableByName("Flow").
		Build()

	if !rules.Enabled(FeatureAMM) {
		t.Error("Builder should have enabled AMM")
	}
	if rules.Enabled(FeatureFlow) {
		t.Error("Builder should have disabled Flow")
	}
}

func TestSupportedFeatures(t *testing.T) {
	supported := SupportedFeatures()

	// Should have many supported features
	if len(supported) < 70 {
		t.Errorf("Expected at least 70 supported features, got %d", len(supported))
	}

	// All returned features should be supported
	for _, f := range supported {
		if f.Supported != SupportedYes {
			t.Errorf("Feature %s should be supported", f.Name)
		}
	}
}

func TestDefaultYesFeatures(t *testing.T) {
	defaultYes := DefaultYesFeatures()

	// Retired fixes are omitted from the default-yes list. The current active
	// defaults include fixCleanup3_1_3 and fixRemoveNFTokenAutoTrustLine.
	if len(defaultYes) < 2 {
		t.Errorf("Expected at least 2 default yes features, got %d", len(defaultYes))
	}

	// All returned features should be default yes and not retired
	for _, f := range defaultYes {
		if f.Vote != VoteDefaultYes {
			t.Errorf("Feature %s should be VoteDefaultYes", f.Name)
		}
		if f.Retired {
			t.Errorf("Feature %s should not be retired", f.Name)
		}
	}
}

func TestFeatureHelperMethods(t *testing.T) {
	flow := FeatureByName("Flow")
	if flow == nil {
		t.Fatal("Flow feature not found")
	}

	if !flow.IsSupported() {
		t.Error("Flow.IsSupported() should return true")
	}
	// Retired: no longer default-yes, now votes Obsolete.
	if flow.IsDefaultYes() {
		t.Error("Flow.IsDefaultYes() should return false after retirement")
	}
	if !flow.IsObsolete() {
		t.Error("Flow.IsObsolete() should return true after retirement")
	}
	if flow.String() != "Flow" {
		t.Errorf("Flow.String() should return 'Flow', got '%s'", flow.String())
	}

	nftV1 := FeatureByName("NonFungibleTokensV1")
	if nftV1 == nil {
		t.Fatal("NonFungibleTokensV1 feature not found")
	}
	if nftV1.IsObsolete() || nftV1.IsSupported() {
		t.Error("NonFungibleTokensV1 should be unsupported, not obsolete")
	}
}

func TestHasUnsupportedEnabled(t *testing.T) {
	table := NewTable()

	// Initially no unsupported enabled
	if table.HasUnsupportedEnabled() {
		t.Error("Should not have unsupported enabled initially")
	}

	// Enable a supported amendment
	table.Enable(FeatureFlow)
	if table.HasUnsupportedEnabled() {
		t.Error("Should not have unsupported enabled with only Flow")
	}

	// Enable an unknown amendment (simulating a future amendment)
	var unknownID [32]byte
	unknownID[0] = 0xFF
	table.Enable(unknownID)
	if !table.HasUnsupportedEnabled() {
		t.Error("Should have unsupported enabled with unknown ID")
	}

	unsupported := table.UnsupportedEnabledIDs()
	if len(unsupported) != 1 {
		t.Errorf("Expected 1 unsupported, got %d", len(unsupported))
	}
}

// TestFeatureIDsAreUnique ensures all registered features have unique IDs
func TestFeatureIDsAreUnique(t *testing.T) {
	features := AllFeatures()
	seen := make(map[[32]byte]string)

	for _, f := range features {
		if existing, ok := seen[f.ID]; ok {
			t.Errorf("Duplicate ID: %s and %s have same ID %s",
				existing, f.Name, hex.EncodeToString(f.ID[:]))
		}
		seen[f.ID] = f.Name
	}
}

// TestAllExpectedFeaturesExist checks that key features are registered
func TestAllExpectedFeaturesExist(t *testing.T) {
	expectedFeatures := []string{
		"Flow",
		"Checks",
		"DepositAuth",
		"AMM",
		"Clawback",
		"XChainBridge",
		"DID",
		"PriceOracle",
		"NonFungibleTokensV1_1",
		"TicketBatch",
		"XRPFees",
		"DisallowIncoming",
		"DeletableAccounts",
		"DepositPreauth",
		"MultiSignReserve",
		"HardenedValidations",
		"RequireFullyCanonicalSig",
		"NegativeUNL",
		"FlowSortStrands",
		"ExpandedSignerList",
		"CheckCashMakesTrustLine",
		"ImmediateOfferKilled",
		"NFTokenMintOffer",
		"Credentials",
		"AMMClawback",
		"MPTokensV1",
		"MPTokensV2",
		"DynamicMPT",
		"ConfidentialTransfer",
		"Sponsor",
		"DeepFreeze",
		"DynamicNFT",
		"PermissionedDomains",
		"BatchV1_1",
		"PermissionedDEX",
		"TokenEscrow",
		"fixTokenEscrowV1",
		"fixCleanup3_3_0",
		"fixCleanup3_2_0",
		// Retired
		"MultiSign",
		"TrustSetAuth",
		"FeeEscalation",
		"PayChan",
		"Escrow",
		"EnforceInvariants",
		"FlowCross",
		// Unsupported NonFungibleTokensV1_1 predecessor
		"NonFungibleTokensV1",
		"CryptoConditionsSuite",
	}

	for _, name := range expectedFeatures {
		f := FeatureByName(name)
		if f == nil {
			t.Errorf("Expected feature '%s' not found", name)
		}
	}
}
