// Copyright (c) 2024-2025. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package amendment

import (
	"bytes"
	"maps"
	"sort"
	"sync"
)

// majorityTimeSeconds is the duration an amendment must hold majority before it
// is enabled (14 days). Mirrors rippled's DEFAULT_AMENDMENT_MAJORITY_TIME used
// to project firstUnsupportedExpected.
const majorityTimeSeconds uint32 = 14 * 24 * 60 * 60

// Table tracks which amendments are enabled and manages voting.
// This is the central data structure for amendment management in the node.
type Table struct {
	mu sync.RWMutex

	// enabled tracks which amendments are currently enabled in the ledger
	enabled map[[32]byte]bool

	// vetoed tracks amendments that are explicitly vetoed by the operator
	vetoed map[[32]byte]bool

	// upVoted tracks amendments explicitly voted for by the operator
	upVoted map[[32]byte]bool

	// names retains the persisted display name for unknown amendment IDs. The
	// state maps below remain the source of record presence.
	names map[[32]byte]string

	// records tracks default-down amendment states materialized by validated
	// majority processing. Unlike a live majority snapshot, these records remain
	// addressable after the amendment loses majority.
	records map[[32]byte]bool

	// unsupportedEnabled is set once an amendment this build does not support
	// becomes enabled. Cached counterpart of HasUnsupportedEnabled.
	// Mirrors rippled's AmendmentTableImpl::unsupportedEnabled_.
	unsupportedEnabled bool

	// blocked is sticky: once an unsupported amendment activates the node can no
	// longer validate new ledgers. Mirrors NetworkOPs::amendmentBlocked_.
	blocked bool

	// lastUpdateSeq is the sequence of the last validated ledger folded into the
	// table by DoValidatedLedger. Mirrors AmendmentTableImpl::lastUpdateSeq_.
	lastUpdateSeq uint32

	// firstUnsupportedExpected, when set, is the projected close time (XRPL epoch
	// seconds) at which the earliest unsupported amendment holding majority would
	// activate. nil when no unsupported amendment currently holds majority.
	// Mirrors AmendmentTableImpl::firstUnsupportedExpected_.
	firstUnsupportedExpected *uint32

	// lastVote caches the tallies from the most recent voting round for RPC
	// introspection (the `feature` command). nil until the first round.
	// Mirrors AmendmentTableImpl::lastVote_.
	lastVote *LastVote
}

// LastVote captures the per-amendment tallies from the most recent amendment
// voting round, for admin `feature` RPC introspection. Mirrors rippled's
// AmendmentSet (votes_, trustedValidations_, threshold_).
type LastVote struct {
	// TrustedValidations is the number of trusted validations counted.
	TrustedValidations int
	// Threshold is the yes-vote count an amendment needed to pass this round.
	Threshold int
	// Votes is the yes-vote count per amendment hash.
	Votes map[[32]byte]int
}

// NewTable creates a new Table with no enabled amendments.
func NewTable() *Table {
	return &Table{
		enabled: make(map[[32]byte]bool),
		vetoed:  make(map[[32]byte]bool),
		upVoted: make(map[[32]byte]bool),
		names:   make(map[[32]byte]string),
		records: make(map[[32]byte]bool),
	}
}

// isSupported reports whether the given amendment is recognised and supported
// by this build.
func isSupported(featureID [32]byte) bool {
	f := FeatureByID(featureID)
	return f != nil && f.Supported == SupportedYes
}

// IsEnabled returns true if the amendment with the given ID is enabled.
func (t *Table) IsEnabled(featureID [32]byte) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.enabled[featureID]
}

// IsSupported returns true if the amendment with the given ID is supported
// by this node's code.
func (t *Table) IsSupported(featureID [32]byte) bool {
	return isSupported(featureID)
}

// Enable marks an amendment as enabled. This should be called when an
// amendment passes voting and becomes active in the ledger.
func (t *Table) Enable(featureID [32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.enabled[featureID] = true
	if !isSupported(featureID) {
		t.unsupportedEnabled = true
	}
}

// Disable marks an amendment as not enabled. This is primarily for testing.
func (t *Table) Disable(featureID [32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.enabled, featureID)
}

// EnabledIDs returns a slice of all enabled amendment IDs.
func (t *Table) EnabledIDs() [][32]byte {
	t.mu.RLock()
	defer t.mu.RUnlock()

	result := make([][32]byte, 0, len(t.enabled))
	for id := range t.enabled {
		result = append(result, id)
	}
	return result
}

// Veto marks an amendment as vetoed, preventing this node from voting for it.
func (t *Table) Veto(featureID [32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.vetoed[featureID] = true
	delete(t.upVoted, featureID)
}

// Unveto removes the veto on an amendment.
func (t *Table) Unveto(featureID [32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.vetoed, featureID)
}

// UpVote explicitly votes for an amendment.
func (t *Table) UpVote(featureID [32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.upVoted[featureID] = true
	delete(t.vetoed, featureID)
}

// LoadVote restores a persisted operator preference. Down-votes for unknown
// IDs are ignored, while up-votes create a named dynamic record, matching the
// FeatureVotes startup behavior in rippled.
func (t *Table) LoadVote(featureID [32]byte, name string, vetoed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	feature := t.featureLocked(featureID)
	if feature == nil && vetoed {
		return
	}
	if name != "" {
		t.names[featureID] = name
	}
	if feature != nil && feature.Vote == VoteObsolete {
		return
	}
	if vetoed {
		t.vetoed[featureID] = true
		delete(t.upVoted, featureID)
		return
	}
	t.upVoted[featureID] = true
	delete(t.vetoed, featureID)
}

// ApplyVote performs the feature-RPC vote transition while holding the table
// lock. It returns the resulting feature (nil when an unknown ID has no state)
// and whether the effective vote changed, allowing the service to persist only
// real transitions without a check-then-update race.
func (t *Table) ApplyVote(featureID [32]byte, vetoed bool) (*Feature, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	feature := t.featureLocked(featureID)
	if vetoed {
		if feature == nil {
			// Rippled's veto first adds an unknown record, then observes that its
			// default vote is already down; this is intentionally not persisted.
			t.vetoed[featureID] = true
			delete(t.upVoted, featureID)
			return t.featureLocked(featureID), false
		}
		if feature.Vote == VoteObsolete {
			return feature, false
		}
		changed := t.upVoted[featureID] ||
			(!t.vetoed[featureID] && feature.Vote == VoteDefaultYes)
		t.vetoed[featureID] = true
		delete(t.upVoted, featureID)
		return t.featureLocked(featureID), changed
	}

	if feature == nil || feature.Vote == VoteObsolete || t.upVoted[featureID] ||
		(!t.vetoed[featureID] && feature.Vote == VoteDefaultYes) {
		return feature, false
	}
	delete(t.vetoed, featureID)
	t.upVoted[featureID] = true
	return t.featureLocked(featureID), true
}

// FeatureByID returns a registered feature or a copy of an unknown feature
// represented by this table's state maps. Majority-only IDs are not records.
func (t *Table) FeatureByID(featureID [32]byte) *Feature {
	if t == nil {
		feature := FeatureByID(featureID)
		if feature == nil || feature.Supported != SupportedYes {
			return nil
		}
		return feature
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.featureLocked(featureID)
}

// FeatureByName returns a registered feature or a dynamic feature with the
// exact persisted name. Name matching is case-sensitive.
func (t *Table) FeatureByName(name string) *Feature {
	if t != nil {
		if name == "" {
			for _, feature := range t.Features() {
				if feature.Name == "" {
					return feature
				}
			}
			return nil
		}
		t.mu.RLock()
		defer t.mu.RUnlock()
		for id, stored := range t.names {
			if stored == name {
				return t.featureLocked(id)
			}
		}
	}
	f := FeatureByName(name)
	if f == nil || !f.IsSupported() || (t != nil && t.names[f.ID] != "") {
		return nil
	}
	return f
}

// Features returns supported registry defaults and any dynamic or unsupported
// records represented by this table's state maps, in deterministic ID order.
// The slice and each feature are independent copies. A nil table has no dynamic
// state and therefore returns only supported registry defaults.
func (t *Table) Features() []*Feature {
	if t == nil {
		return SupportedFeatures()
	}
	features := SupportedFeatures()
	t.mu.RLock()
	for _, feature := range features {
		if name := t.names[feature.ID]; name != "" {
			feature.Name = name
		}
	}
	ids := make(map[[32]byte]struct{}, len(t.enabled)+len(t.vetoed)+len(t.upVoted)+len(t.records))
	for id := range t.enabled {
		ids[id] = struct{}{}
	}
	for id := range t.vetoed {
		ids[id] = struct{}{}
	}
	for id := range t.upVoted {
		ids[id] = struct{}{}
	}
	for id := range t.records {
		ids[id] = struct{}{}
	}
	for id := range ids {
		feature := FeatureByID(id)
		if feature != nil && feature.Supported == SupportedYes {
			continue
		}
		features = append(features, &Feature{
			Name:      t.names[id],
			ID:        id,
			Supported: SupportedNo,
			Vote:      VoteDefaultNo,
		})
	}
	t.mu.RUnlock()
	sort.Slice(features, func(i, j int) bool {
		return bytes.Compare(features[i].ID[:], features[j].ID[:]) < 0
	})
	return features
}

func (t *Table) hasRecordLocked(featureID [32]byte) bool {
	_, enabled := t.enabled[featureID]
	_, vetoed := t.vetoed[featureID]
	_, upVoted := t.upVoted[featureID]
	_, record := t.records[featureID]
	return enabled || vetoed || upVoted || record
}

func (t *Table) featureLocked(featureID [32]byte) *Feature {
	feature := FeatureByID(featureID)
	if feature != nil && feature.Supported == SupportedYes {
		if name := t.names[featureID]; name != "" {
			feature.Name = name
		}
		return feature
	}
	if !t.hasRecordLocked(featureID) {
		return nil
	}
	return &Feature{
		Name:      t.names[featureID],
		ID:        featureID,
		Supported: SupportedNo,
		Vote:      VoteDefaultNo,
	}
}

// IsVetoed returns true if the amendment is vetoed.
func (t *Table) IsVetoed(featureID [32]byte) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.vetoed[featureID]
}

// IsUpVoted returns true if the amendment is explicitly upvoted.
func (t *Table) IsUpVoted(featureID [32]byte) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.upVoted[featureID]
}

// Desired returns the supported amendments this node currently votes to enable.
func (t *Table) Desired() [][32]byte {
	t.mu.RLock()
	defer t.mu.RUnlock()

	result := make([][32]byte, 0)
	for _, feature := range AllFeatures() {
		if feature.Supported != SupportedYes || feature.Vote == VoteObsolete || t.vetoed[feature.ID] {
			continue
		}
		if t.upVoted[feature.ID] ||
			(feature.Vote == VoteDefaultYes && !feature.Retired) {
			result = append(result, feature.ID)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return bytes.Compare(result[i][:], result[j][:]) < 0
	})
	return result
}

// HasUnsupportedEnabled returns the sticky unsupportedEnabled flag: true once an
// amendment this build does not support has been enabled. It reads the cached
// flag (the same value DoValidatedLedger uses to engage blocking) rather than
// re-scanning the enabled set, so the two never disagree. Mirrors rippled's
// AmendmentTableImpl::unsupportedEnabled_.
func (t *Table) HasUnsupportedEnabled() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.unsupportedEnabled
}

// UnsupportedEnabledIDs returns a slice of enabled amendment IDs that are
// not supported by this node.
func (t *Table) UnsupportedEnabledIDs() [][32]byte {
	t.mu.RLock()
	defer t.mu.RUnlock()

	result := make([][32]byte, 0)
	for id := range t.enabled {
		f := FeatureByID(id)
		if f == nil || f.Supported != SupportedYes {
			result = append(result, id)
		}
	}
	return result
}

// IsBlocked reports whether the node is amendment-blocked: an amendment this
// build does not support has activated, so the node can no longer validate new
// ledgers. Sticky once set. Mirrors NetworkOPs::isAmendmentBlocked.
func (t *Table) IsBlocked() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.blocked
}

// FirstUnsupportedExpected returns the projected activation time (XRPL epoch
// seconds) of the earliest unsupported amendment currently holding majority,
// or (0, false) when none. Mirrors AmendmentTableImpl::firstUnsupportedExpected.
func (t *Table) FirstUnsupportedExpected() (uint32, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.firstUnsupportedExpected == nil {
		return 0, false
	}
	return *t.firstUnsupportedExpected, true
}

// SetLastVote stores the tallies from the most recent voting round. The Votes
// map is copied defensively. Mirrors stashing AmendmentSet into lastVote_.
func (t *Table) SetLastVote(v *LastVote) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v == nil {
		t.lastVote = nil
		return
	}
	cp := &LastVote{
		TrustedValidations: v.TrustedValidations,
		Threshold:          v.Threshold,
		Votes:              make(map[[32]byte]int, len(v.Votes)),
	}
	maps.Copy(cp.Votes, v.Votes)
	t.lastVote = cp
}

// LastVote returns the most recent voting-round tallies, or nil if no round has
// been recorded. The returned value is a defensive copy.
func (t *Table) LastVote() *LastVote {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.lastVote == nil {
		return nil
	}
	cp := &LastVote{
		TrustedValidations: t.lastVote.TrustedValidations,
		Threshold:          t.lastVote.Threshold,
		Votes:              make(map[[32]byte]int, len(t.lastVote.Votes)),
	}
	maps.Copy(cp.Votes, t.lastVote.Votes)
	return cp
}

// NeedValidatedLedger reports whether DoValidatedLedger should run for the
// ledger at seq. Amendment state can only change at flag ledgers (every 256),
// so it returns true only when seq and the last folded-in ledger fall in
// different 256-ledger windows. Mirrors AmendmentTableImpl::needValidatedLedger.
//
// The (seq-1) underflow at the initial lastUpdateSeq==0 is intentional and
// matches rippled bit-for-bit: (0-1)/256 wraps to a sentinel window so the first
// validated ledger always triggers a sync. Do not "fix" it.
func (t *Table) NeedValidatedLedger(seq uint32) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return ((seq - 1) / 256) != ((t.lastUpdateSeq - 1) / 256)
}

// DoValidatedLedger re-syncs the in-memory table from a validated flag ledger:
// it enables every amendment in `enabled` and recomputes
// firstUnsupportedExpected from `majorities` (amendment hash → majority close
// time in XRPL epoch seconds). Blocking is engaged once an unsupported
// amendment is enabled. Mirrors AmendmentTableImpl::doValidatedLedger.
func (t *Table) DoValidatedLedger(seq uint32, enabled map[[32]byte]bool, majorities map[[32]byte]uint32) {
	// enable() locks internally; run it before taking the lock, as rippled does.
	for id := range enabled {
		t.Enable(id)
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.lastUpdateSeq = seq

	var earliest uint32
	haveEarliest := false
	for hash, closeTime := range majorities {
		feature := FeatureByID(hash)
		if (feature == nil || feature.Supported != SupportedYes) && !t.hasRecordLocked(hash) {
			t.records[hash] = true
		}
		if t.enabled[hash] {
			continue
		}
		if isSupported(hash) {
			continue
		}
		if !haveEarliest || closeTime < earliest {
			earliest = closeTime
			haveEarliest = true
		}
	}
	if haveEarliest {
		projected := earliest + majorityTimeSeconds
		t.firstUnsupportedExpected = &projected
	} else {
		t.firstUnsupportedExpected = nil
	}

	if t.unsupportedEnabled {
		t.blocked = true
	}
}

// EnabledCount returns the number of enabled amendments.
func (t *Table) EnabledCount() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.enabled)
}

// Clone creates a copy of the Table.
func (t *Table) Clone() *Table {
	t.mu.RLock()
	defer t.mu.RUnlock()

	clone := NewTable()
	for id := range t.enabled {
		clone.enabled[id] = true
	}
	for id := range t.vetoed {
		clone.vetoed[id] = true
	}
	for id := range t.upVoted {
		clone.upVoted[id] = true
	}
	for id, name := range t.names {
		clone.names[id] = name
	}
	for id := range t.records {
		clone.records[id] = true
	}
	clone.unsupportedEnabled = t.unsupportedEnabled
	clone.blocked = t.blocked
	clone.lastUpdateSeq = t.lastUpdateSeq
	if t.firstUnsupportedExpected != nil {
		v := *t.firstUnsupportedExpected
		clone.firstUnsupportedExpected = &v
	}
	if t.lastVote != nil {
		cp := &LastVote{
			TrustedValidations: t.lastVote.TrustedValidations,
			Threshold:          t.lastVote.Threshold,
			Votes:              make(map[[32]byte]int, len(t.lastVote.Votes)),
		}
		maps.Copy(cp.Votes, t.lastVote.Votes)
		clone.lastVote = cp
	}
	return clone
}
