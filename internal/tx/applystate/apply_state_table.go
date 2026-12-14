package applystate

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	ledgercore "github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/invariants"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// Action represents the type of modification to a ledger entry
type Action int

const (
	// ActionCache means the entry was read but not modified
	ActionCache Action = iota
	// ActionInsert means a new entry was created
	ActionInsert
	// ActionModify means an existing entry was modified
	ActionModify
	// ActionErase means an entry was deleted
	ActionErase
)

// TrackedEntry represents a ledger entry being tracked for changes
type TrackedEntry struct {
	Action   Action
	Original []byte // Original state (nil for inserts)
	Current  []byte // Current state (the final pre-erase image for deletes)

	// reinserted marks a modify produced by erase-then-insert of the same key
	// (rippled ApplyStateTable::insert after erase → Action::modify,
	// ApplyStateTable.cpp:483-487). For such a node rippled's curNode is a fresh
	// SLE, so threadItem reads a zero PreviousTxnID and emits no node-level
	// PreviousTxnID. A normal in-place modify (Cache→modify / update) instead
	// uses the original node's PreviousTxnID — even when goXRPL's serializer
	// drops it from Current and threading re-adds it.
	reinserted bool

	// threadPrev* capture Current's PreviousTxnID/PreviousTxnLgrSeq as they
	// existed BEFORE applyThreading threaded this tx onto the entry — the value
	// rippled's threadItem reads from curNode (ApplyStateTable.cpp:552-581 via
	// STLedgerEntry::thread). Used by buildModifiedNode for reinserted nodes.
	hasThreadPrev      bool
	threadPrevTxnID    [32]byte
	threadPrevTxnLgrSq uint32
}

// ThreadedOwner: thread-only modification to an SLE (PreviousTxnID /
// PreviousTxnLgrSeq bumped, business fields unchanged). Mirrors
// rippled's `Mods` table at ApplyStateTable.cpp:584-633 — kept out of
// items_ (Action::cache, skipped by apply loop :141-143) so the
// emitted AffectedNode carries only {LedgerIndex, LedgerEntryType,
// PreviousTxnID, PreviousTxnLgrSeq}, no FinalFields / PreviousFields.
type ThreadedOwner struct {
	EntryType            entry.Type
	OldPreviousTxnID     [32]byte
	OldPreviousTxnLgrSeq uint32
	Updated              []byte // SLE bytes after threadItem write
}

// ApplyStateTable wraps a LedgerView and tracks all modifications
// for automatic metadata generation, similar to rippled's ApplyStateTable
type ApplyStateTable struct {
	base  AtomicLedgerView
	items map[[32]byte]*TrackedEntry
	// Only locally introduced keys need a successor index. Cached reads and
	// modified base entries are already ordered by base.Succ.
	insertedKeys     state.OrderedLedgerKeys
	threadOnlyOwners map[[32]byte]*ThreadedOwner
	recordError      func(error)
	drops            drops.XRPAmount
	txHash           [32]byte
	txSeq            uint32
	rules            *amendment.Rules
	images           decodedImages
}

type AtomicLedgerView interface {
	tx.LedgerView
	ledgercore.AtomicWriter
}

var _ AtomicLedgerView = (*ApplyStateTable)(nil)

// NewApplyStateTable creates a new ApplyStateTable wrapping the given base view.
// rules controls amendment-gated behaviour (threading, metadata flags).
// If nil, defaults to all amendments enabled.
func NewApplyStateTable(base AtomicLedgerView, txHash [32]byte, txSeq uint32, rules *amendment.Rules) *ApplyStateTable {
	return newApplyStateTable(base, txHash, txSeq, rules, nil)
}

// NewApplyStateTableWithErrorRecorder creates an ApplyStateTable that reports
// errors from its underlying view to record. This keeps ledger-operation
// failures observable when a transaction handler turns them into a TER.
func NewApplyStateTableWithErrorRecorder(
	base AtomicLedgerView,
	txHash [32]byte,
	txSeq uint32,
	rules *amendment.Rules,
	record func(error),
) *ApplyStateTable {
	return newApplyStateTable(base, txHash, txSeq, rules, record)
}

func newApplyStateTable(
	base AtomicLedgerView,
	txHash [32]byte,
	txSeq uint32,
	rules *amendment.Rules,
	record func(error),
) *ApplyStateTable {
	return &ApplyStateTable{
		base:             base,
		items:            make(map[[32]byte]*TrackedEntry),
		threadOnlyOwners: make(map[[32]byte]*ThreadedOwner),
		recordError:      record,
		txHash:           txHash,
		txSeq:            txSeq,
		rules:            rules,
	}
}

func (t *ApplyStateTable) clone() *ApplyStateTable {
	items := make(map[[32]byte]*TrackedEntry, len(t.items))
	for key, entry := range t.items {
		cloned := *entry
		cloned.Original = bytes.Clone(entry.Original)
		cloned.Current = bytes.Clone(entry.Current)
		items[key] = &cloned
	}

	threadOnlyOwners := make(map[[32]byte]*ThreadedOwner, len(t.threadOnlyOwners))
	for key, owner := range t.threadOnlyOwners {
		cloned := *owner
		cloned.Updated = bytes.Clone(owner.Updated)
		threadOnlyOwners[key] = &cloned
	}

	return &ApplyStateTable{
		base:             t.base,
		items:            items,
		insertedKeys:     slices.Clone(t.insertedKeys),
		threadOnlyOwners: threadOnlyOwners,
		recordError:      t.recordError,
		drops:            t.drops,
		txHash:           t.txHash,
		txSeq:            t.txSeq,
		rules:            t.rules,
	}
}

func (t *ApplyStateTable) record(err error) error {
	if err != nil && t.recordError != nil {
		t.recordError(err)
	}
	return err
}

func (t *ApplyStateTable) adopt(staged *ApplyStateTable) {
	t.items = staged.items
	t.insertedKeys = staged.insertedKeys
	t.threadOnlyOwners = staged.threadOnlyOwners
	t.drops = staged.drops
}

func (t *ApplyStateTable) ApplyAtomically(apply func(ledgercore.Writer) error) error {
	staged := t.clone()
	if err := apply(staged); err != nil {
		return err
	}
	t.adopt(staged)
	return nil
}

// Read reads a ledger entry, tracking it as cached
func (t *ApplyStateTable) Read(k keylet.Keylet) ([]byte, error) {
	// Check if already tracked
	if entry, exists := t.items[k.Key]; exists {
		if entry.Action == ActionErase {
			return nil, nil
		}
		if !state.MatchesKeyletType(k, entry.Current) {
			return nil, nil
		}
		return entry.Current, nil
	}

	// Read from base
	data, err := t.base.Read(k)
	if err != nil {
		return nil, t.record(err)
	}
	if data != nil && !state.MatchesKeyletType(k, data) {
		return nil, nil
	}

	// Only track entries that exist in the base
	if data != nil {
		t.items[k.Key] = &TrackedEntry{
			Action:   ActionCache,
			Original: data,
			Current:  data,
		}
	}

	return data, nil
}

// Exists checks if an entry exists
func (t *ApplyStateTable) Exists(k keylet.Keylet) (bool, error) {
	if entry, exists := t.items[k.Key]; exists {
		return entry.Action != ActionErase && state.MatchesKeyletType(k, entry.Current), nil
	}
	exists, err := t.base.Exists(k)
	return exists, t.record(err)
}

// IsTracked reports whether the apply table has already observed this ledger
// index in the current transaction view.
func (t *ApplyStateTable) IsTracked(key [32]byte) bool {
	_, ok := t.items[key]
	return ok
}

// Insert adds a new entry
func (t *ApplyStateTable) Insert(k keylet.Keylet, data []byte) error {
	// Check if already exists in tracking
	if entry, exists := t.items[k.Key]; exists {
		if entry.Action != ActionErase {
			return ledgercore.ErrEntryExists
		}
		// Re-inserting a deleted entry becomes a modify
		entry.Action = ActionModify
		entry.Current = bytes.Clone(data)
		entry.reinserted = true
		if entry.Original == nil {
			t.insertedKeys.Add(k.Key)
		}
		return nil
	}

	exists, err := t.base.Exists(keylet.Keylet{Type: entry.TypeAny, Key: k.Key})
	if err != nil {
		return t.record(err)
	}
	if exists {
		return ledgercore.ErrParentEntryExists
	}

	// Track as insert
	t.insertedKeys.Add(k.Key)
	t.items[k.Key] = &TrackedEntry{
		Action:   ActionInsert,
		Original: nil,
		Current:  bytes.Clone(data),
	}

	return nil
}

// Update modifies an existing entry
func (t *ApplyStateTable) Update(k keylet.Keylet, data []byte) error {
	// Check if tracked
	if entry, exists := t.items[k.Key]; exists {
		if entry.Action == ActionErase {
			return fmt.Errorf("entry not found (deleted)")
		}
		if entry.Action == ActionCache {
			entry.Action = ActionModify
		}
		// For insert, keep it as insert with new data
		entry.Current = bytes.Clone(data)
		return nil
	}

	// Read original from base to track it
	original, err := t.base.Read(k)
	if err != nil {
		return t.record(err)
	}

	if original == nil {
		t.insertedKeys.Add(k.Key)
		// Entry doesn't exist in base — treat as insert.
		// This happens when a prior transaction in the same ledger erased
		// the entry, then a subsequent operation re-creates it via Update().
		// Reference: rippled's ApplyView uses insert() for new entries.
		t.items[k.Key] = &TrackedEntry{
			Action:  ActionInsert,
			Current: bytes.Clone(data),
		}
	} else {
		// Track as modified
		t.items[k.Key] = &TrackedEntry{
			Action:   ActionModify,
			Original: original,
			Current:  bytes.Clone(data),
		}
	}

	return nil
}

// Erase removes an entry
func (t *ApplyStateTable) Erase(k keylet.Keylet) error {
	t.insertedKeys.Remove(k.Key)
	// Check if tracked
	if entry, exists := t.items[k.Key]; exists {
		if entry.Action == ActionErase {
			return fmt.Errorf("entry already deleted")
		}
		if entry.Action == ActionInsert {
			// Inserting then deleting = no change, remove from tracking
			delete(t.items, k.Key)
			return nil
		}
		// Cache or Modify -> Erase
		// Keep Current as the state before deletion (for metadata PreviousFields)
		entry.Action = ActionErase
		// Note: entry.Current keeps its value (state before deletion)
		return nil
	}

	// Read original from base
	original, err := t.base.Read(k)
	if err != nil {
		return t.record(err)
	}

	// Track as erased - Current = Original since there were no modifications
	t.items[k.Key] = &TrackedEntry{
		Action:   ActionErase,
		Original: original,
		Current:  original, // Keep original as current (no modifications before deletion)
	}

	return nil
}

// IsErased returns true if the entry at the given key has been erased.
func (t *ApplyStateTable) IsErased(k keylet.Keylet) bool {
	if entry, exists := t.items[k.Key]; exists {
		return entry.Action == ActionErase
	}
	return false
}

// AdjustDropsDestroyed records destroyed XRP
func (t *ApplyStateTable) AdjustDropsDestroyed(drops drops.XRPAmount) error {
	t.drops = t.drops.Add(drops)
	return nil
}

// ForEach iterates over all state entries, reflecting local modifications.
// Locally inserted and modified entries use their current data.
// Locally erased entries are skipped.
// Base entries not touched locally are passed through unchanged.
func (t *ApplyStateTable) ForEach(fn func(key [32]byte, data []byte) bool) error {
	// First, yield all locally tracked entries (inserts, modifications, cached reads)
	for key, entry := range t.items {
		if entry.Action == ActionErase {
			continue
		}
		if !fn(key, entry.Current) {
			return nil
		}
	}

	// Then iterate the base, skipping any key already in our local items
	err := t.base.ForEach(func(key [32]byte, data []byte) bool {
		if _, exists := t.items[key]; exists {
			return true // already yielded or erased — skip
		}
		return fn(key, data)
	})
	return t.record(err)
}

// Succ returns the first entry with key > the given key.
// Combines local items with the base view's Succ.
// Reference: rippled ReadView::succ()
func (t *ApplyStateTable) Succ(key [32]byte) ([32]byte, []byte, bool, error) {
	var bestKey [32]byte
	var bestData []byte
	found := false

	if k, ok := t.insertedKeys.Successor(key); ok {
		bestKey, bestData, found = k, t.items[k].Current, true
	}

	// Check base view, looping past locally-deleted entries.
	// When the base returns an entry that's been deleted in our overlay,
	// we must ask for the NEXT one (using the deleted key as new search key).
	searchBase := key
	for {
		baseKey, baseData, baseFound, err := t.base.Succ(searchBase)
		if err != nil {
			return [32]byte{}, nil, false, t.record(err)
		}
		if !baseFound {
			break
		}

		if entry, exists := t.items[baseKey]; exists && entry.Action == ActionErase {
			// Base entry is deleted locally — skip it and look for the next one
			searchBase = baseKey
			continue
		}

		// If locally modified, use local data
		if entry, exists := t.items[baseKey]; exists {
			baseData = entry.Current
		}

		if !found || bytes.Compare(baseKey[:], bestKey[:]) < 0 {
			bestKey = baseKey
			bestData = baseData
			found = true
		}
		break
	}

	return bestKey, bestData, found, nil
}

func sortedLedgerKeys[V any](entries map[[32]byte]V) [][32]byte {
	keys := make([][32]byte, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	return keys
}

// Apply commits all changes to the base view and returns generated metadata.
// Threading and metadata generation complete before changes are flushed.
// Reference: rippled ApplyStateTable.cpp apply() lines 113-292
func (t *ApplyStateTable) Apply() (*tx.Metadata, error) {
	staged := t.clone()
	staged.images = decodedImages{}
	staged.applyThreading()
	metadata, err := staged.applyOrdered(
		staged.base,
		sortedLedgerKeys(staged.items),
		sortedLedgerKeys(staged.threadOnlyOwners),
	)
	if err != nil {
		return nil, err
	}
	t.adopt(staged)
	return metadata, nil
}

// Preview generates the same metadata as Apply without mutating the base view.
func (t *ApplyStateTable) Preview() (*tx.Metadata, error) {
	staged := t.clone()
	staged.images = decodedImages{}
	staged.applyThreading()
	return staged.applyOrdered(
		nil,
		sortedLedgerKeys(staged.items),
		sortedLedgerKeys(staged.threadOnlyOwners),
	)
}

// ApplyUnthreaded commits changes without updating transaction threading.
func (t *ApplyStateTable) ApplyUnthreaded() error {
	staged := t.clone()
	_, err := staged.applyOrdered(
		staged.base,
		sortedLedgerKeys(staged.items),
		sortedLedgerKeys(staged.threadOnlyOwners),
	)
	if err != nil {
		return err
	}
	t.adopt(staged)
	return nil
}

// PreviewAndApplyUnthreaded returns Preview's metadata, then commits the
// changes without threading as ApplyUnthreaded does, building metadata once.
// Skipping the unthreaded build loses no failure: threading re-encodes only
// entries that decode, so the preview decodes every image it would have.
func (t *ApplyStateTable) PreviewAndApplyUnthreaded() (*tx.Metadata, error) {
	metadata, err := t.Preview()
	if err != nil {
		return nil, err
	}
	if err := t.commit(t.base, sortedLedgerKeys(t.items), sortedLedgerKeys(t.threadOnlyOwners)); err != nil {
		return nil, err
	}
	return metadata, nil
}

func (t *ApplyStateTable) applyOrdered(
	atomicBase ledgercore.AtomicWriter,
	itemKeys, ownerKeys [][32]byte,
) (*tx.Metadata, error) {
	metadata := &tx.Metadata{
		AffectedNodes: make([]tx.AffectedNode, 0),
	}

	for _, key := range itemKeys {
		entry := t.items[key]
		switch entry.Action {
		case ActionCache:
			// No change, skip
			continue

		case ActionInsert:
			node, err := t.buildCreatedNode(key, entry.Current)
			if err != nil {
				return nil, err
			}
			metadata.AffectedNodes = append(metadata.AffectedNodes, node)

		case ActionModify:
			// Skip if no actual change
			if bytes.Equal(entry.Original, entry.Current) {
				continue
			}

			node, err := t.buildModifiedNode(key, entry.Original, entry.Current)
			if err != nil {
				return nil, err
			}
			metadata.AffectedNodes = append(metadata.AffectedNodes, node)

		case ActionErase:
			node, err := t.buildDeletedNode(key, entry.Original, entry.Current)
			if err != nil {
				return nil, err
			}
			metadata.AffectedNodes = append(metadata.AffectedNodes, node)
		}
	}

	// Thread-only owners: rippled ApplyStateTable.cpp:552-582 (threadItem).
	// rippled's threadItem creates an AffectedNode entry for the threaded
	// SLE ONLY when the previous PreviousTxnID is non-zero (line 560:
	// `if (!prevTxID.isZero())`). Brand-new owner accounts whose
	// PreviousTxnID has never been set get their SLE rewritten in the
	// Mods table (rawReplace into view) but DON'T appear in metadata.
	//
	// Issue #470: goxrpl was unconditionally emitting a bare ModifiedNode
	// for every threaded owner, including those whose PreviousTxnID was
	// zero. Those extra leaves inflated every tx's meta blob → tx+meta
	// SHAMap root diverged from rippled → fork at the first ledger
	// carrying transactions that touched fresh owner accounts.
	for _, key := range ownerKeys {
		owner := t.threadOnlyOwners[key]
		if entry, alreadyEmitted := t.items[key]; alreadyEmitted {
			// Skip the bare emission only when the tracked item emits its own
			// node. A no-op ActionModify (Original == Current) is dropped by the
			// meta loop's bytes.Equal skip, so its bare threaded node must be
			// emitted here — this is the order-dependent case from threadOwners
			// where a later-keyed deleted/created child threads a force-marked
			// payment destination (rippled's getForMod bare-node path).
			noopModify := entry.Action == ActionModify && bytes.Equal(entry.Original, entry.Current)
			if entry.Action != ActionCache && !noopModify {
				continue
			}
		}
		if owner.OldPreviousTxnID != ([32]byte{}) {
			// OLD prev fields per rippled ApplyStateTable.cpp:570-571.
			w := newNodeWriter(modifiedNodeHeader, owner.EntryType, 0)
			w.previousTxn(owner.OldPreviousTxnID, owner.OldPreviousTxnLgrSeq)
			w.ledgerIndex(key)
			node := tx.AffectedNode{
				NodeType:          "ModifiedNode",
				LedgerEntryType:   owner.EntryType.String(),
				LedgerIndex:       protocol.UpperHex(key[:]),
				PreviousTxnID:     protocol.UpperHex(owner.OldPreviousTxnID[:]),
				PreviousTxnLgrSeq: owner.OldPreviousTxnLgrSeq,
				Binary:            w.finish(),
			}
			metadata.AffectedNodes = append(metadata.AffectedNodes, node)
		}
	}

	if atomicBase == nil {
		return metadata, nil
	}

	// Metadata builders may fail; keep the base unchanged until all succeed.
	if err := t.commit(atomicBase, itemKeys, ownerKeys); err != nil {
		return nil, err
	}
	return metadata, nil
}

// commit writes the tracked changes to atomicBase in one atomic step.
func (t *ApplyStateTable) commit(atomicBase ledgercore.AtomicWriter, itemKeys, ownerKeys [][32]byte) error {
	err := atomicBase.ApplyAtomically(func(base ledgercore.Writer) error {
		for _, key := range itemKeys {
			entry := t.items[key]
			switch entry.Action {
			case ActionInsert:
				if err := base.Insert(keylet.Keylet{Key: key}, entry.Current); err != nil {
					return err
				}
			case ActionModify:
				if bytes.Equal(entry.Original, entry.Current) {
					continue
				}
				if err := base.Update(keylet.Keylet{Key: key}, entry.Current); err != nil {
					return err
				}
			case ActionErase:
				if err := base.Erase(keylet.Keylet{Key: key}); err != nil {
					return err
				}
			}
		}

		for _, key := range ownerKeys {
			owner := t.threadOnlyOwners[key]
			if err := base.Update(keylet.Keylet{Key: key}, owner.Updated); err != nil {
				return err
			}
		}

		if t.drops.IsPositive() {
			if err := base.AdjustDropsDestroyed(t.drops); err != nil {
				return err
			}
		}
		return nil
	})
	return t.record(err)
}

// effectiveRules returns the amendment rules for this apply table.
// Rules MUST be set by the caller. See Engine.rules in engine.go for
// the rationale — mirroring rippled's `Rules() = delete`, there is no
// silent fallback. Callers (engine.Apply, batch tx paths) thread
// rules through from the parent ledger's Amendments SLE; tests pass
// AllSupportedRules() or EmptyRules() explicitly.
func (t *ApplyStateTable) effectiveRules() *amendment.Rules {
	if t.rules == nil {
		panic("applystate.ApplyStateTable: rules is nil — caller must pass " +
			"amendment.Rules at construction (NewApplyStateTable).")
	}
	return t.rules
}

// applyThreading updates PreviousTxnID/PreviousTxnLgrSeq on affected entries
// and their owner accounts. This matches rippled's ApplyStateTable threading logic.
func (t *ApplyStateTable) applyThreading() {
	// Collect keys to process (avoid modifying map during iteration)
	type threadWork struct {
		key   [32]byte
		entry *TrackedEntry
	}
	work := make([]threadWork, 0, len(t.items))
	for _, key := range sortedLedgerKeys(t.items) {
		entry := t.items[key]
		if entry.Action == ActionInsert || entry.Action == ActionModify || entry.Action == ActionErase {
			work = append(work, threadWork{key, entry})
		}
	}

	// Check amendment state once for the entire threading pass.
	// Reference: rippled ApplyStateTable.cpp passes to.rules() to isThreadedType().
	fixPreviousTxnID := t.effectiveRules().Enabled(amendment.FeatureFixPreviousTxnID)

	for _, w := range work {
		entryType, err := state.DecodeType(w.entry.Current)
		if w.entry.Current == nil && w.entry.Original != nil {
			entryType, err = state.DecodeType(w.entry.Original)
		}
		if err != nil {
			continue
		}

		switch w.entry.Action {
		case ActionInsert:
			// Thread the created entry itself (set PreviousTxnID/PreviousTxnLgrSeq)
			if isThreadedType(entryType, fixPreviousTxnID) {
				_, _, newData, changed := t.images.threadItem(w.entry.Current, t.txHash, t.txSeq)
				if changed {
					w.entry.Current = newData
				}
			}

			// Thread owner accounts
			t.threadOwners(w.key, w.entry.Current, entryType)

		case ActionModify:
			// Skip threading when the apply code wrote back the same bytes
			// (no-op Update). Mirrors rippled ApplyStateTable.cpp:156-157,
			// which skips ModifiedNode emission entirely when
			// *curNode == *origNode. Without this gate, threading mutates
			// entry.Current with PreviousTxnID/PreviousTxnLgrSeq and the
			// bytes.Equal(Original, Current) skip in the meta loop fails,
			// producing a ghost ModifiedNode.
			if bytes.Equal(w.entry.Original, w.entry.Current) {
				continue
			}
			// Thread the modified entry itself
			if isThreadedType(entryType, fixPreviousTxnID) {
				oldPrev, oldPrevSeq, newData, changed := t.images.threadItem(w.entry.Current, t.txHash, t.txSeq)
				// Capture Current's pre-thread PreviousTxn for the node-level
				// metadata field (mirrors rippled threadItem reading curNode).
				w.entry.hasThreadPrev = true
				w.entry.threadPrevTxnID = oldPrev
				w.entry.threadPrevTxnLgrSq = oldPrevSeq
				if changed {
					w.entry.Current = newData
				}
			}

		case ActionErase:
			// Ownership is defined by the entry before any in-transaction mutations.
			data := w.entry.Original
			if data == nil {
				data = w.entry.Current
			}
			t.threadOwners(w.key, data, entryType)
		}
	}
}

// threadOwners updates PreviousTxnID/PreviousTxnLgrSeq on owner accounts.
// sourceKey is the ledger key of the created/deleted child whose owners are
// being threaded — it decides the order-dependent FinalFields-vs-bare outcome
// described below.
//
// Owner SLEs the tx didn't otherwise mutate go into threadOnlyOwners
// (NOT promoted to ActionModify), mirroring rippled's mods table at
// ApplyStateTable.cpp:584-633 — the emitted AffectedNode is bare
// (no FinalFields / PreviousFields).
func (t *ApplyStateTable) threadOwners(sourceKey [32]byte, data []byte, entryType entry.Type) {
	if data == nil {
		return
	}

	owners := t.images.ownerAccounts(data, entryType)
	for _, ownerID := range owners {
		ownerKey := keylet.Account(ownerID)

		// Check if already tracked
		if entry, exists := t.items[ownerKey.Key]; exists {
			if entry.Action == ActionErase {
				continue // Don't thread deleted accounts
			}
			// Non-cache entry: thread fields flow into its own
			// FinalFields/NewFields (rippled ApplyStateTable.cpp:614-615).
			if entry.Action != ActionCache {
				// A no-op ActionModify owner (Original == Current, e.g. a
				// payment destination force-marked by view().update(sleDst)
				// whose own fields never changed) is emitted as FinalFields or
				// bare depending on rippled's std::map key ordering in the apply
				// loop. rippled processes items_ in ascending key order: the skip
				// of an unchanged modify (`*curNode == *origNode`,
				// ApplyStateTable.cpp:156-157) and the threadOwners of a
				// created/deleted child (line 168/241) both fire at their own
				// key. If the child's key sorts before the owner's, the child
				// threads the owner's in-items SLE first, so the owner is no
				// longer a no-op when reached → emitted with FinalFields. If the
				// owner's key sorts first, it is skipped while still a no-op, and
				// the child later threads it via getForMod into the metadata as a
				// bare node (threadItem alone). Replicate that ordering here: only
				// thread into the owner's own FinalFields when sourceKey sorts
				// before ownerKey; otherwise leave the no-op modify untouched (the
				// meta loop's bytes.Equal skip drops it) and route the owner to
				// threadOnlyOwners for a bare node.
				if bytes.Equal(entry.Original, entry.Current) &&
					bytes.Compare(sourceKey[:], ownerKey.Key[:]) > 0 {
					oldPrev, oldPrevSeq, newData, changed := t.images.threadItem(entry.Current, t.txHash, t.txSeq)
					if !changed {
						continue
					}
					ownerType, err := state.DecodeType(entry.Current)
					if err != nil {
						continue
					}
					t.threadOnlyOwners[ownerKey.Key] = &ThreadedOwner{
						EntryType:            ownerType,
						OldPreviousTxnID:     oldPrev,
						OldPreviousTxnLgrSeq: oldPrevSeq,
						Updated:              newData,
					}
					continue
				}
				_, _, newData, changed := t.images.threadItem(entry.Current, t.txHash, t.txSeq)
				if changed {
					entry.Current = newData
				}
				continue
			}

			// ActionCache: route into threadOnlyOwners (bare AffectedNode)
			// rather than promoting to ActionModify.
			oldPrev, oldPrevSeq, newData, changed := t.images.threadItem(entry.Current, t.txHash, t.txSeq)
			if !changed {
				continue
			}
			ownerType, err := state.DecodeType(entry.Current)
			if err != nil {
				continue
			}
			t.threadOnlyOwners[ownerKey.Key] = &ThreadedOwner{
				EntryType:            ownerType,
				OldPreviousTxnID:     oldPrev,
				OldPreviousTxnLgrSeq: oldPrevSeq,
				Updated:              newData,
			}
		} else {
			// Owner not previously touched by this tx → straight into
			// threadOnlyOwners (rippled ApplyStateTable.cpp:621-632
			// getForMod fall-through adds to mods).
			ownerData, err := t.base.Read(ownerKey)
			if err != nil || ownerData == nil {
				t.record(err)
				continue // Owner doesn't exist, skip
			}
			oldPrev, oldPrevSeq, newData, changed := t.images.threadItem(ownerData, t.txHash, t.txSeq)
			if !changed {
				continue
			}
			ownerType, err := state.DecodeType(ownerData)
			if err != nil {
				continue
			}
			t.threadOnlyOwners[ownerKey.Key] = &ThreadedOwner{
				EntryType:            ownerType,
				OldPreviousTxnID:     oldPrev,
				OldPreviousTxnLgrSeq: oldPrevSeq,
				Updated:              newData,
			}
		}
	}
}

// TxExists delegates to the base view to check if a transaction exists.
// Reference: rippled ReadView::txExists()
func (t *ApplyStateTable) TxExists(txID [32]byte) (bool, error) {
	exists, err := t.base.TxExists(txID)
	return exists, t.record(err)
}

// Rules returns the amendment rules for this view.
func (t *ApplyStateTable) Rules() *amendment.Rules {
	return t.rules
}

// LedgerSeq returns the building ledger's sequence number.
// Reference: rippled ReadView::seq().
func (t *ApplyStateTable) LedgerSeq() uint32 {
	return t.txSeq
}

// DropsDestroyed returns the amount of XRP destroyed
func (t *ApplyStateTable) DropsDestroyed() drops.XRPAmount {
	return t.drops
}

// CollectEntries returns all modified ledger entries (Insert/Modify/Erase) for invariant checking.
// Must be called BEFORE Apply() — entries are still in the table at this point.
func (t *ApplyStateTable) CollectEntries() []invariants.InvariantEntry {
	var entries []invariants.InvariantEntry
	for _, key := range sortedLedgerKeys(t.items) {
		entry := t.items[key]
		if entry.Action == ActionCache {
			continue
		}
		var before, after, deleteFinal []byte
		switch entry.Action {
		case ActionInsert:
			before = nil
			after = entry.Current
		case ActionModify:
			before = entry.Original
			after = entry.Current
		case ActionErase:
			// Original holds the state when first read; Current holds state just before deletion.
			// Use Original as the canonical "before" state and retain Current as
			// InvariantEntry.DeleteFinal for checks that need the final image.
			before = entry.Original
			if before == nil {
				before = entry.Current // direct erase without prior read sets Current = Original
			}
			deleteFinal = bytes.Clone(entry.Current)
			after = nil
		}
		typeData := after
		if typeData == nil {
			typeData = before
		}
		entryType, _ := state.DecodeType(typeData)
		entries = append(entries, invariants.InvariantEntry{
			Key:         key,
			IsDelete:    entry.Action == ActionErase,
			Before:      before,
			After:       after,
			DeleteFinal: deleteFinal,
			EntryType:   entryType,
		})
	}
	return entries
}

// Size returns the number of entries that have been inserted, modified, or erased.
// This matches rippled's ApplyStateTable::size() which counts non-cache entries.
// Used for the oversizeMetaDataCap check (tecOVERSIZE when size > 5200).
// Reference: rippled/src/xrpld/ledger/detail/ApplyStateTable.cpp
func (t *ApplyStateTable) Size() int {
	count := 0
	for _, entry := range t.items {
		switch entry.Action {
		case ActionInsert, ActionModify, ActionErase:
			count++
		}
	}
	return count
}

// GetItems returns the tracked entries map for inspection.
// Used by the engine to collect deleted offers for tecOVERSIZE handling.
func (t *ApplyStateTable) GetItems() map[[32]byte]*TrackedEntry {
	return t.items
}

var errUnregisteredLedgerEntryType = errors.New("applystate: unregistered ledger entry type")

func metadataType(data []byte) (entry.Type, error) {
	entryType, err := state.DecodeType(data)
	if err != nil && len(data) >= 3 && data[0] == 0x11 {
		rawType := entry.Type(binary.BigEndian.Uint16(data[1:3]))
		return 0, fmt.Errorf("%w %q: %v", errUnregisteredLedgerEntryType, rawType, err)
	}
	return entryType, err
}

func metadataEntry(entryType entry.Type) (entry.Entry, error) {
	model := entry.New(entryType)
	if model == nil {
		return nil, fmt.Errorf("%w %q", errUnregisteredLedgerEntryType, entryType)
	}
	return model, nil
}

// buildCreatedNode creates metadata for a newly created entry
func (t *ApplyStateTable) buildCreatedNode(key [32]byte, data []byte) (tx.AffectedNode, error) {
	entryType, err := metadataType(data)
	if err != nil {
		return tx.AffectedNode{}, err
	}

	node := tx.AffectedNode{
		NodeType:        "CreatedNode",
		LedgerEntryType: entryType.String(),
		LedgerIndex:     protocol.UpperHex(key[:]),
		NewFields:       make(map[string]any),
	}

	created, err := t.images.decode(data, entryType)
	if err != nil {
		return node, err
	}
	created.EmitNewFields(node.NewFields)
	w := newNodeWriter(createdNodeHeader, entryType, len(data))
	w.ledgerIndex(key)
	if err := w.section(newFieldsHeader, entry.MetaNewFields, created, nil, false); err != nil {
		return node, err
	}
	node.Binary = w.finish()
	return node, nil
}

// modifiedNodePrevTxn returns the node-level PreviousTxnID/PreviousTxnLgrSeq
// for a ModifiedNode. The emitted value is the threaded SLE's PreviousTxnID as
// it existed BEFORE this tx threaded it (curNode's pre-thread value), omitted
// when that value is zero — rippled only emits a pointer when the SLE actually
// carried one (its threading gate is getFieldIndex(sfPreviousTxnID) != -1).
//
// For a normal in-place modify the original node carries the reliable pointer:
// the apply path peeks the SLE, so curNode and the original share it.
//
// For an erase+reinsert, and for a DirectoryNode, the curNode can be a FRESH
// SLE with no prior pointer even though the pre-tx object had one, so the
// original node is the WRONG source. An order-book directory page emptied and
// rebuilt in the same tx — an account replacing the only offer at a quality
// level removes it (page erased) then re-adds the new offer (page recreated from
// scratch by state.DirInsert) — serializes no PreviousTxnID, so rippled threads
// it to self with a zero prior pointer and emits none. There the captured
// pre-thread value of Current (zero for the rebuilt page) is correct; an
// in-place-modified page (e.g. an owner directory) keeps its pointer and still
// emits it. DirectoryNode is the only type with this erase→rebuild-flattened-to-
// modify case AND a serializer that preserves PreviousTxnID round-trip, so its
// Current is a faithful proxy for rippled's curNode field-presence gate. The
// other conditional-threading types (Amendments/FeeSettings/NegativeUNL/AMM) are
// only ever modified in place and several drop PreviousTxnID from Current, so
// they must source the pointer from the original node.
func (t *ApplyStateTable) modifiedNodePrevTxn(key [32]byte, entryType entry.Type, origEntry entry.Entry) ([32]byte, uint32, error) {
	if e, ok := t.items[key]; ok && (e.reinserted || entryType == entry.TypeDirectoryNode) {
		if !e.hasThreadPrev {
			return [32]byte{}, 0, nil
		}
		return e.threadPrevTxnID, e.threadPrevTxnLgrSq, nil
	}
	threaded, ok := origEntry.(threadedEntry)
	if !ok {
		return [32]byte{}, 0, nil
	}
	return previousTxn(threaded)
}

// buildModifiedNode creates metadata for a modified entry
func (t *ApplyStateTable) buildModifiedNode(key [32]byte, original, current []byte) (tx.AffectedNode, error) {
	entryType, err := metadataType(current)
	if err != nil {
		return tx.AffectedNode{}, err
	}

	node := tx.AffectedNode{
		NodeType:        "ModifiedNode",
		LedgerEntryType: entryType.String(),
		LedgerIndex:     protocol.UpperHex(key[:]),
		FinalFields:     make(map[string]any),
		PreviousFields:  make(map[string]any),
	}

	origEntry, err := t.images.decode(original, entryType)
	if err != nil {
		return node, err
	}
	currEntry, err := t.images.decode(current, entryType)
	if err != nil {
		return node, err
	}
	// PreviousTxnID/PreviousTxnLgrSeq are only emitted on ModifiedNode
	// when the entry is a threaded type. Rippled gates this at
	// STLedgerEntry::isThreadedType (libxrpl/protocol/STLedgerEntry.cpp:
	// 90-105) — DirectoryNode/Amendments/FeeSettings/NegativeUNL/AMM are
	// EXCLUDED from threading unless the fixPreviousTxnID amendment is
	// enabled. Without this gate, goxrpl emits an extra ~36 bytes per
	// dir-pagination modify (PreviousTxnID 32B + sfPreviousTxnLgrSeq 4B +
	// the two field markers); the tx-tree leaf bytes for that tx then
	// diverge from rippled byte-for-byte, transaction_hash diverges,
	// ledger_hash diverges, account_hash matches — exactly the iter7/8
	// stall pattern at vseq=7.
	// Default fixPreviousTxnID to false when rules is nil — this matches
	// rippled's pre-amendment behaviour (DirectoryNode is NOT threaded,
	// so its ModifiedNode meta gets no PreviousTxnID/PreviousTxnLgrSeq).
	// Production callers always set rules at NewApplyStateTable; tests
	// that build a bare table get the safe rippled-default classification.
	fixPreviousTxnID := false
	if t.rules != nil {
		fixPreviousTxnID = t.rules.Enabled(amendment.FeatureFixPreviousTxnID)
	}
	w := newNodeWriter(modifiedNodeHeader, entryType, len(original)+len(current))
	if isThreadedType(entryType, fixPreviousTxnID) {
		id, seq, err := t.modifiedNodePrevTxn(key, entryType, origEntry)
		if err != nil {
			return node, err
		}
		if id != ([32]byte{}) {
			w.previousTxn(id, seq)
			node.PreviousTxnID, node.PreviousTxnLgrSeq = protocol.UpperHex(id[:]), seq
		}
	}
	w.ledgerIndex(key)
	if err := w.section(previousFieldsHeader, entry.MetaPreviousFields, origEntry, currEntry, entry.AddsChangeOrigField(origEntry, currEntry)); err != nil {
		return node, err
	}
	if err := w.section(finalFieldsHeader, entry.MetaFinalFields, currEntry, nil, false); err != nil {
		return node, err
	}
	node.Binary = w.finish()
	currEntry.EmitPreviousFields(origEntry, node.PreviousFields)
	currEntry.EmitFinalFields(node.FinalFields)
	if len(node.PreviousFields) == 0 {
		node.EmitEmptyPreviousFields = setsAbsentChangeOrigField(origEntry, currEntry)
	}
	if len(node.PreviousFields) == 0 {
		node.PreviousFields = nil
	}
	if len(node.FinalFields) == 0 {
		node.FinalFields = nil
	}
	return node, nil
}

// setsAbsentChangeOrigField reports whether cur sets an sMD_ChangeOrig field
// that orig lacks. rippled records the original's not-present template slot
// in PreviousFields for such a field; it serializes to nothing, so the node
// carries an empty PreviousFields object. MetaAlways-only fields such as
// RootIndex are excluded because they lack sMD_ChangeOrig.
func setsAbsentChangeOrigField(orig, cur entry.Entry) bool {
	origFields := make(map[string]any)
	orig.EmitChangeOrigFields(origFields)
	curFields := make(map[string]any)
	cur.EmitChangeOrigFields(curFields)
	for name := range curFields {
		if _, ok := origFields[name]; !ok {
			return true
		}
	}
	return false
}

// buildDeletedNode creates metadata for a deleted entry
// original = state when first read, current = state just before deletion
func (t *ApplyStateTable) buildDeletedNode(key [32]byte, original, current []byte) (tx.AffectedNode, error) {
	// Use current for entry type (it's the state just before deletion)
	entryType, err := metadataType(current)
	if err != nil {
		return tx.AffectedNode{}, err
	}

	node := tx.AffectedNode{
		NodeType:        "DeletedNode",
		LedgerEntryType: entryType.String(),
		LedgerIndex:     protocol.UpperHex(key[:]),
		FinalFields:     make(map[string]any),
		PreviousFields:  make(map[string]any),
	}

	origEntry, err := t.images.decode(original, entryType)
	if err != nil {
		return node, err
	}
	currEntry, err := t.images.decode(current, entryType)
	if err != nil {
		return node, err
	}
	node.PreviousTxnID, node.PreviousTxnLgrSeq = origEntry.PreviousTxn()
	final, err := withPreviousTxnOf(currEntry, current, origEntry)
	if err != nil {
		return node, err
	}
	w := newNodeWriter(deletedNodeHeader, entryType, len(original)+len(current))
	w.ledgerIndex(key)
	if err := w.section(previousFieldsHeader, entry.MetaPreviousFields, origEntry, currEntry, entry.AddsChangeOrigField(origEntry, currEntry)); err != nil {
		return node, err
	}
	if err := w.section(finalFieldsHeader, entry.MetaDeletedFinalFields, final, nil, false); err != nil {
		return node, err
	}
	node.Binary = w.finish()
	currEntry.EmitDeletePreviousFields(origEntry, node.PreviousFields)
	currEntry.EmitDeleteFinalFields(node.FinalFields)
	restoreDeletedNodePrevTxn(node.FinalFields, node.PreviousTxnID, node.PreviousTxnLgrSeq)
	if len(node.PreviousFields) == 0 {
		node.EmitEmptyPreviousFields = setsAbsentChangeOrigField(origEntry, currEntry)
		node.PreviousFields = nil
	}
	if len(node.FinalFields) == 0 {
		node.FinalFields = nil
	}
	return node, nil
}

// restoreDeletedNodePrevTxn forces a DeletedNode's FinalFields to carry the
// entry's pre-tx PreviousTxnID/PreviousTxnLgrSeq (prevID/prevSeq, read from the
// pre-tx Original). rippled builds a deleted node's FinalFields from its
// in-memory SLE (curNode), which always retains the stored sfPreviousTxnID
// because it is never stripped on the delete path; both fields carry
// sMD_DeleteFinal, so they are emitted with the node's last-modified pointer.
//
// goXRPL's equivalent of curNode is the Current blob. Two cases leave Current
// without the correct pointer, both of which this restore corrects to the
// stored value from Original:
//   - An entry modified (threaded to the current tx) then erased within the
//     same tx (e.g. a resting offer partially then fully consumed during
//     crossing) holds the current tx as PreviousTxnID in Current — the correct
//     FinalFields value is the prior pointer.
//   - An entry whose serializer resets PreviousTxnID (e.g. NFTokenPage rebuilt
//     during a page merge before deletion) holds the required zero default in
//     Current, so the stored pointer must replace it.
//
// In both cases prevID/prevSeq come from the pre-tx Original, which equals the
// stored pointer rippled's curNode reports (an erased node is never re-threaded,
// so its stored pointer is its last-modified value). When prevID is empty the
// entry was never threaded (e.g. created and deleted), and nothing is stamped.
// withPreviousTxnOf returns cur, decoded from current, carrying orig's
// PreviousTxnID and PreviousTxnLgrSeq when orig has a PreviousTxnID; see
// restoreDeletedNodePrevTxn.
func withPreviousTxnOf(cur entry.Entry, current []byte, orig entry.Entry) (entry.Entry, error) {
	source, ok := orig.(threadedEntry)
	if !ok || !source.HasPreviousTxnID() {
		return cur, nil
	}
	id, err := source.GetPreviousTxnID()
	if err != nil {
		return nil, err
	}
	_, seq := orig.PreviousTxn()
	if target, ok := cur.(interface{ HasPreviousTxnLgrSeq() bool }); ok && target.HasPreviousTxnLgrSeq() {
		if curID, curSeq := cur.PreviousTxn(); curSeq == seq && curID == protocol.UpperHex(id[:]) {
			return cur, nil
		}
	}
	restored, err := metadataEntry(cur.Type())
	if err != nil {
		return nil, err
	}
	if err := restored.Decode(current); err != nil {
		return nil, err
	}
	target := restored.(threadedEntry)
	target.SetPreviousTxnIDValue(id)
	target.SetPreviousTxnLgrSeq(seq)
	return target, nil
}

func restoreDeletedNodePrevTxn(finalFields map[string]any, prevID string, prevSeq uint32) {
	if prevID == "" {
		return
	}
	finalFields["PreviousTxnID"] = prevID
	finalFields["PreviousTxnLgrSeq"] = prevSeq
}


// Note: isDefaultValue is defined in state.go
