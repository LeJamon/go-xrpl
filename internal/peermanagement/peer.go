package peermanagement

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/peertls"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
)

// PeerState represents the peer connection state.
type PeerState int

const (
	PeerStateDisconnected PeerState = iota
	PeerStateConnecting
	PeerStateConnected
	PeerStateClosing
)

// String returns the string representation of PeerState.
func (s PeerState) String() string {
	switch s {
	case PeerStateDisconnected:
		return "disconnected"
	case PeerStateConnecting:
		return "connecting"
	case PeerStateConnected:
		return "connected"
	case PeerStateClosing:
		return "closing"
	default:
		return "unknown"
	}
}

// PeerTracking mirrors rippled PeerImp::Tracking (PeerImp.h:58).
type PeerTracking int32

const (
	PeerTrackingUnknown PeerTracking = iota
	PeerTrackingConverged
	PeerTrackingDiverged
)

// rippled Tuning.h.
const (
	convergedLedgerLimit uint32 = 24
	divergedLedgerLimit  uint32 = 128
)

// Peer represents a connection to an XRPL peer node.
type Peer struct {
	mu sync.RWMutex

	id       PeerID
	endpoint Endpoint
	inbound  bool
	// slotExempt marks an inbound peer admitted as fixed, reserved or a
	// cluster member: it is not bound by, and does not use up, the inbound
	// slot limit. Guarded by Overlay.peersMu.
	slotExempt bool

	identity     *Identity
	remotePubKey *PublicKeyToken
	capabilities *PeerCapabilities

	conn         net.Conn
	bufReader    *bufio.Reader
	state        PeerState
	handshakeCfg HandshakeConfig

	// onRedirect receives the alternate addresses from a 503 handshake
	// rejection (rippled's makeRedirectResponse peer-ips) so the dialer
	// can bootstrap elsewhere. Wired by Overlay.Connect before the
	// handshake runs and read only on that synchronous path, so it needs
	// no lock. nil for inbound peers and in tests.
	onRedirect func([]string)

	// Bootstrap callbacks are installed before Run and read only by the peer's
	// receive goroutine.
	onBootstrapReady         func()
	onBootstrapProgress      func(bootstrapFrameProgress)
	bootstrapReadyOnce       sync.Once
	bootstrapManifest        atomic.Bool
	bootstrapManifestPending atomic.Bool

	outbound         *outboundQueue
	sendMu           sync.RWMutex
	gracefulClosing  bool
	outboundProgress chan struct{}
	outboundErrMu    sync.Mutex
	outboundErr      error
	peerIntake

	// runWG joins read/write/ping goroutines so callers of Run observe
	// a fully-quiesced peer rather than racing against goroutines
	// parked on a slow OS-level close.
	runWG sync.WaitGroup

	traffic *TrafficCounter
	metrics *peerMetrics
	// clusterMember reports whether the remote node is currently a
	// configured cluster member. Set by the overlay before Run; nil means no.
	clusterMember func() bool

	// squelchMap: per-validator squelch deadlines. Messages from a
	// squelched validator are not relayed to this peer until expiry.
	squelchMu  sync.RWMutex
	squelchMap map[string]time.Time

	createdAt time.Time
	closeCh   chan struct{}
	closed    atomic.Bool

	// usage points at this peer's entry in the overlay's
	// resource.Manager — the source of truth for per-endpoint cost,
	// decay, and reconnect blacklist. onDropDisconnect mirrors
	// rippled's overlay_.incPeerDisconnectCharges hook
	// (PeerImp.cpp:358) and is wired by Overlay.attachUsage.
	usage            *resource.Consumer
	usageMu          sync.RWMutex
	usageReleased    bool
	onDropDisconnect func()
	clusterOrigin    string
	clusterOriginSet bool
	// chargeDropFired CAS-gates the once-per-peer onDropDisconnect
	// callback and disconnect log line. Rippled serialises this via
	// the peer strand (PeerImp.cpp:355); goxrpl has no strand, so
	// concurrent Drop observers each see Disconnect()==true but only
	// one wins the CAS and fires the metric/log.
	chargeDropFired atomic.Bool

	// relayMu guards the per-peer relay balances and the requests this peer
	// is forwarding. These are kept on the peer connection, matching the
	// accounting direction in rippled: relayedBalance is paid to this peer
	// when it forwards a request, while servedRelayedBalance is accumulated
	// when it serves a cookied request.
	relayMu               sync.Mutex
	relayedBalance        resource.DecayingBalance
	servedRelayedBalance  resource.DecayingBalance
	relayedLedgerRequests map[relayedLedgerRequest]relayedLedgerRequestState

	txSetRequests txSetRequests
	tracking      atomic.Int32
	// trackingSince is when the peer connected or last diverged. Guarded by mu.
	trackingSince   time.Time
	maxUnknownTime  time.Duration
	maxDivergedTime time.Duration

	// whenAcceptEndpoints is the earliest instant this peer may have
	// another inbound TMEndpoints frame accepted. Enforces the per-peer
	// endpoint rate-limit (rippled PeerFinder secondsPerMessage): a frame
	// arriving inside the window is dropped silently so a single peer
	// cannot stream endpoint announcements unbounded. Guarded by
	// acceptEndpointsMu.
	acceptEndpointsMu   sync.Mutex
	whenAcceptEndpoints time.Time

	// recentEndpoints includes both received and advertised addresses.
	recentEndpoints livecache

	// Consecutive timer intervals with a large send queue.
	largeSendQ atomic.Uint32

	// lastPingProbe paces outbound ping probes to rippled's 60s
	// peerTimerInterval; only the pingLoop goroutine touches it.
	lastPingProbe time.Time

	readProgressMu sync.RWMutex
	readProgress   inboundFrameProgress
	readPolicy     peerReadPolicy

	// sendDrops counts frames dropped because the bounded send queue was
	// full. go-xrpl drops the frame and returns ErrSendBufferFull rather
	// than queueing unboundedly like rippled; this per-peer counter is
	// surfaced via the `peers` RPC outbound_queue diagnostics so operators
	// can see which peers are shedding outbound frames.
	sendDrops        atomic.Uint64
	sendDropsByClass [outboundClassCount]atomic.Uint64

	serverDomain      string
	networkID         string
	userAgent         string
	crawlPublic       bool
	listeningPort     uint16
	portCheckStarted  bool
	closedLedger      [32]byte
	previousLedger    [32]byte
	hasClosedLedger   bool
	hasPreviousLedger bool

	// recentTxSets is a bounded ring of tx-set roots the peer has
	// advertised via mtHAVE_TRANSACTION_SET{tsHAVE}. It backs the
	// GetLedger relay's "who has this tx-set" lookup (HasTxSet). Mirrors
	// rippled PeerImp::recentTxSets_, a circular_buffer<uint256>{128}:
	// duplicates are ignored and the oldest entry is evicted past the cap.
	recentTxSets [][32]byte

	// recentLedgers is a bounded ring of ledger hashes the peer has
	// advertised (closed or previous) via mtSTATUS_CHANGE. It backs the
	// GetLedger relay's hash-arm "who has this ledger" lookup (HasLedger).
	// Mirrors rippled PeerImp::recentLedgers_, a circular_buffer<uint256>{128}
	// fed by addLedger: duplicates are ignored, the oldest entry is evicted
	// past the cap, and the ring is never cleared (not even on LostSync).
	recentLedgers [][32]byte

	// txQueue holds transaction hashes deferred by reduce-relay. It mirrors
	// rippled PeerImp::txQueue_: hashes remain queued until a HaveTransactions
	// frame is successfully admitted to this peer's outbound queue.
	txQueueMu  sync.Mutex
	txQueue    [][32]byte
	txQueueSet map[[32]byte]struct{}

	// protocolVersion: negotiated peer-protocol token (e.g. "XRPL/2.2").
	// Mirrors rippled PeerImp::protocol_, surfaced via `protocol` in the
	// peers RPC (PeerImp.cpp:419). Rippled constructs PeerImp only after
	// successful negotiation, so its field is never empty; in go-xrpl the
	// Peer struct outlives the handshake, and the field stays "" if no
	// supported XRPL/X.Y survived NegotiateProtocolVersion /
	// VerifyOutboundProtocolVersion. Production peers reach PeersJSON
	// only after addPeerWithUsage (post-handshake), so the empty case is
	// test-only — but we still emit it unconditionally to match
	// rippled's wire shape.
	protocolVersion string

	firstLedgerSeq uint32
	lastLedgerSeq  uint32

	lastStatus    message.NodeStatus
	lastStatusSet bool

	latencyMu     sync.RWMutex
	pingsInFlight map[uint32]pingInFlight
	latency       time.Duration
	hasLatency    bool
}

type peerReadPolicy struct {
	now               func() time.Time
	idleTimeout       time.Duration
	minimumFrameRate  int64
	pingDispatchGrace time.Duration
}

type inboundFrameProgress struct {
	id           uint64
	active       bool
	deadline     time.Time
	lastProgress time.Time
}

type pingInFlight struct {
	sentAt time.Time
	// Fixed at send time so ordered frames cannot renew the deferral forever.
	progressDeadline time.Time
	deferUntil       time.Time
}

type PeerConfig struct {
	PeerTLSConfig *peertls.Config
}

// peerIntake is where a peer's read loop delivers inbound frames, fixed at
// construction. A lane left nil falls back to events.
type peerIntake struct {
	events                 chan<- Event
	consensusEvents        chan<- Event
	consensusControlEvents chan<- Event
	acquisitionEvents      chan<- Event
	manifestMessages       chan<- *InboundMessage
	manifestEnqueue        func(*InboundMessage) bool
	prepareStatus          func(*Peer, []byte) *message.StatusChange
	proposalOffset         func() time.Duration
	inboundReadBudget      *readBudget
	manifestSpoolDir       string
	// Zero means DefaultMaxManifestPayload.
	manifestPayloadLimit uint32

	// droppedEvents counts best-effort sends refused by a full events lane,
	// so back-pressure surfaces as a counter instead of blocking the read loop.
	droppedEvents *atomic.Uint64
}

func NewPeer(id PeerID, endpoint Endpoint, inbound bool, identity *Identity, events chan<- Event) *Peer {
	return newPeer(id, endpoint, inbound, identity, peerIntake{events: events})
}

func newPeer(id PeerID, endpoint Endpoint, inbound bool, identity *Identity, intake peerIntake) *Peer {
	now := time.Now()
	return &Peer{
		id:                    id,
		endpoint:              endpoint,
		inbound:               inbound,
		identity:              identity,
		state:                 PeerStateDisconnected,
		outbound:              newOutboundQueue(),
		outboundProgress:      make(chan struct{}, 1),
		peerIntake:            intake,
		traffic:               NewTrafficCounter(),
		metrics:               newPeerMetrics(nil),
		squelchMap:            make(map[string]time.Time),
		txQueueSet:            make(map[[32]byte]struct{}),
		pingsInFlight:         make(map[uint32]pingInFlight),
		relayedLedgerRequests: make(map[relayedLedgerRequest]relayedLedgerRequestState),
		readPolicy: peerReadPolicy{
			now:               time.Now,
			idleTimeout:       readIdleDeadline,
			minimumFrameRate:  minimumFrameReadRate,
			pingDispatchGrace: pingProbeInterval,
		},
		createdAt:       now,
		trackingSince:   now,
		maxUnknownTime:  DefaultMaxUnknownTime,
		maxDivergedTime: DefaultMaxDivergedTime,
		closeCh:         make(chan struct{}),
	}
}

func (p *Peer) manifestFrameExceedsLimit(header message.Header) bool {
	limit := p.manifestPayloadLimit
	if limit == 0 {
		limit = DefaultMaxManifestPayload
	}
	return header.PayloadSize > limit || header.UncompressedSize > limit
}

func isInboundBulkFrame(header message.Header) bool {
	if header.MessageType == message.TypePing {
		return header.PayloadSize > 64*1024
	}
	return !message.IsKnownMessageType(header.MessageType) || message.MaxPayloadSizeForType(header.MessageType) > 64*1024
}

func inboundFrameReservation(header message.Header) int64 {
	if !isInboundBulkFrame(header) {
		return 0
	}
	size := int64(header.PayloadSize)
	if header.Compressed {
		size += int64(header.UncompressedSize)
	}
	return size
}

// dispatchEvent applies bounded backpressure to consensus and acquisition
// traffic and uses the best-effort event lane for other traffic. Closing the
// peer releases a read loop waiting for capacity.
func (p *Peer) dispatchEvent(evt Event) bool {
	if evt.Type == EventMessageReceived {
		evt.ReceivedAt = time.Now()
		// Status and transaction frames take different queues after dispatch.
		// Apply status and capture tracking while still in wire order.
		switch evt.MessageType {
		case message.TypeProposeLedger:
			evt.proposalTime = evt.ReceivedAt
			if p.proposalOffset != nil {
				evt.proposalTime = evt.proposalTime.Add(p.proposalOffset())
			}
		case message.TypeStatusChange:
			if p.prepareStatus != nil {
				evt.decodedStatus = p.prepareStatus(p, evt.Payload)
			}
		case message.TypeTransaction, message.TypeTransactions:
			evt.peerDiverged = p.Tracking() == PeerTrackingDiverged
		}
		switch describeMessage(evt.MessageType).lane {
		case laneManifests:
			if evt.charge == nil {
				evt.charge = newMessageCharge(p, evt.MessageType.String())
			}
			if p.manifestEnqueue != nil {
				msg := evt.inboundMessage()
				if evt.manifestCount == 0 {
					msg.SelectPeerCharge(resource.FeeUselessData(), "empty")
					_ = msg.Close()
					p.acknowledgeBootstrap()
					return true
				}
				if evt.manifestCount > message.ManifestFrameTargetEntries {
					msg.SelectPeerCharge(resource.FeeModerateBurdenPeer(), "oversize")
				}
				if p.manifestEnqueue(msg) {
					return true
				}
				_ = msg.Close()
				return false
			}
			if p.manifestMessages != nil {
				msg := evt.inboundMessage()
				select {
				case p.manifestMessages <- msg:
					return true
				case <-p.closeCh:
					_ = msg.Close()
					return false
				}
			}
		case laneConsensus:
			if p.consensusEvents != nil {
				return p.dispatchBackpressured(p.consensusEvents, evt)
			}
		case laneConsensusControl:
			if p.consensusControlEvents != nil {
				return p.dispatchBackpressured(p.consensusControlEvents, evt)
			}
		case laneAcquisition:
			if p.acquisitionEvents != nil {
				return p.dispatchBackpressured(p.acquisitionEvents, evt)
			}
		}
	}
	if p.events == nil {
		evt.release()
		return false
	}
	select {
	case p.events <- evt:
		return true
	default:
		evt.release()
		if p.droppedEvents != nil {
			p.droppedEvents.Add(1)
		}
		return false
	}
}

func (p *Peer) dispatchBackpressured(lane chan<- Event, evt Event) bool {
	select {
	case lane <- evt:
		return true
	case <-p.closeCh:
		evt.release()
		return false
	}
}

func (p *Peer) ID() PeerID {
	return p.id
}

func (p *Peer) Endpoint() Endpoint {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.endpoint
}

// RemoteIP is the IP from the actual TCP connection (not the self-reported header).
func (p *Peer) RemoteIP() string {
	p.mu.RLock()
	conn := p.conn
	p.mu.RUnlock()

	if conn == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
	if err != nil {
		return ""
	}
	return host
}

func (p *Peer) remoteEndpoint() (Endpoint, bool) {
	p.mu.RLock()
	conn := p.conn
	p.mu.RUnlock()

	if conn == nil {
		return Endpoint{}, false
	}
	endpoint, err := ParseEndpoint(conn.RemoteAddr().String())
	return endpoint, err == nil
}

// Inbound returns true if this is an inbound connection.
func (p *Peer) Inbound() bool {
	return p.inbound
}

// State returns the current connection state.
func (p *Peer) State() PeerState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.state
}

func (p *Peer) RemotePublicKey() *PublicKeyToken {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.remotePubKey == nil {
		return nil
	}
	key, err := NewPublicKeyToken(p.remotePubKey.Bytes())
	if err != nil {
		return nil
	}
	return key
}

// RemotePublicKeyBytes returns a copy of the peer's compressed node key.
func (p *Peer) RemotePublicKeyBytes() []byte {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.remotePubKey == nil {
		return nil
	}
	return p.remotePubKey.Bytes()
}

// RemotePublicKeyEncoded returns the peer's node public key in its canonical
// base58 representation.
func (p *Peer) RemotePublicKeyEncoded() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.remotePubKey == nil {
		return ""
	}
	return p.remotePubKey.Encode()
}

func (p *Peer) Capabilities() *PeerCapabilities {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.capabilities.clone()
}

// compressionNegotiated reports whether this connection agreed to use
// LZ4 compression. rippled enables it only when the local node has
// compression configured and the peer advertised it (Handshake.cpp's
// peerFeatureEnabled against config.COMPRESSION); a compressed frame
// outside that agreement is a protocol violation.
func (p *Peer) compressionNegotiated() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.handshakeCfg.EnableCompression &&
		p.capabilities != nil &&
		p.capabilities.SupportsCompression()
}

func (p *Peer) prepareOutboundFrame(data []byte) ([]byte, bool) {
	header, err := message.DecodeHeader(data)
	if err != nil {
		return data, false
	}

	wire := data
	if !header.Compressed && p.compressionNegotiated() {
		wire, _ = message.CompressFrameIfWorthwhile(data)
	}
	return wire, true
}

func (p *Peer) recordOutboundAccepted(data, wire []byte) {
	header, err := message.DecodeHeader(data)
	if err != nil {
		return
	}
	p.traffic.AddCount(outboundTrafficCategory(header, data), false, len(wire))
}

func (p *Peer) applyHandshakeExtras(x HandshakeExtras) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.serverDomain = x.ServerDomain
	p.networkID = x.NetworkID
	p.crawlPublic = x.CrawlPublic
	// PeerImp::getVersion (PeerImp.cpp:381-386) picks by direction.
	if p.inbound {
		p.userAgent = x.UserAgentHeader
	} else {
		p.userAgent = x.ServerHeader
	}
	if x.HasClosedLedger {
		p.closedLedger = x.ClosedLedger
		p.hasClosedLedger = true
	} else {
		p.closedLedger = [32]byte{}
		p.hasClosedLedger = false
	}
	if x.HasPreviousLedger {
		p.previousLedger = x.PreviousLedger
		p.hasPreviousLedger = true
	} else {
		p.previousLedger = [32]byte{}
		p.hasPreviousLedger = false
	}
}

// applyStatusChange handles inbound mtSTATUS_CHANGE updates.
// Mirrors rippled PeerImp.cpp:1812-1883: lostSync clears closed/previous
// ledger only; the (firstSeq, lastSeq) range is updated only when both
// fields are present, then clamped to (0,0) if either is zero or inverted.
//
// newStatus mirrors rippled's lastStatus copy and one-message inheritance:
// an absent status inherits the prior present value for publishing, while the
// stored message is replaced by the original absence.
//
// The lostSync early-return runs after the lastStatus write, so a
// lostSync update carrying a NewStatus still records it — but
// handleStatusChange returns before any publish (PeerImp.cpp:1830).
func (p *Peer) applyStatusChange(sc *message.StatusChange) message.NodeStatus {
	if sc == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	wireHadStatus := sc.HasNewStatus()
	effective := sc.NewStatus
	if !wireHadStatus && p.lastStatusSet {
		effective = p.lastStatus
		sc.NewStatus = effective
		sc.NewStatusSet = true
	}
	if wireHadStatus {
		p.lastStatus = effective
	} else {
		p.lastStatus = 0
	}
	p.lastStatusSet = wireHadStatus
	if sc.HasNewEvent() && sc.NewEvent == message.NodeEventLostSync {
		p.hasClosedLedger = false
		p.hasPreviousLedger = false
		p.closedLedger = [32]byte{}
		p.previousLedger = [32]byte{}
		return effective
	}
	if len(sc.LedgerHash) == 32 {
		copy(p.closedLedger[:], sc.LedgerHash)
		p.hasClosedLedger = true
		p.addLedgerLocked(p.closedLedger)
	} else {
		p.hasClosedLedger = false
		p.closedLedger = [32]byte{}
	}
	if len(sc.LedgerHashPrevious) == 32 {
		copy(p.previousLedger[:], sc.LedgerHashPrevious)
		p.hasPreviousLedger = true
		p.addLedgerLocked(p.previousLedger)
	} else {
		p.hasPreviousLedger = false
		p.previousLedger = [32]byte{}
	}
	if sc.FirstSeq == nil || sc.LastSeq == nil {
		return effective
	}
	if *sc.FirstSeq == 0 || *sc.LastSeq == 0 || *sc.LastSeq < *sc.FirstSeq {
		p.firstLedgerSeq = 0
		p.lastLedgerSeq = 0
	} else {
		p.firstLedgerSeq = *sc.FirstSeq
		p.lastLedgerSeq = *sc.LastSeq
	}
	return effective
}

func (p *Peer) Tracking() PeerTracking {
	return PeerTracking(p.tracking.Load())
}

// acceptEndpoints reports whether an inbound TMEndpoints frame from this
// peer may be processed now, arming the next window when it may. Mirrors
// rippled's per-slot whenAcceptEndpoints gate (PeerFinder secondsPerMessage):
// a frame arriving inside the window is rejected so one peer cannot stream
// endpoint announcements unbounded. Returns false as a silent drop (no
// charge), matching rippled.
func (p *Peer) acceptEndpoints() bool {
	now := time.Now()
	p.acceptEndpointsMu.Lock()
	defer p.acceptEndpointsMu.Unlock()
	if now.Before(p.whenAcceptEndpoints) {
		return false
	}
	p.whenAcceptEndpoints = now.Add(endpointsBroadcastInterval)
	return true
}

// CheckTracking mirrors rippled PeerImp::checkTracking (PeerImp.cpp:1986-2005).
func (p *Peer) CheckTracking(peerSeq, validSeq uint32) {
	if validSeq == 0 {
		return
	}
	var diff uint32
	if peerSeq > validSeq {
		diff = peerSeq - validSeq
	} else {
		diff = validSeq - peerSeq
	}
	if diff < convergedLedgerLimit {
		p.tracking.Store(int32(PeerTrackingConverged))
		return
	}
	if diff > divergedLedgerLimit {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.Tracking() != PeerTrackingDiverged {
			p.trackingSince = time.Now()
			p.tracking.Store(int32(PeerTrackingDiverged))
		}
	}
}

// notUseful reports whether an outbound peer has been off the network for too long.
func (p *Peer) notUseful(now time.Time) bool {
	if p.inbound {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	age := now.Sub(p.trackingSince)
	switch p.Tracking() {
	case PeerTrackingUnknown:
		return age > p.maxUnknownTime
	case PeerTrackingDiverged:
		return age > p.maxDivergedTime
	default:
		return false
	}
}

// CheckTrackingAgainst compares the peer's advertised ledger range to a
// quorum-validated sequence.
func (p *Peer) CheckTrackingAgainst(validSeq uint32) {
	p.mu.RLock()
	peerSeq := p.lastLedgerSeq
	p.mu.RUnlock()
	if peerSeq == 0 {
		return
	}
	p.CheckTracking(peerSeq, validSeq)
}

func (p *Peer) ServerDomain() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.serverDomain
}

// NetworkID reports the peer's reported Network-ID handshake header,
// or "" if the peer omitted it. Mirrors rippled PeerImp's
// headers_["Network-ID"] passthrough (PeerImp.cpp:411-412).
func (p *Peer) NetworkID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.networkID
}

// ProtocolVersion returns the negotiated peer-protocol token (e.g.
// "XRPL/2.2") captured during the handshake, or "" if unknown.
func (p *Peer) ProtocolVersion() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.protocolVersion
}

// ClosedLedger reports the peer's last closed-ledger hint, or ok=false.
func (p *Peer) ClosedLedger() ([32]byte, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.closedLedger, p.hasClosedLedger
}

// PreviousLedger reports the peer's previous-ledger hint, or ok=false.
func (p *Peer) PreviousLedger() ([32]byte, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.previousLedger, p.hasPreviousLedger
}

// maxRecentTxSets bounds recentTxSets, matching rippled's
// circular_buffer<uint256>{128}.
const maxRecentTxSets = 128

// AddTxSet records that the peer advertised tx-set root hash (tsHAVE).
// It reports whether the hash was inserted. Once the ring is full the
// oldest entry is evicted. Mirrors rippled PeerImp::onMessage(TMHaveTransactionSet).
func (p *Peer) AddTxSet(hash [32]byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if slices.Contains(p.recentTxSets, hash) {
		return false
	}
	if len(p.recentTxSets) >= maxRecentTxSets {
		p.recentTxSets = p.recentTxSets[1:]
	}
	p.recentTxSets = append(p.recentTxSets, hash)
	return true
}

// HasTxSet reports whether the peer has advertised tx-set root hash.
// Mirrors rippled PeerImp::hasTxSet.
func (p *Peer) HasTxSet(hash [32]byte) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Contains(p.recentTxSets, hash)
}

// maxRecentLedgers bounds recentLedgers, matching rippled's
// circular_buffer<uint256>{128}.
const maxRecentLedgers = 128

// addLedgerLocked records a ledger hash the peer advertised via a status
// change. Duplicates are ignored; the oldest entry is evicted past the cap.
// Mirrors rippled PeerImp::addLedger. The caller must hold p.mu.
func (p *Peer) addLedgerLocked(hash [32]byte) {
	if slices.Contains(p.recentLedgers, hash) {
		return
	}
	if len(p.recentLedgers) >= maxRecentLedgers {
		p.recentLedgers = p.recentLedgers[1:]
	}
	p.recentLedgers = append(p.recentLedgers, hash)
}

// AddLedger records a ledger hash the peer advertised, taking p.mu. The live
// path appends under the applyStatusChange lock via addLedgerLocked.
func (p *Peer) AddLedger(hash [32]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addLedgerLocked(hash)
}

// HasLedger reports whether the peer can serve ledger (hash, seq), mirroring
// rippled PeerImp::hasLedger: a converged peer whose advertised [first,last]
// range covers seq qualifies, OR the peer advertised hash among its recent
// ledgers. seq == 0 disables the range arm.
func (p *Peer) HasLedger(hash [32]byte, seq uint32) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if seq != 0 && p.Tracking() == PeerTrackingConverged &&
		p.firstLedgerSeq != 0 && seq >= p.firstLedgerSeq && seq <= p.lastLedgerSeq {
		return true
	}
	return slices.Contains(p.recentLedgers, hash)
}

// LedgerRange returns the peer's advertised (min, max) ledger sequence,
// or (0, 0) when no range has been advertised.
func (p *Peer) LedgerRange() (uint32, uint32) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.firstLedgerSeq, p.lastLedgerSeq
}

// LastStatus returns the peer's most recently advertised NodeStatus
// (rippled's last_status_.newstatus()). Returns 0 (nsUNKNOWN) when the
// peer has never sent a TMStatusChange with new_status, OR when the
// most recent TMStatusChange omitted new_status — both cases drop the
// stored value, mirroring rippled's `last_status_ = *m;` overwrite at
// PeerImp.cpp:1802 / 1807. This is what the `peers` RPC's
// `if (last_status.has_newstatus())` gate (PeerImp.cpp:463) reads;
// the per-event pubPeerStatus inheritance is a separate path that
// flows through applyStatusChange's return value.
func (p *Peer) LastStatus() message.NodeStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lastStatus
}

func (p *Peer) Connect(ctx context.Context, cfg PeerConfig) error {
	p.mu.Lock()
	if p.state != PeerStateDisconnected {
		p.mu.Unlock()
		return ErrAlreadyConnected
	}
	p.state = PeerStateConnecting
	p.mu.Unlock()

	if cfg.PeerTLSConfig == nil {
		p.setState(PeerStateDisconnected)
		return errors.New("peer.Connect: PeerTLSConfig required")
	}

	addr := p.endpoint.String()

	dialer := &net.Dialer{Timeout: DefaultConnectTimeout}
	tcpConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		p.setState(PeerStateDisconnected)
		return NewEndpointError(p.endpoint, "connect", err)
	}

	tlsConn, err := peertls.Client(tcpConn, cfg.PeerTLSConfig)
	if err != nil {
		tcpConn.Close()
		p.setState(PeerStateDisconnected)
		return NewHandshakeError(p.endpoint, "tls_setup", err)
	}
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		tlsConn.Close()
		p.setState(PeerStateDisconnected)
		return NewHandshakeError(p.endpoint, "tls", err)
	}

	p.mu.Lock()
	p.conn = tlsConn
	p.mu.Unlock()

	if err := p.performHandshake(ctx, tlsConn); err != nil {
		tlsConn.Close()
		p.setState(PeerStateDisconnected)
		return err
	}

	p.setState(PeerStateConnected)
	return nil
}

// AcceptConnection assigns conn to an inbound peer. Returns
// ErrAlreadyConnected if a Connect or earlier Accept is in flight.
func (p *Peer) AcceptConnection(conn net.Conn) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != PeerStateDisconnected {
		return ErrAlreadyConnected
	}
	p.conn = conn
	p.state = PeerStateConnecting
	return nil
}

func (p *Peer) performHandshake(ctx context.Context, tlsConn peertls.PeerConn) error {
	sharedValue, err := tlsConn.SharedValue()
	if err != nil {
		return NewHandshakeError(p.endpoint, "shared_value", err)
	}

	req, err := BuildHandshakeRequest(p.identity, sharedValue, p.handshakeCfg)
	if err != nil {
		return NewHandshakeError(p.endpoint, "build_request", err)
	}

	if peerIP := tcpRemoteIP(tlsConn); peerIP != nil {
		addAddressHeaders(req.Header, p.handshakeCfg, peerIP)
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(DefaultHandshakeTimeout)
	}
	if err := tlsConn.SetDeadline(deadline); err != nil {
		return NewHandshakeError(p.endpoint, "set_deadline", err)
	}
	defer func() { _ = tlsConn.SetDeadline(time.Time{}) }()

	if err := WriteRawHandshakeRequest(tlsConn, req); err != nil {
		return NewHandshakeError(p.endpoint, "send_request", err)
	}

	p.mu.Lock()
	p.bufReader = bufio.NewReader(tlsConn)
	p.mu.Unlock()

	resp, err := http.ReadResponse(p.bufReader, req)
	if err != nil {
		return NewHandshakeError(p.endpoint, "read_response", err)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, redirectBodyLimit))
		resp.Body.Close()
		if resp.StatusCode == http.StatusServiceUnavailable {
			p.ingestRedirect(body)
		}
		return NewHandshakeError(p.endpoint, "verify",
			fmt.Errorf("%w: got status %d, headers: %v, body: %s",
				ErrInvalidHandshake, resp.StatusCode, resp.Header, string(body)))
	}
	if err := validateHandshakeResponse(resp); err != nil {
		resp.Body.Close()
		return NewHandshakeError(p.endpoint, "validate_envelope", err)
	}
	resp.Body.Close()

	// Server-Domain check runs first (rippled verify order).
	if _, err := ValidateServerDomain(resp.Header); err != nil {
		return NewHandshakeError(p.endpoint, "verify_extras", err)
	}

	peerPubKey, err := VerifyPeerHandshake(
		resp.Header,
		sharedValue,
		p.identity.EncodedPublicKey(),
		p.handshakeCfg,
	)
	if err != nil {
		return NewHandshakeError(p.endpoint, "verify", err)
	}
	p.mu.Lock()
	p.remotePubKey = peerPubKey
	p.mu.Unlock()

	caps := NewPeerCapabilities()
	caps.Features = ParseProtocolCtlFeatures(resp.Header)
	protocol := VerifyOutboundProtocolVersion(resp.Header.Get(HeaderUpgrade))
	if protocol == "" {
		return NewHandshakeError(p.endpoint, "verify",
			fmt.Errorf("%w: unable to negotiate protocol version (server replied %q)",
				ErrInvalidHandshake, resp.Header.Get(HeaderUpgrade)))
	}
	p.mu.Lock()
	p.capabilities = caps
	p.protocolVersion = protocol
	p.mu.Unlock()

	extras, err := ParseHandshakeExtras(
		resp.Header,
		p.handshakeCfg.PublicIP,
		tcpRemoteIP(tlsConn),
	)
	if err != nil {
		return NewHandshakeError(p.endpoint, "verify_extras", err)
	}
	p.applyHandshakeExtras(extras)

	return nil
}

func tcpRemoteIP(conn net.Conn) net.IP {
	addr, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
		if err != nil {
			return nil
		}
		return net.ParseIP(host)
	}
	return addr.IP
}

// Run starts read/write/ping loops and blocks until all three have
// returned. The first loop to error (or ctx cancellation) triggers
// Close, which fans the shutdown out to the others via the closed
// conn and closeCh; runWG.Wait ensures a fully-quiesced peer before
// return so a slow OS-level close cannot leak goroutines past the
// caller's cleanup.
type peerRunLoop uint8

const (
	peerReadLoop peerRunLoop = iota
	peerWriteLoop
	peerPingLoop
)

func (l peerRunLoop) String() string {
	switch l {
	case peerReadLoop:
		return "read"
	case peerWriteLoop:
		return "write"
	case peerPingLoop:
		return "ping"
	default:
		return "unknown"
	}
}

type peerRunResult struct {
	loop peerRunLoop
	err  error
}

func (p *Peer) runWorker(loop peerRunLoop, worker func() error) (result peerRunResult) {
	result.loop = loop
	defer func() {
		if recovered := recover(); recovered != nil {
			result.err = fmt.Errorf("peer %d %s worker panic: %v", p.id, loop, recovered)
			slog.Error("peer worker panicked",
				"t", "Peer", "peer", p.id, "endpoint", p.endpoint.String(),
				"worker", loop.String(), "panic", recovered, "stack", string(debug.Stack()))
		}
	}()
	result.err = worker()
	return result
}

func (p *Peer) Run(ctx context.Context) error {
	return p.run(ctx, p.readLoop, p.writeLoop, p.pingLoop)
}

func (p *Peer) run(
	ctx context.Context,
	read, write, ping func(context.Context) error,
) error {
	p.mu.RLock()
	if p.state != PeerStateConnected {
		p.mu.RUnlock()
		return ErrConnectionClosed
	}
	p.mu.RUnlock()

	errCh := make(chan peerRunResult, 3)

	p.runWG.Add(3)
	go func() {
		defer p.runWG.Done()
		errCh <- p.runWorker(peerReadLoop, func() error { return read(ctx) })
	}()

	go func() {
		defer p.runWG.Done()
		errCh <- p.runWorker(peerWriteLoop, func() error { return write(ctx) })
	}()

	go func() {
		defer p.runWG.Done()
		errCh <- p.runWorker(peerPingLoop, func() error { return ping(ctx) })
	}()

	var runErr error
	select {
	case <-ctx.Done():
		runErr = ctx.Err()
	case err := <-p.outbound.fatalSignal():
		runErr = err
	case result := <-errCh:
		runErr = result.err
	}
	if errors.Is(runErr, io.EOF) && p.beginGracefulClose() {
		p.mu.RLock()
		conn := p.conn
		p.mu.RUnlock()
		if tlsConn, ok := conn.(peertls.GracefulConn); ok {
			// The queue is bounded and writeLoop applies a size-aware deadline to
			// every accepted frame; a shorter aggregate cap can discard valid data.
			drainErr := p.waitOutboundDrain(ctx, context.Background(), errCh)
			if drainErr != nil {
				runErr = fmt.Errorf("peer graceful drain: %w", drainErr)
			} else {
				shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), gracefulShutdownTimeout)
				if err := tlsConn.ShutdownContext(shutdownCtx); err != nil {
					runErr = fmt.Errorf("peer TLS shutdown: %w", err)
				}
				cancelShutdown()
			}
		}
	}
	p.Close()
	p.runWG.Wait()
	return runErr
}

func discardMessagePayload(r io.Reader, header message.Header) error {
	n, err := io.CopyBuffer(
		io.Discard,
		io.LimitReader(r, int64(header.PayloadSize)),
		make([]byte, manifestSpoolBufferSize),
	)
	if err != nil {
		return fmt.Errorf("failed to read payload: %w", err)
	}
	if n != int64(header.PayloadSize) {
		return fmt.Errorf("failed to read payload: got %d, want %d: %w",
			n, header.PayloadSize, io.ErrUnexpectedEOF)
	}
	return nil
}

func (p *Peer) rejectFrameHeader(header message.Header, oversized bool) bool {
	switch {
	case !message.IsKnownMessageType(header.MessageType):
		p.Charge(resource.FeeUselessData(), "unknown type")
	case header.MessageType == message.TypeCluster && (p.clusterMember == nil || !p.clusterMember()):
		p.Charge(resource.FeeUselessData(), "cluster message from non-member")
	case oversized:
		p.chargeRejectedFrame(header.MessageType, resource.FeeUselessData(), "oversized message")
	case header.MessageType == message.TypeManifests && p.manifestFrameExceedsLimit(header):
		p.Charge(resource.FeeTrivialPeer(), "manifest exceeds configured size")
	default:
		return false
	}
	return true
}

func (p *Peer) readLoop(ctx context.Context) error {
	var outstandingManifest <-chan struct{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.closeCh:
			return nil
		default:
		}

		p.mu.RLock()
		reader := p.bufReader
		conn := p.conn
		p.mu.RUnlock()

		if reader == nil {
			return ErrConnectionClosed
		}

		frameReader := p.newFrameProgressReader(reader, conn)
		header, err := message.ReadHeader(frameReader)
		var typeLimit *message.TypeSizeError
		if errors.As(err, &typeLimit) {
			header, err = &typeLimit.Header, nil
		}
		if err == nil && header.Compressed && !p.compressionNegotiated() {
			p.chargeMalformedFrame()
			frameReader.finish(false, p.readPolicy.now())
			return errCompressionUnnegotiated
		}
		if err == nil && p.rejectFrameHeader(*header, typeLimit != nil) {
			_ = frameReader.setHeader(*header)
			discardErr := discardMessagePayload(frameReader, *header)
			now := p.readPolicy.now()
			if discardErr == nil && !frameReader.deadline.IsZero() && !now.Before(frameReader.deadline) {
				discardErr = ErrFrameReadTooSlow
			}
			frameReader.finish(discardErr == nil, now)
			if discardErr != nil {
				if p.closed.Load() {
					return nil
				}
				return frameReader.failure(discardErr, now)
			}
			p.metrics.recv.addMessage(uint64(header.TotalSize()))
			continue
		}
		if err == nil &&
			header.MessageType == message.TypeManifests &&
			p.manifestSpoolDir != "" &&
			(header.PayloadSize > manifestSpoolThreshold || header.UncompressedSize > manifestSpoolThreshold) {
			if outstandingManifest != nil {
				select {
				case <-outstandingManifest:
					outstandingManifest = nil
				case <-ctx.Done():
					frameReader.finish(false, p.readPolicy.now())
					return ctx.Err()
				case <-p.closeCh:
					frameReader.finish(false, p.readPolicy.now())
					return nil
				}
			}

			frameReader.startedAt = p.readPolicy.now()
			_ = frameReader.setHeader(*header)
			manifestFrame, spoolErr := spoolManifestFrame(
				ctx,
				p.closeCh,
				frameReader,
				*header,
				p.inboundReadBudget,
				p.manifestSpoolDir,
			)
			now := p.readPolicy.now()
			if spoolErr == nil && !frameReader.deadline.IsZero() && !now.Before(frameReader.deadline) {
				spoolErr = ErrFrameReadTooSlow
			}
			frameReader.finish(spoolErr == nil, now)
			if spoolErr != nil {
				if p.closed.Load() {
					return nil
				}
				return frameReader.failure(
					normalizeManifestSpoolReadError(spoolErr, frameReader.budgetDeadlineArmed),
					now,
				)
			}

			payloadWireSize := uint64(header.PayloadSize)
			headerSize := uint64(message.HeaderSizeUncompressed)
			if header.Compressed {
				headerSize = message.HeaderSizeCompressed
			}
			p.metrics.recv.addMessage(payloadWireSize + headerSize)
			admissionErr := manifestFrame.admit(ctx)
			if admissionErr != nil {
				_ = manifestFrame.Close()
				if p.closed.Load() {
					return nil
				}
				now = p.readPolicy.now()
				if errors.Is(admissionErr, context.Canceled) || errors.Is(admissionErr, context.DeadlineExceeded) {
					return admissionErr
				}
				var limitErr *message.WireLimitError
				if errors.As(admissionErr, &limitErr) && !limitErr.Unverified() {
					p.Charge(resource.FeeInvalidData(), "wire-invalid")
					continue
				}
				var localSpoolErr *manifestSpoolLocalError
				if errors.As(admissionErr, &localSpoolErr) {
					if p.onBootstrapReady != nil {
						return frameReader.failure(admissionErr, now)
					}
					continue
				}
				p.chargeMalformedFrame()
				return frameReader.failure(
					fmt.Errorf("manifest spool admission failed: %w", admissionErr),
					now,
				)
			}
			p.bootstrapManifest.Store(true)
			p.traffic.AddCount(CategoryManifests, true, int(payloadWireSize))

			delivered := p.dispatchEvent(Event{
				Type:          EventMessageReceived,
				PeerID:        p.id,
				MessageType:   header.MessageType,
				ManifestFrame: manifestFrame,
				manifestCount: manifestFrame.entryCount,
				WireSize:      payloadWireSize,
			})
			if !delivered {
				_ = manifestFrame.Close()
				if p.onBootstrapReady != nil {
					return errBootstrapManifestDropped
				}
				continue
			}
			outstandingManifest = manifestFrame.completion()
			if p.onBootstrapReady != nil {
				p.bootstrapManifestPending.Store(true)
			}
			continue
		}

		var retainedReservation int64
		if err == nil {
			if p.inboundReadBudget != nil {
				reservation := inboundFrameReservation(*header)
				if acquireErr := p.inboundReadBudget.acquire(ctx, p.closeCh, reservation); acquireErr != nil {
					err = acquireErr
				} else {
					retainedReservation = reservation
					frameReader.startedAt = p.readPolicy.now()
				}
			}
			if err == nil {
				_ = frameReader.setHeader(*header)
			}
		}
		releaseRetainedReservation := func() {
			if retainedReservation > 0 {
				p.inboundReadBudget.release(retainedReservation)
				retainedReservation = 0
			}
		}
		var payload []byte
		if err == nil {
			payload, err = message.ReadPayload(frameReader, *header)
		}
		now := p.readPolicy.now()
		if err == nil && !frameReader.deadline.IsZero() && !now.Before(frameReader.deadline) {
			err = ErrFrameReadTooSlow
		}
		frameReader.finish(err == nil, now)
		if err != nil {
			releaseRetainedReservation()
			if p.closed.Load() {
				return nil
			}
			if errors.Is(err, ErrFrameReadTooSlow) {
				return frameReader.failure(ErrFrameReadTooSlow, now)
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if frameReader.budgetDeadlineArmed {
					return frameReader.failure(ErrFrameReadTooSlow, now)
				}
				return frameReader.failure(ErrReadIdle, now)
			}
			if isMalformedFrame(err) {
				p.chargeMalformedFrame()
			}
			return frameReader.failure(err, now)
		}

		// Account wire bytes (header + on-the-wire payload, before
		// decompression) — matches rippled metrics_.recv.add_message at
		// PeerImp.cpp:911 which uses bytes_transferred from the socket.
		// payloadWireSize excludes the header, matching rippled's
		// header.payload_wire_size used for the tx_reduce_relay metrics.
		payloadWireSize := uint64(len(payload))
		wireBytes := payloadWireSize
		if header.Compressed {
			wireBytes += message.HeaderSizeCompressed
		} else {
			wireBytes += message.HeaderSizeUncompressed
		}
		p.metrics.recv.addMessage(wireBytes)

		if header.Compressed {
			payload, err = message.DecompressLZ4(payload, int(header.UncompressedSize))
			if err != nil {
				releaseRetainedReservation()
				p.chargeMalformedFrame()
				return frameReader.failure(fmt.Errorf("decompress-lz4 failed: %w", err), now)
			}
			if retainedReservation > 0 {
				p.inboundReadBudget.release(int64(header.PayloadSize))
				retainedReservation -= int64(header.PayloadSize)
			}
		}
		var decodedEndpoints *message.Endpoints
		var manifestCount int
		var txSetRequested bool
		if header.MessageType == message.TypeEndpoints {
			decodedEndpoints, err = message.DecodeEndpointsForPeer(payload)
		} else if header.MessageType == message.TypeManifests {
			manifestCount, err = message.ManifestCount(payload)
		} else if header.MessageType == message.TypeLedgerData {
			var hash []byte
			hash, err = message.ValidateLedgerData(payload)
			if hash != nil {
				txSetRequested = p.takeTxSetRequest([32]byte(hash))
			}
		} else {
			err = message.ValidatePayload(header.MessageType, payload)
		}
		if err != nil {
			var limitErr *message.WireLimitError
			if !errors.As(err, &limitErr) || limitErr.Unverified() {
				releaseRetainedReservation()
				p.chargeMalformedFrame()
				return frameReader.failure(err, now)
			}
			p.traffic.AddCount(p.inboundCategory(header.MessageType, payload), true, int(payloadWireSize))
			reason := wirePreflightChargeReason(err)
			p.chargeRejectedFrame(header.MessageType, chargeForReason(reason), reason)
			releaseRetainedReservation()
			continue
		}
		if header.MessageType == message.TypeManifests {
			p.bootstrapManifest.Store(true)
		}
		p.traffic.AddCount(p.inboundCategory(header.MessageType, payload), true, int(payloadWireSize))

		delivered := p.dispatchEvent(Event{
			Type:             EventMessageReceived,
			PeerID:           p.id,
			MessageType:      header.MessageType,
			Payload:          payload,
			WireSize:         payloadWireSize,
			decodedEndpoints: decodedEndpoints,
			txSetRequested:   txSetRequested,
			manifestCount:    manifestCount,
			reservation:      newInboundReservation(p.inboundReadBudget, retainedReservation),
		})
		retainedReservation = 0
		if !delivered && header.MessageType == message.TypeManifests && p.onBootstrapReady != nil {
			return errBootstrapManifestDropped
		}
		if delivered && header.MessageType == message.TypeManifests && p.onBootstrapReady != nil {
			p.bootstrapManifestPending.Store(true)
		}
	}
}

func (p *Peer) acknowledgeBootstrap() {
	if p.onBootstrapReady == nil {
		return
	}
	p.bootstrapReadyOnce.Do(p.onBootstrapReady)
}

func (p *Peer) writeLoop(ctx context.Context) error {
	for {
		token, err := p.outbound.next(ctx)
		if err != nil {
			return err
		}
		data := token.data
		p.mu.RLock()
		conn := p.conn
		p.mu.RUnlock()

		if conn == nil {
			p.completeOutbound(token, ErrConnectionClosed)
			return ErrConnectionClosed
		}

		wire := data
		compressionEnabled := p.compressionNegotiated()
		header, headerErr := message.DecodeHeader(data)
		if headerErr == nil && header.Compressed {
			if !compressionEnabled {
				p.completeOutbound(token, errCompressionUnnegotiated)
				return errCompressionUnnegotiated
			}
		}

		if err := conn.SetWriteDeadline(time.Now().Add(p.frameReadBudget(uint32(len(wire))))); err != nil {
			p.completeOutbound(token, err)
			return err
		}
		n, err := writeComplete(conn, wire)
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			err = ErrWriteIdle
		}
		if err == nil {
			p.metrics.sent.addMessage(uint64(n))
		}
		p.completeOutbound(token, err)
		if err != nil {
			return err
		}
	}
}

func (p *Peer) completeOutbound(token outboundToken, writeErr error) {
	if writeErr != nil {
		p.outboundErrMu.Lock()
		if p.outboundErr == nil {
			p.outboundErr = writeErr
		}
		p.outboundErrMu.Unlock()
	}
	p.outbound.complete(token)
	select {
	case p.outboundProgress <- struct{}{}:
	default:
	}
}

func (p *Peer) outboundWriteError() error {
	p.outboundErrMu.Lock()
	defer p.outboundErrMu.Unlock()
	return p.outboundErr
}

func (p *Peer) beginGracefulClose() bool {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	if p.closed.Load() {
		return false
	}
	p.setState(PeerStateClosing)
	p.gracefulClosing = true
	return true
}

func (p *Peer) waitOutboundDrain(
	runCtx, shutdownCtx context.Context,
	runResults <-chan peerRunResult,
) error {
	for {
		if err := p.outboundWriteError(); err != nil {
			return err
		}
		if p.outbound.snapshot().TotalFrames == 0 {
			// The writer records its error before removing the final frame.
			return p.outboundWriteError()
		}
		select {
		case <-runCtx.Done():
			return runCtx.Err()
		case <-shutdownCtx.Done():
			return shutdownCtx.Err()
		case <-p.closeCh:
			return ErrConnectionClosed
		case result := <-runResults:
			if result.loop == peerPingLoop && errors.Is(result.err, ErrConnectionClosed) {
				continue
			}
			if result.err != nil {
				return result.err
			}
		case <-p.outboundProgress:
		}
	}
}

func writeComplete(conn net.Conn, data []byte) (int, error) {
	written := 0
	for written < len(data) {
		n, err := conn.Write(data[written:])
		if n > 0 {
			written += n
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrNoProgress
		}
	}
	return written, nil
}

func (p *Peer) pingLoop(ctx context.Context) error {
	// First probe at t≈pingTimeout matches rippled's setTimer+onTimer
	// envelope (PeerImp.cpp:61,690-748): disconnect-on-silence at
	// t≈2*pingTimeout.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.closeCh:
		return nil
	case <-time.After(pingTimeout):
	}

	if err := p.runPingTick(time.Now()); err != nil {
		return err
	}

	ticker := time.NewTicker(pingProbeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.closeCh:
			return nil
		case <-ticker.C:
			if err := p.runPingTick(time.Now()); err != nil {
				return err
			}
		}
	}
}

func (p *Peer) runPingTick(now time.Time) error {
	timeoutSeq, age, stale, deferred := p.pingTimeoutStatus(now, pingTimeout)
	// Probe at rippled's 60s peerTimerInterval cadence; the finer 15s tick
	// serves only the stale-ping check below. Peers charge
	// every ping, so probing faster inflates our resource cost at each peer.
	probeDue := p.lastPingProbe.IsZero() || now.Sub(p.lastPingProbe) >= pingTimeout
	if probeDue {
		p.lastPingProbe = now
		if p.SendQueueLen() < targetSendQueue {
			p.largeSendQ.Store(0)
		} else if intervals := p.largeSendQ.Add(1); intervals > sendqIntervals {
			slog.Warn("peer large send queue",
				"t", "Peer", "peer", p.id,
				"endpoint", p.endpoint.String(),
				"intervals", intervals,
			)
			return ErrLargeSendQueue
		}
		if p.notUseful(now) {
			return ErrPeerNotUseful
		}
	}
	if stale {
		slog.Warn("peer ping timeout",
			"t", "Peer", "peer", p.id,
			"endpoint", p.endpoint.String(),
			"seq", timeoutSeq, "age", age,
		)
		return ErrPingTimeout
	}
	if !probeDue || deferred {
		return nil
	}
	seq := uint32(now.UnixMilli())
	ping := &message.Ping{
		PType: message.PingTypePing,
		Seq:   seq,
	}
	wireMsg, err := message.EncodeFrame(ping)
	if err != nil {
		return nil
	}
	if err := p.Send(wireMsg); err != nil {
		if errors.Is(err, ErrSendBufferFull) {
			return nil
		}
		return err
	}
	p.recordPingSent(seq, now)
	return nil
}

const (
	// pingTimeout: disconnect when the oldest unanswered ping reaches
	// this age, and the cold-start delay before pingLoop's first
	// probe. Mirrors rippled's peerTimerInterval (PeerImp.cpp:61) and
	// the fail("Ping Timeout") branch at PeerImp.cpp:731-736.
	pingTimeout             = 60 * time.Second
	gracefulShutdownTimeout = pingTimeout
	// pingProbeInterval: cadence after the first probe. Finer than
	// rippled's 60s peerTimerInterval; OnPong's sweep coalesces
	// concurrent in-flight pings so the disconnect criterion stays
	// "no pong for ≥pingTimeout".
	pingProbeInterval = 15 * time.Second
	// pingInFlightTTL bounds map growth between successful pongs. Set
	// equal to pingTimeout so recordPingSent's GC sweep cannot evict
	// an entry that pingTimeoutStatus would still treat as live: any
	// entry with age < pingTimeout has age < pingInFlightTTL and is
	// retained, while stale entries (age >= pingTimeout) trigger the
	// disconnect on this tick before a future tick's GC could mask
	// them. Any TTL smaller than pingTimeout would silently shrink
	// the disconnect window.
	pingInFlightTTL  = pingTimeout
	pingsInFlightCap = 16
	// Tuning::sendqIntervals (PeerImp.cpp:705 + Tuning.h).
	sendqIntervals = 4
	// targetSendQueue is rippled's retained-frame pressure threshold.
	targetSendQueue = 128
	// readIdleDeadline: belt-and-braces backstop to ErrPingTimeout for
	// a peer that completes the handshake then goes silent. Set above
	// pingTimeout so the existing disconnect path stays primary.
	readIdleDeadline = pingTimeout + 5*time.Second
	// minimumFrameReadRate bounds how long a claimed payload allocation
	// may remain pinned while still allowing bulk frames to take several
	// minutes. The idle allowance is added once as burst tolerance.
	minimumFrameReadRate int64 = 256 * 1024
)

func (p *Peer) pingTimeoutStatus(now time.Time, threshold time.Duration) (seq uint32, age time.Duration, stale, deferred bool) {
	p.readProgressMu.RLock()
	p.latencyMu.RLock()
	var (
		oldestSeq  uint32
		oldestPing pingInFlight
		have       bool
	)
	for s, ping := range p.pingsInFlight {
		if !have || ping.sentAt.Before(oldestPing.sentAt) {
			oldestSeq = s
			oldestPing = ping
			have = true
		}
	}
	progress := p.readProgress
	p.latencyMu.RUnlock()
	p.readProgressMu.RUnlock()
	if !have {
		return 0, 0, false, false
	}
	age = now.Sub(oldestPing.sentAt)
	if age < threshold {
		return 0, 0, false, false
	}
	if now.Before(oldestPing.deferUntil) ||
		p.frameProgressBlocksPing(progress, oldestPing, now) {
		return oldestSeq, age, false, true
	}
	return oldestSeq, age, true, false
}

func (p *Peer) recordPingSent(seq uint32, sentAt time.Time) {
	p.readProgressMu.RLock()
	p.latencyMu.Lock()
	defer func() {
		p.latencyMu.Unlock()
		p.readProgressMu.RUnlock()
	}()
	cutoff := sentAt.Add(-pingInFlightTTL)
	for k, ping := range p.pingsInFlight {
		if ping.sentAt.Before(cutoff) {
			delete(p.pingsInFlight, k)
		}
	}
	if len(p.pingsInFlight) >= pingsInFlightCap {
		var (
			oldestKey  uint32
			oldestTime time.Time
			haveOldest bool
		)
		for k, ping := range p.pingsInFlight {
			if !haveOldest || ping.sentAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = ping.sentAt
				haveOldest = true
			}
		}
		if haveOldest {
			delete(p.pingsInFlight, oldestKey)
		}
	}
	p.pingsInFlight[seq] = pingInFlight{
		sentAt:           sentAt,
		progressDeadline: sentAt.Add(p.frameReadBudget(message.MaxMessageSize)),
	}
}

// roundMillisHalfEven rounds d to the nearest millisecond, breaking
// ties toward the even multiple — mirrors C++ std::chrono::round.
func roundMillisHalfEven(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	const ms = int64(time.Millisecond)
	n := int64(d)
	q, r := n/ms, n%ms
	if r > ms/2 || (r == ms/2 && q%2 != 0) {
		q++
	}
	return time.Duration(q) * time.Millisecond
}

// OnPong correlates a Pong with the matching Ping by seq and updates
// the EWMA-smoothed latency. Mirrors PeerImp::onMessage(TMPing)
// (PeerImp.cpp:1099-1118): rtt is rounded to ms, then smoothed at ms
// granularity via latency = (latency*7 + rtt) / 8.
//
// A matching pong also evicts every pending entry sent at-or-before
// the matched send-time. Rippled keeps a single in-flight ping
// (PeerImp.h:115 `std::optional<uint32_t> lastPingSeq_`), so its 60s
// ping-timeout fires only when the most-recent cycle goes
// unanswered. go-xrpl ticks at 15s and may queue several pings while
// a pong is in transit; without this sweep, a peer that drops one
// ping per 60s window but otherwise responds promptly would be
// evicted by pingTimeoutStatus's oldest-wins check, while rippled
// would keep it. Clearing older entries makes the disconnect
// criterion "no pong for ≥pingTimeout" instead of "any single ping
// ≥pingTimeout old", matching rippled's single-cycle semantics.
func (p *Peer) OnPong(seq uint32, receivedAt time.Time) {
	p.latencyMu.Lock()
	defer p.latencyMu.Unlock()
	ping, ok := p.pingsInFlight[seq]
	if !ok {
		return
	}
	delete(p.pingsInFlight, seq)
	for s, pending := range p.pingsInFlight {
		if !pending.sentAt.After(ping.sentAt) {
			delete(p.pingsInFlight, s)
		}
	}
	rtt := roundMillisHalfEven(receivedAt.Sub(ping.sentAt))
	if !p.hasLatency {
		p.latency = rtt
		p.hasLatency = true
		return
	}
	prev := int64(p.latency / time.Millisecond)
	sample := int64(rtt / time.Millisecond)
	p.latency = time.Duration((prev*7+sample)/8) * time.Millisecond
}

func (p *Peer) Latency() (time.Duration, bool) {
	p.latencyMu.RLock()
	defer p.latencyMu.RUnlock()
	return p.latency, p.hasLatency
}

// maxSquelchesPerPeer bounds memory under adversarial input. Existing
// entries can still be refreshed once the cap is hit.
const maxSquelchesPerPeer = 1000

// AddSquelch removes any existing entry and charges the peer for an invalid duration.
// Refusing a new key at capacity carries no charge.
func (p *Peer) AddSquelch(validator []byte, duration time.Duration) bool {
	ok, reason := p.addSquelch(validator, duration)
	if !ok && reason != "" {
		p.IncBadData(reason)
	}
	return ok
}

func (p *Peer) addSquelch(validator []byte, duration time.Duration) (bool, string) {
	if duration < MinUnsquelchExpire || duration > MaxUnsquelchExpirePeers {
		p.RemoveSquelch(validator)
		return false, "squelch-duration"
	}
	key := string(validator)
	now := time.Now()
	p.squelchMu.Lock()
	_, exists := p.squelchMap[key]
	if !exists && len(p.squelchMap) >= maxSquelchesPerPeer {
		// Retired validator keys may never reach the send path that expires them.
		for k, deadline := range p.squelchMap {
			if !deadline.After(now) {
				delete(p.squelchMap, k)
			}
		}
	}
	full := !exists && len(p.squelchMap) >= maxSquelchesPerPeer
	if !full {
		p.squelchMap[key] = now.Add(duration)
	}
	p.squelchMu.Unlock()
	if full {
		return false, ""
	}
	return true, ""
}

// attachUsage wires this peer's resource.Consumer and the
// onDropDisconnect hook. Re-attaching releases the prior Consumer so
// the Manager's refcount stays balanced.
func (p *Peer) attachUsage(c *resource.Consumer, onDrop func()) {
	// Info takes usageMu under mu, so read the key before taking usageMu.
	publicKey := p.RemotePublicKeyEncoded()
	p.usageMu.Lock()
	defer p.usageMu.Unlock()
	if p.usage != nil {
		p.usage.Release()
	}
	if c != nil {
		c.SetPublicKey(publicKey)
	}
	p.usage = c
	p.usageReleased = false
	p.onDropDisconnect = onDrop
	p.chargeDropFired.Store(false)
}

func (p *Peer) releaseUsage() {
	p.usageMu.Lock()
	defer p.usageMu.Unlock()
	if p.usage != nil {
		p.usage.Release()
		p.usage = nil
	}
	p.onDropDisconnect = nil
	p.usageReleased = true
}

// inboundCategory is the traffic category for a received message. Any peer
// can send a cluster message, so one from outside the cluster counts as
// unknown, leaving the cluster category to traffic between members.
func (p *Peer) inboundCategory(msgType message.MessageType, payload []byte) TrafficCategory {
	category := categorizeMessagePayload(msgType, payload, true)
	if category == CategoryCluster && (p.clusterMember == nil || !p.clusterMember()) {
		return CategoryUnknown
	}
	return category
}

func (p *Peer) resourceGossipOrigin(name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.clusterOriginSet {
		p.clusterOrigin = name
		p.clusterOriginSet = true
	}
	return p.clusterOrigin
}

func (p *Peer) usageHandle() *resource.Consumer {
	p.usageMu.RLock()
	c := p.usage
	released := p.usageReleased
	p.usageMu.RUnlock()
	if c != nil {
		return c
	}
	if released {
		return nil
	}
	// Tests and embedded usages that construct a Peer outside the
	// addPeerWithUsage path still need IncBadData / Charge to work. Lazily
	// create a private Manager-backed Consumer so the bad-data path
	// stays self-contained instead of silently no-op'ing. Production
	// addPeerWithUsage attaches a real Consumer before this fallback can fire.
	//
	// The lazily-created Manager is NOT Started — its PeriodicActivity
	// goroutine never runs, so inactive entries are not aged out. That
	// is fine for the test-only callers this branch serves (the
	// Manager is GCed when the Peer goes out of scope), but means the
	// fallback must not be relied on for production paths.
	p.usageMu.Lock()
	defer p.usageMu.Unlock()
	if p.usageReleased {
		return nil
	}
	if p.usage != nil {
		return p.usage
	}
	rm := resource.NewManager(nil, nil)
	p.usage = rm.NewInboundEndpoint(p.endpoint.String())
	if p.onDropDisconnect == nil {
		p.onDropDisconnect = func() {}
	}
	return p.usage
}

// Charge applies fee to this peer's Consumer and tears the peer down on Drop.
func (p *Peer) Charge(fee resource.Charge, context string) resource.Disposition {
	c := p.usageHandle()
	if c == nil {
		return resource.Ok
	}
	d := c.Charge(fee, context)
	if d == resource.Drop && c.Disconnect() {
		// CAS-gate the metric + log so concurrent Charge callers that
		// each observe Drop only count one disconnect per peer.
		if p.chargeDropFired.CompareAndSwap(false, true) {
			slog.Warn("peer disconnect by resource charge",
				"t", "Peer", "peer", p.id,
				"endpoint", p.endpoint.String(), "public_key", p.RemotePublicKeyEncoded(),
				"fee", fee.String(), "context", context)
			p.usageMu.RLock()
			hook := p.onDropDisconnect
			p.usageMu.RUnlock()
			if hook != nil {
				hook()
			}
		}
		// Fire-and-forget; Close is safe to call concurrently.
		p.Close()
	}
	return d
}

// chargeForReason maps a goxrpl reason label to a resource.Charge
// tiered against rippled's Resource::Fees. Unknown labels fall
// through to FeeInvalidData.
func chargeForReason(reason string) resource.Charge {
	switch reason {
	case "get-objects-oversized-wire":
		return OversizedGetObjectByHashFee(true, hardMaxReplyNodes)
	case "proposal-malformed-sig-size",
		"proposal-malformed-pubkey-size",
		"proposal-malformed-pubkey-type",
		"proposal-invalid-signature",
		"validation-invalid-signature",
		"validation-malformed-sig-size":
		return resource.FeeInvalidSignature()
	case "validation-malformed-ledger-hash-zero",
		"validation-malformed-node-id-zero",
		"validation-malformed-signing-pubkey-zero",
		"validation-parse",
		"validation-known-invalid":
		return resource.FeeInvalidData()
	case "replay-delta-verify",
		"squelch-duration",
		"squelch-malformed-pubkey",
		"transactions-batch-too-large",
		"vl-coll-too-many-blobs",
		"endpoints-too-large",
		"wire-invalid":
		return resource.FeeInvalidData()
	case "cluster-no-pubkey",
		"cluster-not-member",
		"validation-not-current":
		return resource.FeeUselessData()
	case "manifests-oversize":
		return resource.FeeModerateBurdenPeer()
	case "replay-delta-malformed":
		return resource.FeeMalformedData()
	case "validation-too-small",
		"proposal-malformed-prev-ledger-size",
		"proposal-malformed-txset-size",
		"get-ledger-sequence-mismatch",
		"handshake-malformed-networkid",
		"handshake-malformed-networktime",
		"handshake-malformed-extras",
		"replay-delta-req-decode",
		"replay-delta-req-bad",
		"proof-path-req-decode",
		"proof-path-req-bad",
		"proof-path-req-unnegotiated",
		"replay-delta-req-unnegotiated",
		"replay-delta-resp-unnegotiated",
		"proof-path-resp-unnegotiated",
		"get-objects-txn-unnegotiated",
		"get-objects-transactions-oversize",
		"get-objects-ledgerhash",
		"have-transactions-unnegotiated",
		"have-transactions-hashsize",
		"transactions-batch-unnegotiated",
		"have-set-hashsize",
		"proposal-decode",
		"validation-decode",
		"ledger-data-decode",
		"squelch-ignored":
		return resource.FeeMalformedRequest()
	case "no-reply":
		return resource.FeeRequestNoReply()
	}
	switch {
	case reason == "vl-coll-no-blobs",
		strings.Contains(reason, "-heavy-"):
		return resource.FeeHeavyBurdenPeer()
	case strings.Contains(reason, "-badsig-"):
		return resource.FeeInvalidSignature()
	case strings.Contains(reason, "-baddata-"),
		strings.HasSuffix(reason, "-wrong-version"),
		strings.HasSuffix(reason, "-decode"):
		return resource.FeeInvalidData()
	case strings.Contains(reason, "-useless-"),
		strings.HasSuffix(reason, "-duplicate"),
		strings.HasSuffix(reason, "-unsupported-peer"):
		return resource.FeeUselessData()
	}
	return resource.FeeInvalidData()
}

func (p *Peer) chargeMalformedFrame() {
	p.Charge(resource.FeeMalformedData(), "malformed frame")
}

func isMalformedFrame(err error) bool {
	return errors.Is(err, message.ErrMessageTooLarge) ||
		errors.Is(err, message.ErrInvalidHeader) ||
		errors.Is(err, message.ErrUnknownCompression)
}

func (p *Peer) chargeRejectedFrame(kind message.MessageType, charge resource.Charge, reason string) {
	switch kind {
	case message.TypeValidation, message.TypeProposeLedger, message.TypeGetLedger, message.TypeLedgerData:
		charge = resource.FeeTrivialPeer()
	}
	p.Charge(charge, reason)
}

func wirePreflightChargeReason(err error) string {
	var limitErr *message.WireLimitError
	if errors.As(err, &limitErr) {
		switch limitErr.Reason {
		case message.WireLimitGetObjects:
			return "get-objects-oversized-wire"
		case message.WireLimitEndpoints:
			return "endpoints-too-large"
		case message.WireLimitTransactions:
			return "transactions-batch-too-large"
		case message.WireLimitValidatorBlobs:
			return "vl-coll-too-many-blobs"
		}
	}
	return "wire-invalid"
}

// IncBadData routes a reason-keyed charge through the resource
// manager and returns the post-charge normalized balance.
func (p *Peer) IncBadData(reason string) uint32 {
	c := p.usageHandle()
	if c == nil {
		return 0
	}
	p.Charge(chargeForReason(reason), reason)
	return clampResourceBalance(c.Balance())
}

// BadDataCount returns the consumer's current normalized balance,
// clamped to non-negative.
func (p *Peer) BadDataCount() uint32 {
	c := p.usageHandle()
	if c == nil {
		return 0
	}
	return clampResourceBalance(c.Balance())
}

func clampResourceBalance(balance int64) uint32 {
	if balance <= 0 {
		return 0
	}
	if balance > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(balance)
}

// Load returns the consumer's normalized balance as int64 — signed so
// callers can observe transient negative values during decay.
func (p *Peer) Load() int64 {
	c := p.usageHandle()
	if c == nil {
		return 0
	}
	return c.Balance()
}

func (p *Peer) RemoveSquelch(validator []byte) {
	p.squelchMu.Lock()
	delete(p.squelchMap, string(validator))
	p.squelchMu.Unlock()
}

// ExpireSquelch reports whether a message from validator may be relayed
// to this peer. Clears the entry if an existing squelch has expired.
func (p *Peer) ExpireSquelch(validator []byte) bool {
	key := string(validator)

	p.squelchMu.RLock()
	deadline, ok := p.squelchMap[key]
	p.squelchMu.RUnlock()

	if !ok {
		return true
	}
	if deadline.After(time.Now()) {
		return false
	}

	p.squelchMu.Lock()
	if d, stillThere := p.squelchMap[key]; stillThere && !d.After(time.Now()) {
		delete(p.squelchMap, key)
	}
	p.squelchMu.Unlock()
	return true
}

// Send admits a frame to the reliable FIFO. Control and consensus traffic
// have protected capacity; exhausting either class signals the peer lifecycle
// to close a connection that cannot keep up with protocol-critical traffic.
func (p *Peer) Send(data []byte) error {
	p.sendMu.RLock()
	defer p.sendMu.RUnlock()
	if p.closed.Load() || p.gracefulClosing {
		return ErrConnectionClosed
	}
	if p.SendQueueLen() < targetSendQueue {
		p.largeSendQ.Store(0)
	}
	class := outboundClassForFrame(data)
	wire, count := p.prepareOutboundFrame(data)
	if err := p.outbound.enqueueReliable(class, wire); err != nil {
		p.recordSendDrop(class, err)
		return err
	}
	if count {
		p.recordOutboundAccepted(data, wire)
	}
	return nil
}

// SendRelayed admits a ledger reply to the ordinary queue with the
// relay-specific backpressure policy. Relay drops are ordinary nonfatal send
// failures; only the normal Send path can signal lifecycle shutdown for
// critical traffic.
func (p *Peer) SendRelayed(data []byte) error {
	p.sendMu.RLock()
	defer p.sendMu.RUnlock()
	if p.closed.Load() || p.gracefulClosing {
		return ErrConnectionClosed
	}
	wire, count := p.prepareOutboundFrame(data)
	if err := p.outbound.enqueueRelayed(wire); err != nil {
		p.recordSendDrop(OutboundClassOrdinary, err)
		return err
	}
	if count {
		p.recordOutboundAccepted(data, wire)
	}
	return nil
}

func outboundClassForFrame(data []byte) OutboundSendClass {
	header, err := message.DecodeHeader(data)
	if err != nil {
		return OutboundClassOrdinary
	}
	return describeMessage(header.MessageType).outbound
}

// SendPriority admits acquisition traffic to the same reliable FIFO while
// protecting its share of the bounded queue.
func (p *Peer) SendPriority(data []byte) error {
	p.sendMu.RLock()
	defer p.sendMu.RUnlock()
	if p.closed.Load() || p.gracefulClosing {
		return ErrConnectionClosed
	}
	if p.SendQueueLen() < targetSendQueue {
		p.largeSendQ.Store(0)
	}
	wire, count := p.prepareOutboundFrame(data)
	if err := p.outbound.enqueueReliable(OutboundClassAcquisition, wire); err != nil {
		p.recordSendDrop(OutboundClassAcquisition, err)
		return err
	}
	if count {
		p.recordOutboundAccepted(data, wire)
	}
	return nil
}

// SendManifestFrames schedules a complete manifest snapshot in the bounded
// bulk lane. The writer emits at most one bulk frame per 16 reliable frames.
func (p *Peer) SendManifestFrames(frames [][]byte) error {
	p.sendMu.RLock()
	defer p.sendMu.RUnlock()
	if p.closed.Load() || p.gracefulClosing {
		return ErrConnectionClosed
	}
	prepared := make([][]byte, len(frames))
	for i, frame := range frames {
		prepared[i], _ = p.prepareOutboundFrame(frame)
	}
	if err := p.outbound.enqueueBulk(prepared); err != nil {
		p.recordSendDrop(OutboundClassBulk, err)
		return err
	}
	for i, frame := range frames {
		p.recordOutboundAccepted(frame, prepared[i])
	}
	return nil
}

func (p *Peer) recordSendDrop(class OutboundSendClass, err error) {
	frames := uint64(1)
	var queueErr *SendQueueError
	if errors.As(err, &queueErr) {
		if queueErr.Reason == SendQueueClosed {
			return
		}
		class = queueErr.Class
		if queueErr.AttemptedFrames > 0 {
			frames = uint64(queueErr.AttemptedFrames)
		}
	}
	p.sendDrops.Add(frames)
	if class < outboundClassCount {
		p.sendDropsByClass[class].Add(frames)
	}
}

// SendDrops returns the cumulative count of frames dropped because the
// peer's bounded send queue was full.
func (p *Peer) SendDrops() uint64 {
	return p.sendDrops.Load()
}

func (p *Peer) SendDropsByClass(class OutboundSendClass) uint64 {
	if class >= outboundClassCount {
		return 0
	}
	return p.sendDropsByClass[class].Load()
}

// SendQueueLen returns the number of frames currently buffered for
// transmission to this peer. Used by handlers that should refuse new
// outbound work when the pipe is already saturated — mirrors the
// rippled gate at PeerImp.cpp:2452 (`send_queue_.size() >=
// Tuning::dropSendQueue`).
func (p *Peer) SendQueueLen() int {
	if p.outbound == nil {
		return 0
	}
	return p.outbound.snapshot().TotalFrames
}

func (p *Peer) sendQueueBusy() bool {
	return p.outbound != nil && p.outbound.relayedBusy(false)
}

func (p *Peer) Close() error {
	p.sendMu.Lock()
	if p.closed.Swap(true) {
		p.sendMu.Unlock()
		return nil
	}

	p.mu.Lock()
	p.state = PeerStateClosing
	close(p.closeCh)
	if p.outbound != nil {
		p.outbound.close()
	}
	conn := p.conn
	p.conn = nil
	p.mu.Unlock()
	p.sendMu.Unlock()

	var err error
	if conn != nil {
		err = conn.Close()
	}

	p.setState(PeerStateDisconnected)

	// EventPeerDisconnected is emitted by Overlay.removePeer, the single
	// emission site, gated on peer-map membership. Dispatching here too
	// double-counted peer_disconnects and fired the higher-layer
	// disconnect callback twice on the normal teardown path (Run →
	// Close → run-watcher → removePeer), and emitted a spurious disconnect
	// for a peer that lost the post-handshake duplicate race and was
	// never added to the map.

	return err
}

func (p *Peer) setState(state PeerState) {
	p.mu.Lock()
	if state == PeerStateConnected && p.state != PeerStateConnected {
		p.trackingSince = time.Now()
	}
	p.state = state
	p.mu.Unlock()
}
