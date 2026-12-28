package peermanagement

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// Discovery constants.
const (
	DefaultBootCacheFile  = "peerfinder.cache"
	MaxCachedEndpoints    = 1000
	bootCachePrunePercent = 10
	bootCacheSaveCooldown = time.Minute
	// MaxHops is the existing local discovery horizon. Stored gossip
	// distances include this node, so the corresponding selectable bound is
	// one greater.
	MaxHops = 3
	// maxGossipHops is the wire endpoint horizon from rippled. A stored
	// maxGossipHops+1 value is retained as a non-gossipable sentinel.
	maxGossipHops          = 6
	maxSelectableHops      = MaxHops + 1
	DefaultReservationFile = "peer_reservations.json"

	// MaxDiscoveredPeers caps the peer-discovery set. AddPeer evicts the
	// least-recently-seen non-connected, non-configured entry before exceeding
	// it, so gossiped endpoint announcements cannot grow d.peers without
	// bound (issue #1170). Sized well above any real network's reachable
	// peer count; live connections, fixed peers, and bootstrap peers are never
	// evicted.
	MaxDiscoveredPeers = 8192

	recentConnectAttempt = time.Minute
)

var fixedConnectBackoff = [...]time.Duration{
	time.Minute,
	time.Minute,
	2 * time.Minute,
	3 * time.Minute,
	5 * time.Minute,
	8 * time.Minute,
	13 * time.Minute,
	21 * time.Minute,
	34 * time.Minute,
	55 * time.Minute,
}

// Reservations exposes the reservation table backing the peer_reservations_*
// RPCs and consulted at inbound admission (nil when no data directory is
// configured).
func (d *Discovery) Reservations() *ReservationTable {
	return d.reservation
}

// DiscoveredPeer stores information about a discovered peer.
type DiscoveredPeer struct {
	Address   string
	Hops      uint32
	LastSeen  time.Time
	Connected bool
	PeerID    PeerID
	Source    PeerID

	compressionKnown    bool
	supportsCompression bool

	// Position in Discovery.lru; guarded by Discovery.mu.
	lruEntry *list.Element
}

type bootstrapSourceObservation struct {
	projected     time.Duration
	cooldownUntil time.Time
}

func (o bootstrapSourceObservation) coolingDown(now time.Time) bool {
	return now.Before(o.cooldownUntil)
}

func (o bootstrapSourceObservation) viable() bool {
	return o.projected > 0 && o.projected <= bootstrapTargetDuration
}

type bootstrapSourceStatus struct {
	known    int
	unviable int
	episode  uint64
}

func (s bootstrapSourceStatus) allUnviable() bool {
	return s.known > 0 && s.known == s.unviable
}

type connectAttempt struct {
	inFlight    bool
	failures    int
	nextAttempt time.Time
}

type connectAttemptResult uint8

const (
	connectAttemptReleased connectAttemptResult = iota
	connectAttemptSucceeded
	connectAttemptFailed
)

// Discovery manages peer discovery and connection maintenance.
type Discovery struct {
	mu sync.RWMutex

	cfg Config

	peers map[string]*DiscoveredPeer
	// lru orders d.peers by last-seen recency (front = most recent) so
	// eviction at MaxDiscoveredPeers pops from the stale end instead of
	// scanning the whole map. Every peers insert/delete updates it.
	lru             list.List
	connected       map[PeerID]*DiscoveredPeer
	fixedPeers      map[string]bool
	persistentPeers map[string]bool
	// Fixed-peer backoff is endpoint keyed; recent-attempt suppression is
	// host keyed so changing the port cannot bypass it.
	connectAttempts  map[string]*connectAttempt
	recentAttempts   map[string]time.Time
	bootstrapSources map[string]bootstrapSourceObservation
	bootstrapEpisode uint64
	bootCache        *BootCache
	reservation      *ReservationTable
	live             livecache // the only addresses handed out to other nodes
	lookupIP         func(context.Context, string) ([]net.IPAddr, error)

	events   chan<- Event
	cancel   context.CancelFunc
	stopped  bool
	wg       sync.WaitGroup
	stopOnce sync.Once
}

// NewDiscovery creates a new Discovery instance.
func NewDiscovery(cfg *Config, events chan<- Event) *Discovery {
	discoveryCfg := *cfg
	discoveryCfg.BootstrapPeers = append([]string(nil), cfg.BootstrapPeers...)
	discoveryCfg.FixedPeers = append([]string(nil), cfg.FixedPeers...)
	d := &Discovery{
		cfg:              discoveryCfg,
		peers:            make(map[string]*DiscoveredPeer),
		connected:        make(map[PeerID]*DiscoveredPeer),
		fixedPeers:       make(map[string]bool),
		persistentPeers:  make(map[string]bool),
		connectAttempts:  make(map[string]*connectAttempt),
		recentAttempts:   make(map[string]time.Time),
		bootstrapSources: make(map[string]bootstrapSourceObservation),
		events:           events,
		lookupIP:         net.DefaultResolver.LookupIPAddr,
	}
	if d.cfg.Clock == nil {
		d.cfg.Clock = time.Now
	}

	for _, addr := range discoveryCfg.FixedPeers {
		d.fixedPeers[addr] = true
		d.persistentPeers[addr] = true
	}
	for _, addr := range discoveryCfg.BootstrapPeers {
		d.persistentPeers[addr] = true
	}

	if cfg.DataDir != "" {
		d.bootCache = NewBootCache(cfg.DataDir)
		d.reservation = NewReservationTable(cfg.DataDir)
	}

	return d
}

func (d *Discovery) now() time.Time {
	if d.cfg.Clock != nil {
		return d.cfg.Clock()
	}
	return time.Now()
}

// Start starts the discovery service.
func (d *Discovery) Start(ctx context.Context) error {
	if d.bootCache != nil {
		if err := d.bootCache.Load(); err != nil {
			return fmt.Errorf("load peer boot cache %q: %w", d.bootCache.filePath, err)
		}
	}
	if d.reservation != nil {
		if err := d.reservation.Load(); err != nil {
			return fmt.Errorf("load peer reservations %q: %w", d.reservation.filePath, err)
		}
	}

	bootstrapPeers, fixedPeers := d.resolveConfiguredPeers(ctx)
	d.mu.Lock()
	for _, addr := range d.cfg.BootstrapPeers {
		delete(d.persistentPeers, addr)
	}
	for _, addr := range d.cfg.FixedPeers {
		delete(d.fixedPeers, addr)
		delete(d.persistentPeers, addr)
	}
	d.cfg.BootstrapPeers = bootstrapPeers
	d.cfg.FixedPeers = fixedPeers
	for _, addr := range bootstrapPeers {
		d.persistentPeers[addr] = true
	}
	for _, addr := range fixedPeers {
		d.fixedPeers[addr] = true
		d.persistentPeers[addr] = true
	}
	d.mu.Unlock()

	for _, addr := range bootstrapPeers {
		d.AddPeer(addr, 0, 0)
	}

	for _, addr := range fixedPeers {
		d.AddPeer(addr, 0, 0)
	}

	// Start can run concurrently with Stop (async Overlay.Run vs fast
	// shutdown): cancel is handed over under mu, and a Stop that already
	// ran wins — the maintenance loop must not start after it.
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return nil
	}
	ctx, d.cancel = context.WithCancel(ctx) //nolint:gosec // G118: cancel stored in struct field, called on Stop
	d.wg.Add(1)
	d.mu.Unlock()

	go d.maintenanceLoop(ctx)

	return nil
}

func (d *Discovery) resolveConfiguredPeers(ctx context.Context) ([]string, []string) {
	bootstrapSeen := make(map[string]struct{})
	bootstrap := make([]string, 0, len(d.cfg.BootstrapPeers))
	for _, configured := range d.cfg.BootstrapPeers {
		for _, endpoint := range d.resolveConfiguredPeer(ctx, configured) {
			if _, exists := bootstrapSeen[endpoint]; exists {
				continue
			}
			bootstrapSeen[endpoint] = struct{}{}
			bootstrap = append(bootstrap, endpoint)
		}
	}

	fixedSeen := make(map[string]struct{})
	fixed := make([]string, 0, len(d.cfg.FixedPeers))
	for _, configured := range d.cfg.FixedPeers {
		for _, endpoint := range d.resolveConfiguredPeer(ctx, configured) {
			if _, exists := fixedSeen[endpoint]; exists {
				continue
			}
			fixedSeen[endpoint] = struct{}{}
			fixed = append(fixed, endpoint)
			break
		}
	}

	return bootstrap, fixed
}

func (d *Discovery) resolveConfiguredPeer(ctx context.Context, configured string) []string {
	endpoint, err := ParseEndpoint(configured)
	if err != nil {
		slog.Warn("Configured peer endpoint is invalid; skipping",
			"t", "Discovery", "address", configured, "err", err)
		return nil
	}
	if ip := net.ParseIP(endpoint.Host); ip != nil {
		return []string{(Endpoint{Host: ip.String(), Port: endpoint.Port}).String()}
	}

	lookupIP := d.lookupIP
	if lookupIP == nil {
		lookupIP = net.DefaultResolver.LookupIPAddr
	}
	addresses, err := lookupIP(ctx, endpoint.Host)
	if err != nil {
		slog.Warn("Configured peer hostname could not be resolved; skipping",
			"t", "Discovery", "address", configured, "err", err)
		return nil
	}

	seen := make(map[string]struct{}, len(addresses))
	resolved := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if address.IP == nil {
			continue
		}
		value := (Endpoint{Host: address.IP.String(), Port: endpoint.Port}).String()
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		resolved = append(resolved, value)
	}
	return resolved
}

// Stop stops the discovery service by cancelling its context. Idempotent:
// guarded by sync.Once so a defensive double-shutdown is a no-op.
func (d *Discovery) Stop() {
	d.stopOnce.Do(func() {
		d.mu.Lock()
		d.stopped = true
		cancel := d.cancel
		d.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		d.wg.Wait()

		d.saveBootCache()
	})
}

func (d *Discovery) saveBootCache() {
	if err := d.bootCache.Save(); err != nil {
		slog.Warn("Peer boot cache could not be saved", "t", "Discovery", "path", d.bootCache.filePath, "err", err)
	}
}

// AddPeer adds a discovered peer.
func (d *Discovery) AddPeer(address string, hops uint32, source PeerID) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if existing, exists := d.peers[address]; exists {
		if hops < existing.Hops {
			existing.Hops = hops
			existing.Source = source
		}
		existing.LastSeen = d.now()
		d.lru.MoveToFront(existing.lruEntry)
		return
	}

	if len(d.peers) >= MaxDiscoveredPeers && !d.evictOldestLocked() {
		// At the ceiling with every entry a live or fixed peer we must
		// keep — refuse the new gossiped address rather than grow unbounded.
		return
	}

	d.insertPeerLocked(&DiscoveredPeer{
		Address:  address,
		Hops:     hops,
		LastSeen: d.now(),
		Source:   source,
	})
}

// addAnnounced records an address received in TMEndpoints, hops being its distance from us.
func (d *Discovery) addAnnounced(address string, hops uint32, source PeerID) {
	if hops <= maxGossipHops {
		d.live.insert(address, hops, d.now())
	}
	if endpoint, err := ParseEndpoint(address); err == nil {
		d.bootCache.Insert(endpointKey(endpoint), endpoint.Port)
	}
	d.AddPeer(address, hops, source)
}

// insertPeerLocked adds p to the peer map and the recency list as the
// most recently seen entry. Caller holds d.mu.
func (d *Discovery) insertPeerLocked(p *DiscoveredPeer) {
	p.lruEntry = d.lru.PushFront(p)
	d.peers[p.Address] = p
}

// evictOldestLocked removes the least-recently-seen discardable entry to
// make room under MaxDiscoveredPeers, returning false when every entry is
// a connected or fixed peer that must be retained. Caller holds d.mu.
func (d *Discovery) evictOldestLocked() bool {
	for e := d.lru.Back(); e != nil; e = e.Prev() {
		p := e.Value.(*DiscoveredPeer)
		if p.Connected || d.persistentPeers[p.Address] {
			continue
		}
		d.lru.Remove(e)
		delete(d.peers, p.Address)
		delete(d.connectAttempts, p.Address)
		return true
	}
	return false
}

// AddRedirectCandidate records an address learned from a peer's 503
// redirect. rippled files redirect addresses into the lower-trust boot
// cache (Logic::onRedirects -> bootcache_), NOT the live cache it
// re-advertises, so a redirected address becomes a reconnect seed but is
// never gossiped onward as if we had observed it live. When no boot cache
// is configured (no DataDir) we fall back to the discovered set as a
// one-hop candidate so the address stays usable for connection.
func (d *Discovery) AddRedirectCandidate(address string, source PeerID) {
	ep, err := ParseEndpoint(address)
	if err != nil {
		return
	}

	address = endpointKey(ep)
	d.mu.Lock()
	defer d.mu.Unlock()

	// Lock order d.mu -> bc.mu matches MarkConnected / SelectPeersToConnect.
	if d.bootCache != nil {
		d.bootCache.Insert(address, ep.Port)
		return
	}

	if _, exists := d.peers[address]; !exists {
		d.insertPeerLocked(&DiscoveredPeer{
			Address:  address,
			Hops:     1,
			LastSeen: d.now(),
			Source:   source,
		})
	}
}

// MarkConnected marks a peer as connected.
func (d *Discovery) MarkConnected(address string, peerID PeerID) {
	d.mu.Lock()
	defer d.mu.Unlock()

	peer, exists := d.peers[address]
	if !exists {
		peer = &DiscoveredPeer{Address: address, LastSeen: d.now()}
		d.insertPeerLocked(peer)
	}

	peer.Connected = true
	peer.PeerID = peerID
	d.connected[peerID] = peer
	d.markConnectSucceededLocked(address)

	// Feed the boot cache with addresses we successfully connected to, so a
	// restart can reconnect to known-good peers (GetEndpoints feeds
	// SelectPeersToConnect). MarkConnected only ever sees outbound,
	// connectable addresses. Lock order d.mu -> bc.mu matches
	// SelectPeersToConnect.
	if d.bootCache != nil {
		d.bootCache.MarkSuccess(address)
	}
}

// MarkDisconnected marks a peer as disconnected.
func (d *Discovery) MarkDisconnected(peerID PeerID) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if peer, exists := d.connected[peerID]; exists {
		peer.Connected = false
		peer.PeerID = 0
		delete(d.connected, peerID)
	}
}

// SyncConnectedState reconciles Discovery's view of connected peers
// against the Overlay's actual outbound peer set. Any d.peers entry
// currently marked Connected whose address is NOT in actualConnected
// is flipped back to Connected=false so it becomes a candidate for
// reconnection.
//
// goxrpl-specific infrastructure: no direct rippled counterpart.
// rippled's overlay tracks peer-add/peer-remove transitions via
// OverlayImpl::activate / OverlayImpl::onPeerDestroy under a single
// strand and doesn't need an out-of-band reconcile step. goxrpl's
// Discovery sits behind an event bus that can drop or coalesce
// transitions under load, so we reconcile against the overlay's
// authoritative peer set here.
//
// This guards against the PeerID-keyed MarkDisconnected path missing
// some disconnect events (event-bus races, inbound-only peers
// transitioning, double-disconnect dedupe in removePeer). Without
// this, fixed peers can stay marked Connected=true in d.peers even
// after their TCP connection drops, so SelectPeersToConnect filters
// them out and autoconnect reports `candidates=0 needed=N` forever —
// observed in the 5-node soak when goxrpl-1 lost a single rippled
// connection and never re-established it (iter23/24).
func (d *Discovery) SyncConnectedState(actualConnected map[string]struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for addr, peer := range d.peers {
		if peer.Connected {
			if _, stillConnected := actualConnected[addr]; !stillConnected {
				peer.Connected = false
				if peer.PeerID != 0 {
					delete(d.connected, peer.PeerID)
					peer.PeerID = 0
				}
			}
		}
	}
}

// SyncConnectedHosts marks any d.peers entry whose host is in the
// live host set as Connected=true, even if its full address (with
// listener port) was never seen by MarkConnected. This covers fixed
// peers for which we only have an INBOUND connection: the inbound's
// ephemeral source port won't match the fixed-peer config's listener
// port, but the host IP matches.
//
// goxrpl-specific infrastructure: no direct rippled counterpart.
// rippled correlates inbound peers against fixed-peer configuration
// at the OverlayImpl::checkStopped / autoConnect layer using the
// remote endpoint's host directly; goxrpl's Discovery keys peers by
// the full "host:port" string, so a separate host-level reconcile
// is needed to recognise an inbound as covering a fixed entry.
//
// Without this, autoconnect repeatedly dials addresses we already
// have inbound connections from. Each redial completes TLS, then the
// remote rejects via its post-handshake isConnectedTo guard and
// closes — surfacing as `failed to read header: unexpected EOF` on
// our side. Forever flap. Root cause of the issue #470 fixed-peer
// soak stall.
func (d *Discovery) SyncConnectedHosts(hosts map[string]struct{}) {
	if len(hosts) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, peer := range d.peers {
		if peer.Connected {
			continue
		}
		host, _, err := net.SplitHostPort(peer.Address)
		if err != nil {
			continue
		}
		if _, covered := hosts[host]; covered {
			peer.Connected = true
			d.markConnectSucceededLocked(peer.Address)
		}
	}
}

func (d *Discovery) liveEndpoints() []message.Endpointv2 {
	return d.live.endpoints(d.now())
}

// ConnectedCount returns the number of connected peers.
func (d *Discovery) ConnectedCount() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.connected)
}

func (d *Discovery) IsFixed(address string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.fixedPeers[address]
}

// IsFixedHost reports whether host is the address of a configured fixed
// peer. The port is ignored: a fixed peer that dials in does so from an
// ephemeral port, not the one it is configured with.
func (d *Discovery) IsFixedHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	d.mu.RLock()
	defer d.mu.RUnlock()
	for address := range d.fixedPeers {
		fixed, err := netip.ParseAddrPort(address)
		if err == nil && fixed.Addr().Unmap() == addr {
			return true
		}
	}
	return false
}

// NeedsMorePeers returns true if we should connect to more peers.
func (d *Discovery) NeedsMorePeers() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.connected) < d.cfg.MaxOutbound
}

// SelectPeersToConnect returns candidate addresses to connect to.
func (d *Discovery) SelectPeersToConnect(count int) []string {
	return d.selectPeersToConnect(count, false)
}

func (d *Discovery) selectPeersToConnect(count int, bootstrap bool) []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	for host, until := range d.recentAttempts {
		if !now.Before(until) {
			delete(d.recentAttempts, host)
		}
	}
	var fixedCandidates []string
	var candidates []string
	seenHosts := make(map[string]struct{})
	connectedUntil := now.Add(recentConnectAttempt)
	for _, peer := range d.peers {
		if peer.Connected {
			host := connectAttemptHost(peer.Address)
			seenHosts[host] = struct{}{}
			if d.recentAttempts[host].Before(connectedUntil) {
				d.recentAttempts[host] = connectedUntil
			}
		}
	}
	eligible := func(address string) bool {
		host := connectAttemptHost(address)
		if bootstrap && d.bootstrapSources[host].coolingDown(now) {
			return false
		}
		if _, duplicate := seenHosts[host]; duplicate {
			return false
		}
		if until, suppressed := d.recentAttempts[host]; suppressed && now.Before(until) {
			return false
		}
		for attemptedAddress, attempted := range d.connectAttempts {
			if attempted.inFlight && connectAttemptHost(attemptedAddress) == host {
				return false
			}
		}
		attempt := d.connectAttempts[address]
		if attempt != nil && (attempt.inFlight || now.Before(attempt.nextAttempt)) {
			return false
		}
		seenHosts[host] = struct{}{}
		return true
	}
	for address := range d.fixedPeers {
		peer := d.peers[address]
		if peer != nil && !peer.Connected && eligible(address) {
			fixedCandidates = append(fixedCandidates, address)
		}
	}
	if !d.cfg.PrivateMode && count > 0 {
		for _, address := range d.dialOrderLocked(now) {
			if !bootstrap && len(candidates) >= count {
				break
			}
			if eligible(address) {
				candidates = append(candidates, address)
			}
		}
	}
	candidates = append(fixedCandidates, candidates...)
	if bootstrap {
		d.rankCompressionCandidatesLocked(candidates)
		if count <= 0 && len(fixedCandidates) > 0 {
			for _, address := range candidates {
				if d.fixedPeers[address] {
					candidates = []string{address}
					break
				}
			}
		} else if count <= 0 {
			candidates = nil
		} else if len(candidates) > count {
			candidates = candidates[:count]
		}
	}
	for _, address := range candidates {
		attempt := d.connectAttempts[address]
		if attempt == nil {
			attempt = &connectAttempt{}
			if d.connectAttempts == nil {
				d.connectAttempts = make(map[string]*connectAttempt)
			}
			d.connectAttempts[address] = attempt
		}
		attempt.inFlight = true
		if d.recentAttempts == nil {
			d.recentAttempts = make(map[string]time.Time)
		}
		d.recentAttempts[connectAttemptHost(address)] = now.Add(recentConnectAttempt)
	}
	return candidates
}

func (d *Discovery) dialOrderLocked(now time.Time) []string {
	var recent, older []string
	for address, peer := range d.peers {
		if peer.Connected || d.fixedPeers[address] || peer.Hops > maxSelectableHops {
			continue
		}
		if d.persistentPeers[address] || now.Sub(peer.LastSeen) < livecacheTTL {
			recent = append(recent, address)
		} else {
			older = append(older, address)
		}
	}
	for _, addresses := range [][]string{recent, older} {
		// #nosec G404 -- Randomize eligible peer order; connection validation does not rely on secrecy.
		rand.Shuffle(len(addresses), func(i, j int) {
			addresses[i], addresses[j] = addresses[j], addresses[i]
		})
	}
	order := recent
	if d.bootCache != nil {
		for _, entry := range d.bootCache.Endpoints(0) {
			order = append(order, entry.Address)
		}
	}
	return append(order, older...)
}

func (d *Discovery) rankCompressionCandidatesLocked(candidates []string) {
	compressionRank := func(address string) int {
		peer := d.peers[address]
		if peer != nil && peer.compressionKnown && peer.supportsCompression {
			return 0
		}
		if peer == nil || !peer.compressionKnown {
			return 1
		}
		return 2
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		leftCompression, rightCompression := compressionRank(left), compressionRank(right)
		if leftCompression != rightCompression {
			return leftCompression < rightCompression
		}

		leftObservation := d.bootstrapSources[connectAttemptHost(left)]
		rightObservation := d.bootstrapSources[connectAttemptHost(right)]
		leftViable := leftObservation.viable()
		rightViable := rightObservation.viable()
		if leftViable != rightViable {
			return leftViable
		}
		if leftViable && leftObservation.projected != rightObservation.projected {
			return leftObservation.projected < rightObservation.projected
		}
		if d.fixedPeers[left] != d.fixedPeers[right] {
			return d.fixedPeers[left]
		}
		return false
	})
}

func (d *Discovery) observeBootstrapSource(address string, projected time.Duration) {
	if projected <= 0 {
		return
	}

	host := connectAttemptHost(address)
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.bootstrapSources == nil {
		d.bootstrapSources = make(map[string]bootstrapSourceObservation)
	}
	now := d.now()
	current := d.bootstrapSources[host]
	wasCooling := current.coolingDown(now)
	current.projected = projected
	if projected > bootstrapTargetDuration {
		cooldownUntil := now.Add(bootstrapPartialRetry)
		if current.cooldownUntil.Before(cooldownUntil) {
			current.cooldownUntil = cooldownUntil
		}
	} else {
		current.cooldownUntil = time.Time{}
	}
	if wasCooling != current.coolingDown(now) {
		d.bootstrapEpisode++
	}
	d.bootstrapSources[host] = current
}

func (d *Discovery) bootstrapSourceSummary() bootstrapSourceStatus {
	d.mu.RLock()
	defer d.mu.RUnlock()

	hosts := make(map[string]struct{})
	for address := range d.fixedPeers {
		if d.peers[address] != nil {
			hosts[connectAttemptHost(address)] = struct{}{}
		}
	}
	if !d.cfg.PrivateMode {
		for _, peer := range d.peers {
			if !d.fixedPeers[peer.Address] && peer.Hops <= maxSelectableHops {
				hosts[connectAttemptHost(peer.Address)] = struct{}{}
			}
		}
		if d.bootCache != nil {
			for _, entry := range d.bootCache.Endpoints(0) {
				hosts[connectAttemptHost(entry.Address)] = struct{}{}
			}
		}
	}

	now := d.now()
	status := bootstrapSourceStatus{known: len(hosts), episode: d.bootstrapEpisode}
	for host := range hosts {
		if d.bootstrapSources[host].coolingDown(now) {
			status.unviable++
		}
	}
	return status
}

func (d *Discovery) markNegotiatedCompression(address string, enabled bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	peer := d.peers[address]
	if peer == nil {
		peer = &DiscoveredPeer{Address: address, LastSeen: d.now()}
		d.insertPeerLocked(peer)
	}
	peer.compressionKnown = true
	peer.supportsCompression = enabled
}

func (d *Discovery) delayConnectRetry(address string, delay time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	host := connectAttemptHost(address)
	now := d.now()
	retryAt := now.Add(delay)
	if current := d.recentAttempts[host]; current.Before(retryAt) {
		d.recentAttempts[host] = retryAt
	}
	if d.bootstrapSources == nil {
		d.bootstrapSources = make(map[string]bootstrapSourceObservation)
	}
	observation := d.bootstrapSources[host]
	wasCooling := observation.coolingDown(now)
	if observation.cooldownUntil.Before(retryAt) {
		observation.cooldownUntil = retryAt
		d.bootstrapSources[host] = observation
	}
	if !wasCooling && observation.coolingDown(now) {
		d.bootstrapEpisode++
	}
}

// finishConnectAttempt releases an autoconnect reservation. Network failures
// advance fixed peers through rippled's bounded Fibonacci-minute schedule;
// every other result retains the one-minute recent-attempt suppression set at
// selection time.
func (d *Discovery) finishConnectAttempt(address string, result connectAttemptResult) {
	d.mu.Lock()
	defer d.mu.Unlock()

	attempt := d.connectAttempts[address]
	if attempt == nil {
		return
	}
	attempt.inFlight = false
	if !d.fixedPeers[address] {
		delete(d.connectAttempts, address)
		return
	}
	if result == connectAttemptSucceeded {
		attempt.failures = 0
		attempt.nextAttempt = time.Time{}
		return
	}
	if result != connectAttemptFailed {
		return
	}
	attempt.failures = min(attempt.failures+1, len(fixedConnectBackoff)-1)
	attempt.nextAttempt = d.now().Add(fixedConnectBackoff[attempt.failures])
}

func (d *Discovery) markConnectSucceededLocked(address string) {
	if !d.fixedPeers[address] {
		delete(d.connectAttempts, address)
		return
	}
	attempt := d.connectAttempts[address]
	if attempt == nil {
		attempt = &connectAttempt{}
		if d.connectAttempts == nil {
			d.connectAttempts = make(map[string]*connectAttempt)
		}
		d.connectAttempts[address] = attempt
	}
	attempt.inFlight = false
	attempt.failures = 0
	attempt.nextAttempt = time.Time{}
}

func connectAttemptHost(address string) string {
	ep, err := ParseEndpoint(address)
	if err != nil {
		return strings.ToLower(address)
	}
	if ip := net.ParseIP(ep.Host); ip != nil {
		return ip.String()
	}
	return strings.ToLower(ep.Host)
}

func (d *Discovery) maintenanceLoop(ctx context.Context) {
	defer d.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	saveTicker := time.NewTicker(time.Second)
	defer saveTicker.Stop()
	var saveAfter time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.prune()
		case <-saveTicker.C:
			if now := d.now(); now.After(saveAfter) && d.bootCache.changed() {
				d.saveBootCache()
				saveAfter = now.Add(bootCacheSaveCooldown)
			}
		}
	}
}

func (d *Discovery) prune() {
	now := d.now()
	d.live.expire(now)

	d.mu.Lock()
	defer d.mu.Unlock()

	cutoff := now.Add(-1 * time.Hour)
	for addr, peer := range d.peers {
		if !peer.Connected && !d.persistentPeers[addr] && peer.LastSeen.Before(cutoff) {
			d.lru.Remove(peer.lruEntry)
			delete(d.peers, addr)
			delete(d.connectAttempts, addr)
		}
	}
}
