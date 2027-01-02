// Copyright (c) 2024-2025. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package amendment

import (
	"bytes"
	"maps"
	"sort"
	"sync"

	"github.com/LeJamon/go-xrpl/protocol"
)

// majorityTimeSeconds is the duration an amendment must hold majority before it
// is enabled (14 days). Mirrors rippled's DEFAULT_AMENDMENT_MAJORITY_TIME used
// to project firstUnsupportedExpected.
const majorityTimeSeconds uint32 = 14 * 24 * 60 * 60

// Table tracks which amendments are enabled and manages voting.
// This is the central data structure for amendment management in the node.
type Table struct {
	mu sync.RWMutex

	provisional *provisionalAmendments

	// Accepted activations are visible to feature requests before validation.
	accepted map[[32]byte]bool

	// enabled tracks which amendments are currently enabled in the ledger
	enabled map[[32]byte]bool

	// vetoed tracks amendments that are explicitly vetoed by the operator
	vetoed map[[32]byte]bool

	// upVoted tracks amendments explicitly voted for by the operator
	upVoted map[[32]byte]bool

	// Validated majority entries remain addressable after they lose majority.
	entries map[[32]byte]string

	ledgerStatus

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

type ledgerStatus struct {
	unsupportedEnabled bool
	blocked            bool
	warned             bool
}

func (s *ledgerStatus) validate(seq uint32, projected bool) {
	if s.blocked {
		return
	}
	if s.unsupportedEnabled {
		s.blocked = true
	} else if !s.warned || protocol.IsFlagLedger(seq) {
		s.warned = projected
	}
}

// Fast load can be replaced at the same sequence before quorum. Only
// ledger-derived changes are provisional, never operator preferences.
type provisionalAmendments struct {
	ledgerStatus
	enabled  map[[32]byte]bool
	entries  map[[32]byte]bool
	replaced bool
}

// LedgerUpdate holds a complete amendment snapshot from a ledger.
type LedgerUpdate struct {
	Enabled     map[[32]byte]bool
	Majorities  map[[32]byte]uint32
	Provisional bool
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

// VoteSnapshot captures operator upvotes and vetoes at one point in time.
type VoteSnapshot struct {
	UpVoted map[[32]byte]bool
	Vetoed  map[[32]byte]bool
}

// NewTable creates a new Table with no enabled amendments.
func NewTable() *Table {
	return &Table{
		enabled: make(map[[32]byte]bool),
		vetoed:  make(map[[32]byte]bool),
		upVoted: make(map[[32]byte]bool),
		entries: make(map[[32]byte]string),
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
	t.enableLocked(featureID, true)
}

func (t *Table) enableLocked(featureID [32]byte, local bool) {
	if p := t.provisional; p != nil {
		delete(p.enabled, featureID)
		delete(p.entries, featureID)
	}
	delete(t.accepted, featureID)
	t.enabled[featureID] = true
	if !isSupported(featureID) {
		t.recordUnsupportedLocked(local)
	}
}

func (t *Table) recordUnsupportedLocked(local bool) {
	t.unsupportedEnabled = true
	t.blocked = t.blocked || local
	if p := t.provisional; p != nil {
		p.unsupportedEnabled = true
		p.blocked = p.blocked || local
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

// IsVetoed returns true if the amendment is vetoed.
func (t *Table) IsVetoed(featureID [32]byte) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.vetoed[featureID]
}

// VoteSnapshot returns a defensive copy of the operator's vote preferences.
func (t *Table) VoteSnapshot() VoteSnapshot {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return VoteSnapshot{
		UpVoted: maps.Clone(t.upVoted),
		Vetoed:  maps.Clone(t.vetoed),
	}
}

// AddEntry records an amendment the operator or a `feature` request named,
// with the name the vote carried, if any. A known name is kept when a later
// reference carries none. Mirrors the entries rippled's AmendmentTableImpl
// adds for upvotes and vetoes beyond its supported amendments.
func (t *Table) AddEntry(featureID [32]byte, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.entries[featureID]; ok && name == "" {
		name = existing
	}
	if t.provisional != nil {
		delete(t.provisional.entries, featureID)
	}
	t.entries[featureID] = name
}

// EntryName reports a retained entry and its name, which may be empty.
func (t *Table) EntryName(featureID [32]byte) (string, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	name, ok := t.entries[featureID]
	return name, ok
}

// RecordFeatureActivations publishes successful local activations for feature
// queries. A late validation of the parent still has its own majority window.
func (t *Table) RecordFeatureActivations(ids [][32]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.accepted == nil {
		t.accepted = make(map[[32]byte]bool)
	}
	for _, id := range ids {
		t.accepted[id] = true
		if !isSupported(id) {
			t.recordUnsupportedLocked(true)
			if p := t.provisional; p != nil {
				delete(p.entries, id)
			}
			if _, named := t.entries[id]; !named {
				t.entries[id] = ""
			}
		}
	}
}

// FeatureSnapshot includes locally accepted activations before quorum.
func (t *Table) FeatureSnapshot() *Table {
	view := t.Clone()
	for id := range view.accepted {
		view.Enable(id)
	}
	return view
}

// FindEntry resolves a live table name. A stored name replaces the registry
// name, even when the amendment is supported by this build.
func (t *Table) FindEntry(name string) [32]byte {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var match [32]byte
	found := false
	consider := func(id [32]byte) {
		entry := t.entries[id]
		if f := features[id]; entry == "" && f != nil && f.Supported == SupportedYes {
			entry = f.Name
		}
		// Use a stable order when several entries have the same name.
		if entry == name && (!found || bytes.Compare(id[:], match[:]) < 0) {
			match, found = id, true
		}
	}
	if f := featuresByName[name]; f != nil && f.Supported == SupportedYes {
		consider(f.ID)
	}
	for id := range t.entries {
		consider(id)
	}
	if name == "" {
		for id := range t.enabled {
			consider(id)
		}
		for id := range t.upVoted {
			consider(id)
		}
	}
	return match
}

// EntryIDs returns retained and explicitly upvoted amendment IDs.
func (t *Table) EntryIDs() [][32]byte {
	t.mu.RLock()
	defer t.mu.RUnlock()
	ids := make([][32]byte, 0, len(t.upVoted)+len(t.entries))
	for id := range t.upVoted {
		ids = append(ids, id)
	}
	for id := range t.entries {
		ids = append(ids, id)
	}
	return ids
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

// HasUnsupportedEnabled reports activation even when a UNL block defers
// the operational amendment block.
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

// UnsupportedMajorityWarning reports the admin warning and its optional date.
// A lost majority clears the date before the next flag ledger clears the warning.
func (t *Table) UnsupportedMajorityWarning() (expected *uint32, warned bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.blocked || !t.warned {
		return nil, false
	}
	if t.firstUnsupportedExpected == nil {
		return nil, true
	}
	at := *t.firstUnsupportedExpected
	return &at, true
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
// ledger at seq. A rejected startup ledger also needs a fresh projection
// when the replacement falls in the same 256-ledger window.
//
// The (seq-1) underflow at the initial lastUpdateSeq==0 is intentional and
// matches rippled bit-for-bit: (0-1)/256 wraps to a sentinel window so the first
// validated ledger always triggers a sync. Do not "fix" it.
func (t *Table) NeedValidatedLedger(seq uint32) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.provisional != nil && t.provisional.replaced {
		return true
	}
	return ((seq - 1) / protocol.FlagLedgerInterval) != ((t.lastUpdateSeq - 1) / protocol.FlagLedgerInterval)
}

// SetProvisionalLedger installs the startup ledger pending network confirmation.
func (t *Table) SetProvisionalLedger(seq uint32, enabled map[[32]byte]bool, majorities map[[32]byte]uint32) {
	t.ApplyValidatedLedger(seq, &LedgerUpdate{Enabled: enabled, Majorities: majorities, Provisional: true}, false)
}

func (t *Table) provisionalSnapshotLocked(update *LedgerUpdate) *provisionalAmendments {
	p := &provisionalAmendments{
		enabled:      make(map[[32]byte]bool),
		entries:      make(map[[32]byte]bool),
		ledgerStatus: t.ledgerStatus,
	}
	for id := range update.Enabled {
		if !t.enabled[id] {
			p.enabled[id] = true
		}
	}
	for id := range update.Majorities {
		if _, known := t.entries[id]; !known && !isSupported(id) {
			p.entries[id] = true
		}
	}
	return p
}

// ResolveProvisionalLedger keeps a rejected startup projection in place until
// the replacement can be read, even when both ledgers share a voting window.
func (t *Table) ResolveProvisionalLedger(replaced bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.provisional == nil || t.provisional.replaced {
		return
	}
	if replaced {
		t.provisional.replaced = true
	} else {
		t.provisional = nil
	}
}

// DoValidatedLedger applies a full validated snapshot with no UNL block.
func (t *Table) DoValidatedLedger(seq uint32, enabled map[[32]byte]bool, majorities map[[32]byte]uint32) {
	t.ApplyValidatedLedger(seq, &LedgerUpdate{Enabled: enabled, Majorities: majorities}, false)
}

// ApplyValidatedLedger reports whether this validation newly blocked the node.
// A nil update reuses the current voting window's amendment state.
func (t *Table) ApplyValidatedLedger(seq uint32, update *LedgerUpdate, unlBlocked bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	wasBlocked := t.blocked
	var startup *provisionalAmendments
	if update != nil {
		if update.Provisional {
			startup = t.provisionalSnapshotLocked(update)
		}
		t.validatedLedgerLocked(seq, update)
	}
	if !unlBlocked {
		projected := t.firstUnsupportedExpected != nil
		t.ledgerStatus.validate(seq, projected)
		if p := t.provisional; p != nil {
			p.ledgerStatus.validate(seq, projected)
		}
	}
	if startup != nil {
		t.provisional = startup
	}
	return !wasBlocked && t.blocked
}

func (t *Table) validatedLedgerLocked(seq uint32, update *LedgerUpdate) {
	if p := t.provisional; p != nil && p.replaced {
		for id := range p.enabled {
			delete(t.enabled, id)
		}
		for id := range p.entries {
			delete(t.entries, id)
		}
		t.ledgerStatus = p.ledgerStatus
		t.provisional = nil
	}
	for id := range update.Enabled {
		t.enableLocked(id, false)
	}
	t.lastUpdateSeq = seq

	var earliest uint32
	haveEarliest := false
	for hash, closeTime := range update.Majorities {
		if isSupported(hash) {
			continue
		}
		if p := t.provisional; p != nil {
			delete(p.entries, hash)
		}
		if _, known := t.entries[hash]; !known {
			t.entries[hash] = ""
		}
		if t.enabled[hash] || t.accepted[hash] {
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
	for id, name := range t.entries {
		clone.entries[id] = name
	}
	if p := t.provisional; p != nil {
		clone.provisional = &provisionalAmendments{
			enabled:      maps.Clone(p.enabled),
			entries:      maps.Clone(p.entries),
			ledgerStatus: p.ledgerStatus,
			replaced:     p.replaced,
		}
	}
	clone.accepted = maps.Clone(t.accepted)
	clone.ledgerStatus = t.ledgerStatus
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
