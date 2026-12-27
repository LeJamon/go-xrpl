package adaptor

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
)

// hashProposalSuppression returns the suppression key for a proposal,
// computed over the proposal's structured fields:
//
//   - proposeHash (raw, fixed-size, no length prefix)
//   - previousLedger (raw, fixed-size)
//   - proposeSeq (big-endian uint32)
//   - closeTime as an XRPL NetClock count — seconds since the XRPL epoch
//     (2000-01-01 UTC), NOT Unix epoch. Derived from Proposal.CloseTime
//     via protocol.ToRippleTime, big-endian uint32.
//   - publicKey (VL length prefix + raw bytes)
//   - signature (VL length prefix + raw bytes)
//
// For the 33-byte compressed pubkey and 64–72-byte DER signature, the VL
// length prefix is always a single byte (<=192).
//
// The key must be computed over these structured fields, not over the raw
// wire envelope: two peers that hashed differently-framed envelopes for the
// same proposal would compute different keys, breaking suppression parity
// across mixed-implementation peer sets and desynchronizing reduce-relay
// slot feeding.
func hashProposalSuppressionChecked(p *consensus.Proposal) ([32]byte, error) {
	if p == nil {
		return [32]byte{}, errors.New("nil proposal")
	}
	// Preallocate enough for the fixed-size segments plus VL-encoded
	// pubkey and signature: one allocation, no resizing on the common path.
	buf := make([]byte, 0, 180)

	buf = append(buf, p.TxSet[:]...)
	buf = append(buf, p.PreviousLedger[:]...)
	buf = binary.BigEndian.AppendUint32(buf, p.Position)
	// closeTime as the XRPL NetClock count (seconds since 2000-01-01).
	closeTimeSec := protocol.ToRippleTime(p.CloseTime)
	buf = binary.BigEndian.AppendUint32(buf, closeTimeSec)
	// Hash the wire signing pubkey, NOT the master-derived NodeID: using
	// NodeID would break suppression-hash parity with other peers.
	var err error
	buf, err = appendVLPrefixChecked(buf, len(p.SigningPubKey))
	if err != nil {
		return [32]byte{}, fmt.Errorf("encode proposal signing pubkey length: %w", err)
	}
	buf = append(buf, p.SigningPubKey[:]...)
	buf, err = appendVLPrefixChecked(buf, len(p.Signature))
	if err != nil {
		return [32]byte{}, fmt.Errorf("encode proposal signature length: %w", err)
	}
	buf = append(buf, p.Signature...)

	return sha512half.Sum(buf), nil
}

// Preserve the inner STValidation bytes as received. Reserializing can change field order.
func hashValidationSuppression(serializedSTValidation []byte) [32]byte {
	return sha512half.Sum(protocol.HashPrefixValidation().Bytes(), serializedSTValidation)
}

// appendVLPrefix writes the XRPL variable-length length prefix: for
// lengths up to 192 a single byte equal to the length; for 193-12480 two
// bytes; for 12481-918744 three bytes. Proposal pubkeys (33 B) and
// signatures (64-72 B) always fit in the single-byte range — but keeping
// the full encoder ensures we can't silently desync if a future caller
// passes a larger slice.
func appendVLPrefixChecked(buf []byte, n int) ([]byte, error) {
	prefix, err := encodeVLPrefix(n)
	if err != nil {
		return nil, err
	}
	return append(buf, prefix...), nil
}

// messageSuppression tracks recently-seen proposal/validation message
// hashes so the reduce-relay slot feeds on duplicates only — i.e. only
// when the same message hash has already been observed from a different
// peer.
//
// Why duplicates-only: the reduce-relay selection machine needs
// multi-source signal to decide that a given validator's traffic is
// reaching us through redundant paths. Counting first-seen arrivals would
// make selection hit its threshold in ~N distinct messages rather than ~N
// duplicates, accelerating selection N-fold and producing squelches
// earlier and more aggressively than the rest of the network expects.
type messageSuppression struct {
	mu      sync.Mutex
	entries map[[32]byte]*suppressionEntry
	order   list.List
	ttl     time.Duration
	maxSize int
	now     func() time.Time
}

const (
	transactionProcessInterval = 10 * time.Second
	transactionRelayInterval   = 30 * time.Second
)

type transactionSuppression struct {
	mu      sync.Mutex
	entries map[[32]byte]*transactionSuppressionEntry
	order   list.List
	ttl     time.Duration
	maxSize int
	now     func() time.Time

	// Processing cache churn must never shorten the relay interval.
	relayed    map[[32]byte]time.Time
	relayOrder [][32]byte
}

const (
	legacySignatureSlot = iota
	cleanupSignatureSlot
	signatureSlotCount
	signatureContextCount = 1 << signatureSlotCount
)

type transactionSuppressionEntry struct {
	processedAt  [signatureContextCount]time.Time
	touchedAt    time.Time
	bad          bool
	badSignature [signatureSlotCount]bool
	peers        map[uint64]struct{}
	order        *list.Element
}

func newTransactionSuppression(ttl time.Duration, maxSize int) *transactionSuppression {
	if maxSize < 1 {
		maxSize = 1
	}
	return &transactionSuppression{
		entries: make(map[[32]byte]*transactionSuppressionEntry),
		relayed: make(map[[32]byte]time.Time),
		ttl:     ttl,
		maxSize: maxSize,
		now:     time.Now,
	}
}

// Role signatures use separate suppression contexts across prefix changes.
func (s *transactionSuppression) claimWithSignatureContexts(
	hash [32]byte,
	peerID uint64,
	roleBearing bool,
	validatedRules, openRules *amendment.Rules,
	validatedAdmission bool,
) (shouldProcess, bad bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry := s.entryLocked(hash, peerID, now)
	if !roleBearing {
		return s.claimContextLocked(entry, now, 0, entry.bad)
	}
	if entry.bad {
		return s.claimContextLocked(entry, now, 0, true)
	}

	contextMask := 1 << signatureSlotForRules(openRules)
	if validatedAdmission {
		contextMask |= 1 << signatureSlotForRules(validatedRules)
	}
	badSignature := false
	for slot, bit := range []int{1, 2} {
		if contextMask&bit != 0 && entry.badSignature[slot] {
			badSignature = true
			break
		}
	}
	shouldProcess, bad = s.claimContextLocked(entry, now, contextMask, badSignature)
	if !shouldProcess {
		// Legacy role failures do not carry the public BAD charge.
		bad = contextMask&(1<<cleanupSignatureSlot) != 0 && entry.badSignature[cleanupSignatureSlot]
	}
	return shouldProcess, bad
}

func signatureCleanupEra(rules *amendment.Rules) bool {
	return rules != nil && rules.FixCleanup3_4_0Enabled()
}

func signatureSlotForRules(rules *amendment.Rules) int {
	if signatureCleanupEra(rules) {
		return cleanupSignatureSlot
	}
	return legacySignatureSlot
}

func (s *transactionSuppression) entryLocked(hash [32]byte, peerID uint64, now time.Time) *transactionSuppressionEntry {
	if entry, ok := s.entries[hash]; ok {
		addTransactionPeer(entry, peerID)
		entry.touchedAt = now
		s.order.MoveToBack(entry.order)
		return entry
	}
	s.evictExpiredLocked(now)
	entry := &transactionSuppressionEntry{
		touchedAt: now,
	}
	addTransactionPeer(entry, peerID)
	entry.order = s.order.PushBack(hash)
	s.entries[hash] = entry
	for len(s.entries) > s.maxSize {
		s.removeOldestLocked()
	}
	return entry
}

func (s *transactionSuppression) claimContextLocked(
	entry *transactionSuppressionEntry,
	now time.Time,
	contextMask int,
	bad bool,
) (shouldProcess, knownBad bool) {
	if now.Sub(entry.processedAt[contextMask]) < transactionProcessInterval {
		return false, bad
	}
	entry.processedAt[contextMask] = now
	return true, bad
}

func addTransactionPeer(entry *transactionSuppressionEntry, peerID uint64) {
	if peerID == 0 {
		return
	}
	if entry.peers == nil {
		entry.peers = make(map[uint64]struct{})
	}
	entry.peers[peerID] = struct{}{}
}

// shouldRelay claims the relay of hash once per interval and hands over its known holders.
func (s *transactionSuppression) shouldRelay(hash [32]byte, origin uint64) (map[uint64]struct{}, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry := s.entryLocked(hash, origin, now)
	for len(s.relayOrder) > 0 {
		oldest := s.relayOrder[0]
		if now.Sub(s.relayed[oldest]) < transactionRelayInterval {
			break
		}
		delete(s.relayed, oldest)
		s.relayOrder = s.relayOrder[1:]
	}
	if _, recent := s.relayed[hash]; recent {
		return nil, false
	}
	s.relayed[hash] = now
	s.relayOrder = append(s.relayOrder, hash)
	peers := entry.peers
	entry.peers = nil
	return peers, true
}

func (s *transactionSuppression) markBad(hash [32]byte) {
	s.mu.Lock()
	now := s.now()
	entry := s.entryLocked(hash, 0, now)
	entry.bad = true
	entry.processedAt[0] = now
	s.mu.Unlock()
}

func (r *TransactionRelay) TransactionKnownBad(hash [32]byte) bool {
	s := r.txSeen
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entryLocked(hash, 0, s.now()).bad
}

func (r *TransactionRelay) MarkTransactionBad(hash [32]byte) {
	s := r.txSeen
	s.mu.Lock()
	defer s.mu.Unlock()
	// A local submission does not start the peer processing interval.
	s.entryLocked(hash, 0, s.now()).bad = true
}

// markBadSignature records a signature failure in the namespace that produced
// it. It does not set the shared BAD verdict used by ordinary transactions.
func (s *transactionSuppression) markBadSignature(hash [32]byte, rules *amendment.Rules) {
	s.mu.Lock()
	if entry := s.entries[hash]; entry != nil {
		entry.badSignature[signatureSlotForRules(rules)] = true
	}
	s.mu.Unlock()
}

func (s *transactionSuppression) evictExpiredLocked(now time.Time) {
	for oldest := s.order.Front(); oldest != nil; oldest = s.order.Front() {
		hash := oldest.Value.([32]byte)
		entry := s.entries[hash]
		if entry != nil && now.Sub(entry.touchedAt) < s.ttl {
			return
		}
		s.removeOldestLocked()
	}
}

func (s *transactionSuppression) removeOldestLocked() {
	oldest := s.order.Front()
	if oldest == nil {
		return
	}
	hash := oldest.Value.([32]byte)
	delete(s.entries, hash)
	s.order.Remove(oldest)
}

type suppressionEntry struct {
	seenAt    time.Time
	peers     map[uint64]struct{}
	order     *list.Element
	bad       bool
	hasSigner bool
	signer    [33]byte
}

func newMessageSuppression(ttl time.Duration, maxSize int) *messageSuppression {
	if maxSize < 1 {
		maxSize = 1
	}
	return &messageSuppression{
		entries: make(map[[32]byte]*suppressionEntry),
		ttl:     ttl,
		maxSize: maxSize,
		now:     time.Now,
	}
}

// observe records that a message with the given hash was received.
// Returns (firstSeen, lastSeenAt):
//   - firstSeen=true, lastSeenAt=zero: never observed before (or TTL expired).
//   - firstSeen=false, lastSeenAt=prior observation time: a duplicate
//     within the TTL window; caller uses lastSeenAt to gate
//     reduce-relay slot feeding on the IDLED window.
//
// The stored time is always refreshed to now on every observe so a
// steady stream of duplicates stays live in the cache.
func (s *messageSuppression) observe(hash [32]byte) (firstSeen bool, lastSeenAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, firstSeen, lastSeenAt = s.touchLocked(hash, s.now())
	return firstSeen, lastSeenAt
}

// touchIfPresent refreshes a live entry without admitting an unknown hash.
func (s *messageSuppression) touchIfPresent(hash [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.entries[hash]
	if !ok {
		return false
	}
	now := s.now()
	if s.expired(entry, now) {
		s.removeLocked(hash)
		return false
	}
	_, _, _ = s.touchLocked(hash, now)
	return true
}

// observeValidation records a validation hash before the payload is parsed.
// A BAD verdict is retained with the bounded entry so later copies can be
// rejected as invalid data without parsing the same malformed payload again.
// The signer is cached separately after a successful parse and is returned for
// duplicate relay-slot accounting.
func (s *messageSuppression) observeValidation(hash [32]byte) (
	firstSeen, bad bool,
	signer [33]byte,
	hasSigner bool,
) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, firstSeen, _ := s.touchLocked(hash, s.now())
	if entry.bad {
		bad = true
	}
	if entry.hasSigner {
		signer = entry.signer
		hasSigner = true
	}
	return firstSeen, bad, signer, hasSigner
}

// recordValidationSigner caches the wire signing key extracted by the normal
// STValidation parser. This avoids a second structural decode on duplicates.
func (s *messageSuppression) recordValidationSigner(hash [32]byte, signer []byte) {
	if len(signer) != 33 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[hash]
	if !ok {
		return
	}
	if now := s.now(); s.expired(entry, now) {
		s.removeLocked(hash)
		return
	}
	copy(entry.signer[:], signer)
	entry.hasSigner = true
}

// markValidationBad records a confirmed malformed or cryptographically
// invalid validation. It deliberately does not create an entry if admission
// has already evicted or released the hash.
func (s *messageSuppression) markValidationBad(hash [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[hash]
	if !ok {
		return
	}
	now := s.now()
	if s.expired(entry, now) {
		s.removeLocked(hash)
		return
	}
	entry.bad = true
	entry.seenAt = now
	s.order.MoveToBack(entry.order)
}

func (s *messageSuppression) allowRetry(hash [32]byte) {
	s.mu.Lock()
	s.removeLocked(hash)
	s.mu.Unlock()
}

// recordPeer marks peerID as a peer known to already have the message
// identified by hash. Returns true if the peer was newly added to the
// per-hash set. Always refreshes the hash's last-seen time so a steady
// stream of activity keeps the entry live.
//
// Caller-side semantics:
//   - On inbound observe (peer just delivered the hash) — record the
//     sender so we know they have it.
//   - On outbound broadcast (we just sent the hash to the peer) —
//     record the recipient so we don't re-send and so a back-relay
//     is attributable.
func (s *messageSuppression) recordPeer(hash [32]byte, peerID uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, _, _ := s.touchLocked(hash, s.now())
	if entry.peers == nil {
		entry.peers = make(map[uint64]struct{})
	}
	if _, present := entry.peers[peerID]; present {
		return false
	}
	entry.peers[peerID] = struct{}{}
	return true
}

// peerHasHash reports whether peerID is known to already have the
// message identified by hash. Used by broadcast paths to skip peers
// that would receive a redundant frame.
func (s *messageSuppression) peerHasHash(hash [32]byte, peerID uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[hash]
	if !ok {
		return false
	}
	if s.expired(entry, s.now()) {
		s.removeLocked(hash)
		return false
	}
	_, present := entry.peers[peerID]
	return present
}

func (s *messageSuppression) touchLocked(hash [32]byte, now time.Time) (*suppressionEntry, bool, time.Time) {
	if entry, ok := s.entries[hash]; ok {
		if !s.expired(entry, now) {
			lastSeenAt := entry.seenAt
			entry.seenAt = now
			s.order.MoveToBack(entry.order)
			return entry, false, lastSeenAt
		}
		s.removeLocked(hash)
	}

	s.expireLocked(now)
	for len(s.entries) >= s.maxSize {
		oldest := s.order.Front()
		if oldest == nil {
			break
		}
		s.removeLocked(oldest.Value.([32]byte))
	}

	entry := &suppressionEntry{seenAt: now}
	entry.order = s.order.PushBack(hash)
	s.entries[hash] = entry
	return entry, true, time.Time{}
}

func (s *messageSuppression) expireLocked(now time.Time) {
	for oldest := s.order.Front(); oldest != nil; oldest = s.order.Front() {
		hash := oldest.Value.([32]byte)
		entry := s.entries[hash]
		if entry != nil && !s.expired(entry, now) {
			return
		}
		s.removeLocked(hash)
	}
}

func (s *messageSuppression) expired(entry *suppressionEntry, now time.Time) bool {
	return now.Sub(entry.seenAt) >= s.ttl
}

func (s *messageSuppression) removeLocked(hash [32]byte) {
	entry, ok := s.entries[hash]
	if !ok {
		return
	}
	s.order.Remove(entry.order)
	delete(s.entries, hash)
}
