package manifest

import (
	"log/slog"
	"sort"
	"sync"
	"time"
)

// Disposition reports the outcome of ApplyManifest.
type Disposition int

const (
	// Accepted: the manifest is new, passed verification, and has been
	// stored. Callers should relay accepted manifests to other peers.
	Accepted Disposition = iota

	// Stale: the manifest's sequence is not strictly greater than the
	// cached one for this master key. Not an error — a peer that hasn't
	// seen our latest will re-gossip older versions.
	Stale

	// Invalid: signature check failed (master sig, or ephemeral sig on
	// a non-revoked manifest). Charge the sender.
	Invalid

	// BadMasterKey: the incoming manifest's master key is already
	// recorded as another manifest's ephemeral key — a key-reuse
	// contradiction. Rejecting prevents an ambiguous inverse lookup.
	BadMasterKey

	// BadEphemeralKey: the incoming manifest's ephemeral key is already
	// known as either an ephemeral or master key in this cache.
	BadEphemeralKey

	// UntrustedCapacity: the incoming manifest belongs to a brand-new
	// untrusted master and the cache's untrusted capacity is full.
	UntrustedCapacity

	// AcceptedProbation: the manifest is valid and stored, but its master key
	// has not signed a recent validation. Probation entries are never relayed
	// or included in a peer's manifest snapshot.
	AcceptedProbation

	// UntrustedThrottled: a valid update for a live untrusted key was stored,
	// but relay is deferred until the update interval has elapsed and the key
	// signs another validation.
	UntrustedThrottled
)

const (
	DefaultMaxUntrustedCount = 300

	DefaultMaxTrustedCount = 300

	DefaultProbationMultiplier        = 4
	DefaultRecentValidatorsMultiplier = 10
)

const (
	untrustedUpdateMinInterval = time.Minute
	livenessWindow             = time.Hour
	untrustedSweepMinInterval  = 10 * time.Second
)

// UntrustedTier identifies the serving and relay state of a cached manifest
// received through the capped peer-gossip path.
type UntrustedTier uint8

const (
	Probation UntrustedTier = iota
	Live
)

// ManifestRateLimitCapPolicy controls whether ApplyManifest enforces the
// untrusted-master capacity. Capped is intended for untrusted peer gossip;
// configured, persisted, and already-listed manifests use Uncapped.
type ManifestRateLimitCapPolicy uint8

const (
	Capped ManifestRateLimitCapPolicy = iota
	Uncapped
)

// String returns a debug-friendly label for the disposition.
func (d Disposition) String() string {
	switch d {
	case Accepted:
		return "accepted"
	case Stale:
		return "stale"
	case Invalid:
		return "invalid"
	case BadMasterKey:
		return "bad_master_key"
	case BadEphemeralKey:
		return "bad_ephemeral_key"
	case UntrustedCapacity:
		return "untrusted_capacity"
	case AcceptedProbation:
		return "accepted_probation"
	case UntrustedThrottled:
		return "untrusted_throttled"
	default:
		return "unknown"
	}
}

// Cache stores the latest verified manifest per master key and maintains
// the inverse ephemeral→master lookup so consensus can translate a
// validation's signing key back to a UNL master key.
//
// Safe for concurrent use. Two locks separate the hot read path from
// the slow Apply signature-verification path: `mu` guards the maps,
// `applyMu` serializes ApplyManifest writers around the verify step
// so concurrent Applies cannot both pass the Stale gate and race a
// write while leaving RLock-only lookups unblocked.
type Cache struct {
	mu sync.RWMutex

	// applyMu serializes ApplyManifest's verify-then-mutate sequence
	// without holding c.mu across the secp256k1/ed25519 verify.
	applyMu sync.Mutex

	// byMaster maps master public key → the latest accepted manifest.
	// Entries persist across revocations: a revoked manifest is kept so
	// lookups see Revoked==true and can refuse to treat the master as
	// trusted.
	byMaster map[[33]byte]Manifest

	// untrustedMasters contains masters first accepted through a Capped
	// application. Membership is independent of byMaster: promotion and
	// uncapped updates free a slot without evicting the cached manifest.
	untrustedMasters map[[33]byte]struct{}

	// untrustedStates carries relay and serving state for each capped master.
	// The membership map above remains separate so existing capacity and metric
	// callers can continue to count all capped entries.
	untrustedStates map[[33]byte]untrustedState
	probationOrder  [][33]byte
	liveUntrusted   int
	lastSweep       time.Time

	// recentValidators remembers valid validation signers whose manifests have
	// not arrived yet. It is bounded to prevent an unknown-key flood from
	// growing this cache without limit.
	recentValidators map[[33]byte]time.Time
	recentOrder      [][33]byte

	// maxUntrustedCount is immutable for the lifetime of the cache.
	maxUntrustedCount int

	// signingToMaster maps ephemeral signing key → master key. Cleared
	// when the master rotates (old ephemeral removed) or revokes
	// (entry removed so lookups no longer resolve).
	signingToMaster map[[33]byte][33]byte

	// seq advances on every accepted manifest — both a first-insert for
	// a newly-seen master key and a replacement with a higher-sequence
	// manifest. Downstream emitters use it to invalidate encoded frames.
	seq   uint64
	clock func() time.Time

	eventMu        sync.Mutex
	subscribers    map[uint64]func(*Manifest)
	nextSubscriber uint64
	events         []acceptedEvent
	dispatching    bool
}

type untrustedState struct {
	tier         UntrustedTier
	lastAccepted time.Time
	lastUse      time.Time
	lastPlaced   time.Time
	relayPending bool
}

type acceptedEvent struct {
	manifest    *Manifest
	subscribers []uint64
}

// NewCache returns an empty Cache. The optional argument is retained for
// compatibility with callers that use the persistence-foundation constructor;
// omission selects DefaultMaxUntrustedCount.
func NewCache(maxUntrusted ...int) *Cache {
	capacity := DefaultMaxUntrustedCount
	if len(maxUntrusted) > 0 {
		capacity = maxUntrusted[0]
		if capacity < 0 {
			capacity = 0
		}
	}
	return &Cache{
		byMaster:          make(map[[33]byte]Manifest),
		untrustedMasters:  make(map[[33]byte]struct{}),
		untrustedStates:   make(map[[33]byte]untrustedState),
		maxUntrustedCount: capacity,
		signingToMaster:   make(map[[33]byte][33]byte),
		recentValidators:  make(map[[33]byte]time.Time),
		subscribers:       make(map[uint64]func(*Manifest)),
		clock:             time.Now,
	}
}

// ApplyManifest ingests a parsed manifest, verifies it, and — if the
// checks pass — stores it atomically. Returns the disposition so the
// caller can decide whether to relay (Accepted) or charge the sender
// (Invalid / BadMasterKey / BadEphemeralKey). Stale and UntrustedCapacity are
// no-ops. A call without a policy defaults to Capped so callers cannot
// accidentally bypass the untrusted-manifest admission bound; trusted list
// loading passes Uncapped explicitly.
func (c *Cache) ApplyManifest(m *Manifest, policies ...ManifestRateLimitCapPolicy) Disposition {
	if m == nil {
		return Invalid
	}
	policy := Capped
	if len(policies) > 0 {
		policy = policies[0]
	}
	capped := policy != Uncapped

	c.applyMu.Lock()
	now := c.clock()

	// Check capacity using the parsed master key before deserializing or
	// verifying a brand-new capped manifest. The write-locked path repeats this
	// check because another writer may have filled the final slot in between.
	c.mu.Lock()
	_, existing := c.byMaster[m.masterKey]
	probationFull := len(c.probationOrder) >= c.maxProbationCount()
	c.mu.Unlock()
	if capped && !existing && probationFull && !c.recentlyValidated(m.signingKey, now) {
		c.applyMu.Unlock()
		return UntrustedCapacity
	}

	owned, err := Deserialize(m.serialized)
	if err != nil {
		c.applyMu.Unlock()
		return Invalid
	}

	c.mu.RLock()
	if existing, ok := c.byMaster[owned.masterKey]; ok && owned.sequence <= existing.sequence {
		c.mu.RUnlock()
		c.applyMu.Unlock()
		return Stale
	}
	c.mu.RUnlock()

	// Verify outside any map lock — GetMasterKey / GetSigningKey
	// lookups proceed unblocked through the (potentially) expensive
	// secp256k1 verify.
	if err := owned.Verify(); err != nil {
		c.applyMu.Unlock()
		return Invalid
	}

	disp := c.applyLocked(owned, capped, now)
	drain := false
	if disp == Accepted || disp == AcceptedProbation || disp == UntrustedThrottled {
		drain = c.enqueueAccepted(owned)
	}
	c.applyMu.Unlock()
	if drain {
		c.drainAccepted()
	}
	return disp
}

func (c *Cache) applyLocked(m *Manifest, capped bool, now time.Time) Disposition {
	c.mu.Lock()
	defer c.mu.Unlock()

	if capped {
		if _, ok := c.byMaster[m.masterKey]; !ok && len(c.probationOrder) >= c.maxProbationCount() &&
			!c.recentlyValidatedLocked(m.signingKey, now) {
			return UntrustedCapacity
		}
	}
	// Re-check Stale under the write lock against any direct map
	// writer that bypassed applyMu.
	if existing, ok := c.byMaster[m.masterKey]; ok && m.sequence <= existing.sequence {
		return Stale
	}

	// The manifest's master key must not already be recorded as
	// another manifest's ephemeral key — otherwise a subsequent
	// GetMasterKey(m.masterKey) would be ambiguous.
	if _, ok := c.signingToMaster[m.masterKey]; ok {
		return BadMasterKey
	}

	if !m.Revoked() {
		if _, ok := c.signingToMaster[m.signingKey]; ok {
			return BadEphemeralKey
		}
		if _, ok := c.byMaster[m.signingKey]; ok {
			return BadEphemeralKey
		}
	}

	// Drop the previous ephemeral mapping (if any) before installing
	// the new one; otherwise a validation signed with the OLD
	// ephemeral would still resolve to the master after rotation.
	prev, isUpdate := c.byMaster[m.masterKey]
	validatedRecently := false
	if !isUpdate && capped && !m.Revoked() {
		validatedRecently = c.recentlyValidatedLocked(m.signingKey, now)
		if validatedRecently {
			// Rippled sweeps only while admitting a brand-new capped key
			// with recent validation evidence. Existing updates do not
			// mutate live/probation liveness state.
			c.sweepLiveLocked(now)
		}
	}
	if isUpdate && !prev.Revoked() {
		delete(c.signingToMaster, prev.signingKey)
	}

	c.byMaster[m.masterKey] = *cloneManifest(m)
	if !m.Revoked() {
		c.signingToMaster[m.signingKey] = m.masterKey
	}

	state, tracked := c.untrustedStates[m.masterKey]
	if !isUpdate && capped {
		state = untrustedState{tier: Probation, lastAccepted: now, lastUse: now, lastPlaced: now}
		if validatedRecently && c.liveUntrusted < c.maxUntrustedCount {
			state.tier = Live
			c.liveUntrusted++
		} else {
			c.probationOrder = append(c.probationOrder, m.masterKey)
		}
		c.untrustedStates[m.masterKey] = state
		c.untrustedMasters[m.masterKey] = struct{}{}
		c.trimProbationLocked()
		tracked = true
	} else if isUpdate && capped && tracked {
		throttle := !m.Revoked() && now.Sub(state.lastAccepted) < untrustedUpdateMinInterval
		if state.tier == Live {
			if throttle {
				state.relayPending = true
				c.untrustedStates[m.masterKey] = state
				c.seq++
				return UntrustedThrottled
			}
			state.lastAccepted = now
			state.relayPending = false
			c.untrustedStates[m.masterKey] = state
			c.seq++
			return Accepted
		}
		if !throttle {
			state.lastAccepted = now
		}
		c.untrustedStates[m.masterKey] = state
		if throttle {
			return UntrustedThrottled
		}
		return AcceptedProbation
	} else if isUpdate && !capped && tracked {
		c.removeUntrustedLocked(m.masterKey)
	} else if isUpdate && !capped {
		delete(c.untrustedStates, m.masterKey)
		delete(c.untrustedMasters, m.masterKey)
	}
	if !isUpdate && capped && tracked && state.tier == Probation {
		return AcceptedProbation
	}
	// Probation manifests are retained for admission but are not part of the
	// relay snapshot, so they do not advance the relay sequence until they are
	// promoted by a signature-valid validation.
	c.seq++
	return Accepted
}

// PromoteToTrusted removes masterKey from the untrusted capacity accounting.
// It does not alter or evict the cached manifest and is idempotent; a later
// de-listing never re-adds the key automatically.
func (c *Cache) PromoteToTrusted(masterKey [33]byte) {
	c.mu.Lock()
	if _, ok := c.untrustedStates[masterKey]; ok {
		c.removeUntrustedLocked(masterKey)
		c.seq++
	}
	c.mu.Unlock()
}

func (c *Cache) MaxUntrustedCount() int {
	if c == nil {
		return 0
	}
	return c.maxUntrustedCount
}

func (c *Cache) UntrustedCount() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.untrustedMasters)
}

// LiveUntrustedCount reports the number of unlisted keys eligible for relay
// and serving to connecting peers.
func (c *Cache) LiveUntrustedCount() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.liveUntrusted
}

// ProbationCount reports the number of unlisted keys held locally but not yet
// eligible for relay or peer snapshots.
func (c *Cache) ProbationCount() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.probationOrder)
}

func (c *Cache) IsUntrusted(masterKey [33]byte) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.untrustedMasters[masterKey]
	return ok
}

// UntrustedTier returns the tier for a capped master key. The second return
// is false for trusted/listed or unknown masters.
func (c *Cache) UntrustedTier(masterKey [33]byte) (UntrustedTier, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	state, ok := c.untrustedStates[masterKey]
	if !ok {
		return 0, false
	}
	return state.tier, true
}

// RelayEligible reports whether a cached manifest may be relayed or included
// in a peer's manifest snapshot. Probation entries are intentionally withheld.
func (c *Cache) RelayEligible(masterKey [33]byte) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	state, ok := c.untrustedStates[masterKey]
	return !ok || state.tier == Live
}

func (c *Cache) maxProbationCount() int {
	return c.maxUntrustedCount * DefaultProbationMultiplier
}

func (c *Cache) maxRecentValidators() int {
	return c.maxUntrustedCount * DefaultRecentValidatorsMultiplier
}

func (c *Cache) recentlyValidated(signingKey [33]byte, now time.Time) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.recentlyValidatedLocked(signingKey, now)
}

func (c *Cache) recentlyValidatedLocked(signingKey [33]byte, now time.Time) bool {
	if signingKey == ([33]byte{}) {
		return false
	}
	when, ok := c.recentValidators[signingKey]
	return ok && now.Sub(when) < livenessWindow
}

func (c *Cache) noteUnknownSignerLocked(signingKey [33]byte, now time.Time) {
	if signingKey == ([33]byte{}) {
		return
	}
	if c.maxRecentValidators() <= 0 {
		return
	}
	if _, ok := c.recentValidators[signingKey]; ok {
		c.recentValidators[signingKey] = now
		for i, key := range c.recentOrder {
			if key == signingKey {
				c.recentOrder = append(c.recentOrder[:i], c.recentOrder[i+1:]...)
				break
			}
		}
		c.recentOrder = append(c.recentOrder, signingKey)
		return
	}
	if len(c.recentOrder) >= c.maxRecentValidators() && len(c.recentOrder) > 0 {
		oldest := c.recentOrder[0]
		delete(c.recentValidators, oldest)
		c.recentOrder = c.recentOrder[1:]
	}
	c.recentValidators[signingKey] = now
	c.recentOrder = append(c.recentOrder, signingKey)
}

func (c *Cache) removeUntrustedLocked(masterKey [33]byte) {
	state, ok := c.untrustedStates[masterKey]
	if !ok {
		delete(c.untrustedMasters, masterKey)
		return
	}
	if state.tier == Live {
		if c.liveUntrusted > 0 {
			c.liveUntrusted--
		}
	} else {
		c.removeProbationLocked(masterKey)
	}
	delete(c.untrustedStates, masterKey)
	delete(c.untrustedMasters, masterKey)
}

func (c *Cache) removeProbationLocked(masterKey [33]byte) bool {
	for i, key := range c.probationOrder {
		if key != masterKey {
			continue
		}
		c.probationOrder = append(c.probationOrder[:i], c.probationOrder[i+1:]...)
		return true
	}
	return false
}

func (c *Cache) trimProbationLocked() {
	for len(c.probationOrder) > c.maxProbationCount() {
		masterKey := c.probationOrder[0]
		c.probationOrder = c.probationOrder[1:]
		delete(c.untrustedStates, masterKey)
		delete(c.untrustedMasters, masterKey)
		if cached, ok := c.byMaster[masterKey]; ok {
			if !cached.Revoked() {
				delete(c.signingToMaster, cached.signingKey)
			}
			delete(c.byMaster, masterKey)
		}
	}
}

func (c *Cache) sweepLiveLocked(now time.Time) bool {
	if !c.lastSweep.IsZero() && now.Sub(c.lastSweep) < untrustedSweepMinInterval {
		return false
	}
	c.lastSweep = now
	stale := make([]struct {
		masterKey [33]byte
		state     untrustedState
	}, 0)
	for masterKey, state := range c.untrustedStates {
		if state.tier != Live || now.Sub(state.lastUse) < livenessWindow {
			continue
		}
		stale = append(stale, struct {
			masterKey [33]byte
			state     untrustedState
		}{masterKey: masterKey, state: state})
	}
	sort.Slice(stale, func(i, j int) bool {
		if stale[i].state.lastUse.Equal(stale[j].state.lastUse) {
			return string(stale[i].masterKey[:]) < string(stale[j].masterKey[:])
		}
		return stale[i].state.lastUse.Before(stale[j].state.lastUse)
	})
	for _, entry := range stale {
		masterKey, state := entry.masterKey, entry.state
		state.tier = Probation
		state.relayPending = false
		state.lastPlaced = state.lastUse
		c.untrustedStates[masterKey] = state
		if c.liveUntrusted > 0 {
			c.liveUntrusted--
		}
		c.probationOrder = append(c.probationOrder, masterKey)
	}
	sort.SliceStable(c.probationOrder, func(i, j int) bool {
		a, aOK := c.untrustedStates[c.probationOrder[i]]
		b, bOK := c.untrustedStates[c.probationOrder[j]]
		if !aOK || !bOK {
			return !aOK && bOK
		}
		if a.lastPlaced.Equal(b.lastPlaced) {
			if a.lastUse.Equal(b.lastUse) {
				return string(c.probationOrder[i][:]) < string(c.probationOrder[j][:])
			}
			return a.lastUse.Before(b.lastUse)
		}
		return a.lastPlaced.Before(b.lastPlaced)
	})
	c.trimProbationLocked()
	return true
}

// NoteKeyUse records a signature-valid validation from signingKey. It returns
// a manifest wire image only when the validation promotes a probation key or
// releases a throttled live update; callers should relay that image once.
func (c *Cache) NoteKeyUse(signingKey [33]byte) []byte {
	if c == nil || signingKey == ([33]byte{}) {
		return nil
	}
	now := c.clock()
	c.mu.Lock()
	masterKey, known := c.signingToMaster[signingKey]
	if !known {
		c.noteUnknownSignerLocked(signingKey, now)
		c.mu.Unlock()
		return nil
	}
	state, tracked := c.untrustedStates[masterKey]
	if !tracked {
		c.mu.Unlock()
		return nil
	}
	state.lastUse = now
	c.untrustedStates[masterKey] = state
	if state.tier == Live {
		if !state.relayPending || now.Sub(state.lastAccepted) < untrustedUpdateMinInterval {
			c.untrustedStates[masterKey] = state
			c.mu.Unlock()
			return nil
		}
		state.relayPending = false
		state.lastAccepted = now
		c.untrustedStates[masterKey] = state
		cached := c.byMaster[masterKey]
		wire := append([]byte(nil), cached.serialized...)
		c.mu.Unlock()
		return wire
	}

	// A probation validation may promote the key, refresh its LRU position,
	// or trigger a due sweep. When the live tier is full, avoid taking the
	// write path until either the sweep interval or this key's own refresh
	// interval has elapsed. This mirrors rippled's key-specific refreshDue
	// check rather than tying refreshes to global sweeps.
	slotFree := c.liveUntrusted < c.maxUntrustedCount
	sweepDue := c.lastSweep.IsZero() || now.Sub(c.lastSweep) >= untrustedSweepMinInterval
	refreshDue := now.Sub(state.lastPlaced) >= untrustedSweepMinInterval
	if !slotFree && !sweepDue && !refreshDue {
		c.mu.Unlock()
		return nil
	}

	// Remove the active probation key before sweeping. A due sweep can demote
	// live keys and trim a full probation tier; the key being validated must
	// not be selected as that trim's oldest entry.
	c.removeProbationLocked(masterKey)
	if sweepDue {
		c.sweepLiveLocked(now)
	}
	state, tracked = c.untrustedStates[masterKey]
	if !tracked {
		c.mu.Unlock()
		return nil
	}
	if c.liveUntrusted >= c.maxUntrustedCount {
		c.probationOrder = append(c.probationOrder, masterKey)
		state.lastPlaced = now
		c.untrustedStates[masterKey] = state
		c.trimProbationLocked()
		c.mu.Unlock()
		return nil
	}
	state.tier = Live
	state.lastAccepted = now
	state.lastPlaced = now
	state.relayPending = false
	c.liveUntrusted++
	c.untrustedStates[masterKey] = state
	c.seq++
	cached := c.byMaster[masterKey]
	wire := append([]byte(nil), cached.serialized...)
	c.mu.Unlock()
	return wire
}

// SubscribeAccepted registers a subscriber for newly accepted manifests and
// returns an idempotent unsubscribe function. Delivery preserves acceptance
// order, runs after cache locks are released, and isolates subscriber panics.
func (c *Cache) SubscribeAccepted(fn func(*Manifest)) func() {
	if fn == nil {
		return func() {}
	}
	c.eventMu.Lock()
	c.nextSubscriber++
	id := c.nextSubscriber
	c.subscribers[id] = fn
	c.eventMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.eventMu.Lock()
			delete(c.subscribers, id)
			c.eventMu.Unlock()
		})
	}
}

func (c *Cache) enqueueAccepted(m *Manifest) bool {
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	if len(c.subscribers) == 0 {
		return false
	}
	ids := make([]uint64, 0, len(c.subscribers))
	for id := range c.subscribers {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	c.events = append(c.events, acceptedEvent{manifest: cloneManifest(m), subscribers: ids})
	if c.dispatching {
		return false
	}
	c.dispatching = true
	return true
}

func (c *Cache) drainAccepted() {
	for {
		c.eventMu.Lock()
		if len(c.events) == 0 {
			c.dispatching = false
			c.eventMu.Unlock()
			return
		}
		event := c.events[0]
		c.events[0] = acceptedEvent{}
		c.events = c.events[1:]
		c.eventMu.Unlock()

		for _, id := range event.subscribers {
			c.eventMu.Lock()
			fn := c.subscribers[id]
			c.eventMu.Unlock()
			if fn != nil {
				invokeAccepted(fn, cloneManifest(event.manifest))
			}
		}
	}
}

func invokeAccepted(fn func(*Manifest), m *Manifest) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("manifest subscriber panicked", "panic", recovered)
		}
	}()
	fn(m)
}

// Sequence returns the cache's "something has changed" counter.
// It increments for every accepted insertion, rotation, and revocation.
func (c *Cache) Sequence() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.seq
}

// GetMasterKey returns the master key associated with a signing key.
// If the signing key is not recorded in any manifest, returns the input
// unchanged so callers can use the result directly in UNL lookups.
func (c *Cache) GetMasterKey(signingKey [33]byte) [33]byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if m, ok := c.signingToMaster[signingKey]; ok {
		return m
	}
	return signingKey
}

// GetSigningKey returns the current ephemeral signing key for a master
// key. The second return is false when the master is unknown or
// revoked — callers should treat "revoked or unknown" identically.
func (c *Cache) GetSigningKey(masterKey [33]byte) ([33]byte, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.byMaster[masterKey]
	if !ok || m.Revoked() {
		return [33]byte{}, false
	}
	return m.signingKey, true
}

// GetManifest returns the raw serialized manifest bytes for a master
// key. Second return is false when the master is unknown or revoked.
func (c *Cache) GetManifest(masterKey [33]byte) ([]byte, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.byMaster[masterKey]
	if !ok || m.Revoked() {
		return nil, false
	}
	return append([]byte(nil), m.serialized...), true
}

// GetSequence returns the stored manifest's sequence number. Second
// return is false on unknown or revoked.
func (c *Cache) GetSequence(masterKey [33]byte) (uint32, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.byMaster[masterKey]
	if !ok || m.Revoked() {
		return 0, false
	}
	return m.sequence, true
}

// WithCurrent runs fn while the identified non-revoked manifest remains
// current. The callback must be brief and must not call methods on this Cache
// or acquire locks ordered before this cache's mutex.
func (c *Cache) WithCurrent(masterKey, signingKey [33]byte, sequence uint32, fn func()) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.byMaster[masterKey]
	if !ok || m.Revoked() || m.sequence != sequence || m.signingKey != signingKey {
		return false
	}
	fn()
	return true
}

// GetDomain returns the stored manifest's domain string. Second return
// is false only on unknown or revoked manifests; a valid manifest without
// a Domain field returns an empty string with true.
func (c *Cache) GetDomain(masterKey [33]byte) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.byMaster[masterKey]
	if !ok || m.Revoked() {
		return "", false
	}
	return m.domain, true
}

// Revoked reports whether the cached manifest for masterKey is a
// revocation. Unknown masters return false — a master we've never seen
// is not revoked by absence.
func (c *Cache) Revoked(masterKey [33]byte) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.byMaster[masterKey]
	if !ok {
		return false
	}
	return m.Revoked()
}

// MasterToSigning returns a snapshot of the master→signing key map for
// every cached non-revoked manifest.
func (c *Cache) MasterToSigning() map[[33]byte][33]byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.byMaster) == 0 {
		return nil
	}
	out := make(map[[33]byte][33]byte, len(c.byMaster))
	for master, m := range c.byMaster {
		if m.Revoked() {
			continue
		}
		out[master] = m.signingKey
	}
	return out
}

// Snapshot returns independent copies of all cached manifests, including
// revocations.
func (c *Cache) Snapshot() []*Manifest {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.byMaster) == 0 {
		return nil
	}
	out := make([]*Manifest, 0, len(c.byMaster))
	for _, m := range c.byMaster {
		manifest := m
		out = append(out, cloneManifest(&manifest))
	}
	sort.Slice(out, func(i, j int) bool {
		return string(out[i].masterKey[:]) < string(out[j].masterKey[:])
	})
	return out
}

// RelaySnapshot returns manifests eligible for gossip and for a newly
// connected peer. Probation entries remain in Snapshot and SerializedAll so
// they can be promoted or persisted locally, but are withheld from peers.
func (c *Cache) RelaySnapshot() []*Manifest {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.byMaster) == 0 {
		return nil
	}
	out := make([]*Manifest, 0, len(c.byMaster))
	for masterKey, cached := range c.byMaster {
		if state, ok := c.untrustedStates[masterKey]; ok && state.tier == Probation {
			continue
		}
		manifest := cached
		out = append(out, cloneManifest(&manifest))
	}
	sort.Slice(out, func(i, j int) bool {
		return string(out[i].masterKey[:]) < string(out[j].masterKey[:])
	})
	return out
}

// SerializedAll returns the wire bytes of every cached manifest in
// arbitrary order, with each entry defensively copied.
func (c *Cache) SerializedAll() [][]byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.byMaster) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(c.byMaster))
	for _, m := range c.byMaster {
		if len(m.serialized) == 0 {
			continue
		}
		out = append(out, append([]byte(nil), m.serialized...))
	}
	return out
}
