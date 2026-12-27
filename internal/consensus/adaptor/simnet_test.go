package adaptor

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/kvstore/memorydb"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
)

const (
	simCloseInterval = 4 * time.Second
	simLatency       = 50 * time.Millisecond
)

// simFault degrades one directed link; the zero value is healthy.
type simFault uint8

const (
	// simDrop discards every frame.
	simDrop simFault = iota + 1
	// simStall holds frames until the fault clears.
	simStall
	// simNoLedger leaves ledger requests unanswered; the peer still
	// advertises its ledgers.
	simNoLedger
	// simBadData corrupts every node in ledger-data replies.
	simBadData
)

type simLink struct {
	mu    sync.Mutex
	up    bool
	fault simFault
	queue []simFrame
	wake  chan struct{}
}

type simFrame struct {
	at   time.Time
	data []byte
}

// simNet is a network of real Service, Adaptor and Router stacks under
// synctest. Frames use the production wire encoding and enter the receiving
// router through the inbound lanes the overlay feeds. Replay-delta and
// fetch-pack requests are served by the overlay, which is not simulated, so
// peers never advertise those features.
type simNet struct {
	t     *testing.T
	ctx   context.Context
	mu    sync.RWMutex
	nodes []*simNode
	links map[[2]uint64]*simLink
	unl   []consensus.NodeID
	env   *jtx.TestEnv
	txSeq uint32
}

// simNode is one node. The first len(unl) nodes validate and build every
// ledger; the others follow the network.
type simNode struct {
	*routerFixture
	sim     *simNet
	id      uint64
	store   *simStore
	tracker *rcl.ValidationTracker
	lanes   map[message.MessageType]chan *peermanagement.InboundMessage
	stop    context.CancelFunc
	stopped chan struct{}
}

// simStore is a durable follower's node store and relational database; it
// outlives the node across restarts.
type simStore struct {
	db *nodestore.KVDatabase
	rm *sqlitedb.RepositoryManager
}

// simEngine stands in for rcl.Engine: trusted validations reach quorum through
// a real ValidationTracker and are relayed, and ledger switches only move the
// closed ledger forward.
type simEngine struct {
	*mockEngine
	node *simNode
}

func (e *simEngine) OnValidation(v *consensus.Validation, peer uint64) error {
	if a := e.node.adaptor; a.IsTrusted(v.NodeID) && e.node.tracker.Add(v) {
		_ = a.RelayValidation(v, peer)
	}
	return nil
}

func (e *simEngine) TrySwitchToLedger(id consensus.LedgerID) (consensus.LedgerSwitchResult, error) {
	a := e.node.adaptor
	l, err := a.GetLedger(id)
	if err != nil || l == nil {
		return consensus.LedgerSwitchIrrelevant, err
	}
	closed := e.node.svc.GetClosedLedger()
	switch {
	case l.ID() == consensus.LedgerID(closed.Hash()):
		return consensus.LedgerSwitchAccepted, nil
	case l.Seq() <= closed.Sequence():
		return consensus.LedgerSwitchRejected, nil
	}
	if err := a.OnLedgerSwitched(l); err != nil {
		return consensus.LedgerSwitchRejected, err
	}
	return consensus.LedgerSwitchAccepted, nil
}

// newSimNet builds validators, then in-memory followers, then durable
// followers that can restart.
func newSimNet(t *testing.T, validators, followers, durable int) *simNet {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	n := &simNet{t: t, ctx: ctx, links: make(map[[2]uint64]*simLink), env: jtx.NewTestEnv(t)}
	identities := make([]*ValidatorIdentity, validators)
	for i := range identities {
		entropy := make([]byte, 16)
		entropy[0] = byte(i + 1)
		seed, err := addresscodec.EncodeSeed(entropy, secp256k1.Algorithm{})
		require.NoError(t, err)
		identities[i], err = NewValidatorIdentity(seed)
		require.NoError(t, err)
		n.unl = append(n.unl, identities[i].NodeID)
	}
	for i := range validators + followers + durable {
		switch {
		case i < validators:
			n.nodes = append(n.nodes, n.newNode(uint64(i+1), identities[i], nil))
		case i < validators+followers:
			n.nodes = append(n.nodes, n.newNode(uint64(i+1), nil, nil))
		default:
			n.nodes = append(n.nodes, n.newNode(uint64(i+1), nil, newSimStore(t)))
		}
	}
	for _, a := range n.nodes {
		for _, b := range n.nodes {
			if a != b {
				l := &simLink{wake: make(chan struct{}, 1)}
				n.links[[2]uint64{a.id, b.id}] = l
				go n.pump(l, a.id, b.id)
			}
		}
	}
	for _, node := range n.nodes {
		n.start(node)
	}
	t.Cleanup(func() {
		cancel()
		// Wake pumps sleeping on an in-flight frame so they see the cancel.
		time.Sleep(simLatency)
		synctest.Wait()
		for _, node := range n.nodes {
			node.router.StopAcquisitions()
			node.svc.Stop()
			if node.store != nil {
				require.NoError(t, node.store.rm.Close())
				require.NoError(t, node.store.db.Close())
			}
		}
		for _, identity := range identities {
			require.NoError(t, identity.Close())
		}
	})
	return n
}

// simFamily reads durable nodes on the caller's goroutine: the backend's
// process-wide read pool cannot outlive a synctest bubble.
type simFamily struct {
	*backend.NodeStore
	db *nodestore.KVDatabase
}

func (f simFamily) FetchDurable(ctx context.Context, hash [32]byte) ([]byte, error) {
	return f.db.FetchDataUncached(ctx, nodestore.Hash256(hash))
}

func newSimStore(t *testing.T) *simStore {
	db, err := nodestore.NewKVDatabase(memorydb.New(), nodestore.DatabaseConfig{})
	require.NoError(t, err)
	rm, err := sqlitedb.NewRepositoryManager(t.Context(), t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	return &simStore{db: db, rm: rm}
}

func (n *simNet) newNode(id uint64, identity *ValidatorIdentity, store *simStore, extra ...fixtureOption) *simNode {
	node := &simNode{sim: n, id: id, store: store}
	consensusLane := make(chan *peermanagement.InboundMessage, 256)
	control := make(chan *peermanagement.InboundMessage, 256)
	general := make(chan *peermanagement.InboundMessage, 256)
	acquisition := make(chan *peermanagement.InboundMessage, 64)
	node.lanes = map[message.MessageType]chan *peermanagement.InboundMessage{
		message.TypeValidation:   consensusLane,
		message.TypeStatusChange: control,
		message.TypeGetLedger:    general,
		message.TypeLedgerData:   acquisition,
	}
	opts := []fixtureOption{
		withEngine(&simEngine{mockEngine: &mockEngine{}, node: node}),
		withHeaderRequests(),
		withInbox(consensusLane),
		withUNL(n.unl...),
		withDeps(func(d *routerDeps) {
			d.consensusControlInbox = control
			d.serviceInbox = general
			d.acqInbox = acquisition
			d.peerSessions = node
		}),
		// Backfill would add history fetches to the full-state request counts.
		withHistory(false, 0, false),
	}
	if store != nil {
		family := simFamily{NodeStore: backend.New(store.db), db: store.db}
		// Configured as the node runtime does: fast load starts the service
		// from its newest persisted validated ledger.
		opts = append(opts, withAcquisitionFamily(family), withServiceConfig(func(c *service.Config) {
			c.Standalone = false
			c.NodeStore = store.db
			c.SHAMapFamily = family
			c.RelationalDB = store.rm
			c.FastLoad = true
		}))
	}
	if identity == nil {
		opts = append(opts, withoutIdentity())
	} else {
		opts = append(opts, withAdaptorConfig(func(c *Config) { c.Identity = identity }))
	}
	node.routerFixture = newRouterFixture(n.t, append(opts, extra...)...)

	logger := slog.New(slog.DiscardHandler)
	if os.Getenv("SIMNET_LOG") != "" {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil)).With("node", id)
	}
	node.router.logger = logger
	node.router.catchupReplay.logger = logger
	node.adaptor.logger = logger

	node.tracker = rcl.NewValidationTracker(1)
	node.tracker.SetNow(node.adaptor.Now)
	node.tracker.SetFullyValidatedCallback(node.adaptor.OnLedgerFullyValidated)
	node.adaptor.SetValidationHistorian(node.tracker)
	n.wire(node)
	return node
}

func (n *simNet) start(node *simNode) {
	node.tracker.SetTrustedAndQuorum(n.unl, n.nodes[0].adaptor.GetQuorum())
	ctx, stop := context.WithCancel(n.ctx)
	node.stop, node.stopped = stop, make(chan struct{})
	go func() {
		defer close(node.stopped)
		node.router.Run(ctx)
	}()
}

// shutdown takes node off the network and stops it in node shutdown order,
// leaving its storage open.
func (n *simNet) shutdown(node *simNode) {
	n.t.Helper()
	for _, peer := range n.nodes {
		if peer != node {
			n.disconnect(node, peer)
		}
	}
	node.router.StopAcquisitions()
	node.svc.StopStateBaseRecertification()
	node.stop()
	<-node.stopped
	require.NoError(n.t, node.adaptor.StopLedgerAccept())
	node.svc.Stop()
	require.True(n.t, node.router.CloseAcquisitionMemoryBudget())
	_, err := node.svc.PrepareFastLoadCheckpoint(n.ctx)
	require.NoError(n.t, err)
}

// restart builds a fresh node on the storage a shut-down node left behind.
func (n *simNet) restart(node *simNode, opts ...fixtureOption) *simNode {
	fresh := n.newNode(node.id, nil, node.store, opts...)
	n.start(fresh)
	n.mu.Lock()
	n.nodes[node.id-1] = fresh
	n.mu.Unlock()
	return fresh
}

// wire routes the outbound calls of node's router and adaptor through the links.
func (n *simNet) wire(node *simNode) {
	f := node.net
	f.broadcastStatusChange = func(sc *message.StatusChange) error { return n.broadcast(node, 0, sc) }
	f.broadcastValidation = func(v *consensus.Validation) error { return n.broadcastValidation(node, 0, v) }
	f.relayValidation = func(v *consensus.Validation, except uint64) error { return n.broadcastValidation(node, except, v) }
	f.requestLedgerBaseFromPeer = func(peer uint64, hash [32]byte, seq uint32, indirect bool) error {
		frame, err := encodeLedgerBaseRequest(hash, seq, indirect)
		if err != nil {
			return err
		}
		return n.send(node, peer, frame)
	}
	f.requestLedgerHeaderFromPeer = f.requestLedgerBaseFromPeer
	f.requestStateNodes = func(peer uint64, hash [32]byte, ids [][]byte, depth uint32, indirect bool) error {
		return n.requestNodes(node, peer, message.LedgerInfoAsNode, hash, ids, depth, indirect)
	}
	f.requestTransactionNodes = func(peer uint64, hash [32]byte, ids [][]byte, depth uint32, indirect bool) error {
		return n.requestNodes(node, peer, message.LedgerInfoTxNode, hash, ids, depth, indirect)
	}
	f.sendToPeer = func(peer uint64, frame []byte) error { return n.send(node, peer, frame) }
	f.sendPriorityToPeer = f.sendToPeer
	f.selectLedgerPeers = func(hash [32]byte, _ uint32, excluded []uint64, limit int) []uint64 {
		var holders, others []uint64
		for _, peer := range n.peers(node) {
			switch {
			case slices.Contains(excluded, peer):
			case n.advertises(node, peer, hash):
				holders = append(holders, peer)
			default:
				others = append(others, peer)
			}
		}
		out := append(holders, others...)
		return out[:min(limit, len(out))]
	}
	f.peerLedgerAvailability = func(peer uint64, hash [32]byte, _ uint32) (bool, uint32, uint32) {
		return n.advertises(node, peer, hash), 0, 0
	}
	f.peerWithLedger = func(hash [32]byte, _ uint32, exclude uint64) (uint64, bool) {
		for _, peer := range n.peers(node) {
			if peer != exclude && n.advertises(node, peer, hash) {
				return peer, true
			}
		}
		return 0, false
	}
}

func (n *simNet) node(id uint64) *simNode {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.nodes[id-1]
}

func (n *simNet) link(from, to uint64) *simLink { return n.links[[2]uint64{from, to}] }

func (n *simNet) validators() []*simNode { return n.nodes[:len(n.unl)] }

func (n *simNet) peers(node *simNode) []uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	var out []uint64
	for _, peer := range n.nodes {
		if peer != node && node.IsPeerConnected(peermanagement.PeerID(peer.id)) {
			out = append(out, peer.id)
		}
	}
	return out
}

// advertises is the overlay's availability view: a connected peer
// advertises exactly the ledgers it holds.
func (n *simNet) advertises(node *simNode, peer uint64, hash [32]byte) bool {
	if !node.IsPeerConnected(peermanagement.PeerID(peer)) {
		return false
	}
	held, err := n.node(peer).svc.GetLedgerByHash(hash)
	return err == nil && held != nil
}

func (n *simNet) requestNodes(from *simNode, peer uint64, info message.LedgerInfoType, hash [32]byte, ids [][]byte, depth uint32, indirect bool) error {
	frame, err := message.EncodeFrame(&message.GetLedger{
		InfoType:      info,
		LedgerHash:    hash[:],
		NodeIDs:       ids,
		QueryDepth:    depth,
		QueryDepthSet: true,
		QueryType:     indirectQueryType(indirect),
	})
	if err != nil {
		return err
	}
	return n.send(from, peer, frame)
}

func (n *simNet) broadcastValidation(from *simNode, except uint64, v *consensus.Validation) error {
	msg, err := validationToMessageChecked(v)
	if err != nil {
		return err
	}
	return n.broadcast(from, except, msg)
}

func (n *simNet) broadcast(from *simNode, except uint64, msg message.Message) error {
	frame, err := message.EncodeFrame(msg)
	if err != nil {
		return err
	}
	for _, peer := range n.peers(from) {
		if peer != except {
			_ = n.send(from, peer, frame)
		}
	}
	return nil
}

func (n *simNet) send(from *simNode, to uint64, frame []byte) error {
	header, err := message.DecodeHeader(frame)
	if err != nil {
		return err
	}
	l := n.link(from.id, to)
	if l == nil {
		return peermanagement.ErrPeerNotFound
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case !l.up:
		return peermanagement.ErrPeerNotFound
	case l.fault == simDrop:
		return nil
	case l.fault == simNoLedger && header.MessageType == message.TypeGetLedger:
		return nil
	case l.fault == simBadData && header.MessageType == message.TypeLedgerData:
		frame = corruptLedgerData(n.t, frame[header.HeaderSize():])
	}
	l.queue = append(l.queue, simFrame{at: time.Now().Add(simLatency), data: frame})
	l.signal()
	return nil
}

func corruptLedgerData(t *testing.T, payload []byte) []byte {
	decoded, err := message.Decode(message.TypeLedgerData, payload)
	require.NoError(t, err)
	data := decoded.(*message.LedgerData)
	for i := range data.Nodes {
		node := slices.Clone(data.Nodes[i].NodeData)
		node[len(node)/2] ^= 0xff
		data.Nodes[i].NodeData = node
	}
	frame, err := message.EncodeFrame(data)
	require.NoError(t, err)
	return frame
}

func (l *simLink) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *simLink) pop() (simFrame, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.up || l.fault == simStall || len(l.queue) == 0 {
		return simFrame{}, false
	}
	frame := l.queue[0]
	l.queue = l.queue[1:]
	return frame, true
}

// pump plays the peer read loop: frames arrive in order after the link
// latency, and a full lane blocks only this link. Frames for a stopped node
// are dropped.
func (n *simNet) pump(l *simLink, from, toID uint64) {
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-l.wake:
		}
		for f, ok := l.pop(); ok; f, ok = l.pop() {
			// Sleep, not a timer channel: under -race, Go 1.26 can fault when
			// a bubbled timer channel fires.
			time.Sleep(time.Until(f.at))
			if n.ctx.Err() != nil {
				return
			}
			header, err := message.DecodeHeader(f.data)
			if err != nil {
				n.t.Errorf("link %d->%d: %v", from, toID, err)
				return
			}
			to := n.node(toID)
			lane, ok := to.lanes[header.MessageType]
			if !ok {
				continue
			}
			msg := &peermanagement.InboundMessage{
				PeerID:     peermanagement.PeerID(from),
				Type:       header.MessageType,
				Payload:    f.data[header.HeaderSize():],
				WireSize:   uint64(header.PayloadSize),
				ReceivedAt: time.Now(),
			}
			select {
			case lane <- msg:
			case <-to.stopped:
			case <-n.ctx.Done():
				return
			}
		}
	}
}

func (n *simNet) setFault(from, to *simNode, fault simFault) {
	l := n.link(from.id, to.id)
	l.mu.Lock()
	l.fault = fault
	l.mu.Unlock()
	l.signal()
}

func (n *simNet) connect(a, b *simNode) {
	if a.IsPeerConnected(peermanagement.PeerID(b.id)) {
		return
	}
	n.setUp(a, b, true)
	a.router.HandlePeerConnect(peermanagement.PeerID(b.id))
	b.router.HandlePeerConnect(peermanagement.PeerID(a.id))
}

func (n *simNet) disconnect(a, b *simNode) {
	n.setUp(a, b, false)
	a.router.queuePeerDisconnect(peermanagement.PeerID(b.id))
	b.router.queuePeerDisconnect(peermanagement.PeerID(a.id))
}

func (n *simNet) setUp(a, b *simNode, up bool) {
	for _, l := range []*simLink{n.link(a.id, b.id), n.link(b.id, a.id)} {
		l.mu.Lock()
		l.up = up
		l.queue = nil
		l.mu.Unlock()
	}
}

func (n *simNet) connectAll(nodes ...*simNode) {
	for i, a := range nodes {
		for _, b := range nodes[i+1:] {
			n.connect(a, b)
		}
	}
}

func (node *simNode) IsPeerConnected(peer peermanagement.PeerID) bool {
	l := node.sim.link(node.id, uint64(peer))
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.up
}

func (node *simNode) PeerCount() int { return len(node.sim.peers(node)) }

// PeerClosedLedger is the closed ledger a peer announces in its handshake.
func (node *simNode) PeerClosedLedger(peer peermanagement.PeerID) ([32]byte, bool) {
	return node.sim.node(uint64(peer)).svc.GetClosedLedger().Hash(), true
}

// fullStateFetches returns the ledgers whose state tree node fetched from peers.
func (node *simNode) fullStateFetches() map[[32]byte]struct{} {
	out := make(map[[32]byte]struct{})
	for _, call := range node.net.calls("RequestStateNodes") {
		out[call.hash] = struct{}{}
	}
	return out
}

// close is one consensus round: every validator accepts the same one-payment
// ledger, announces it and broadcasts a signed full validation. It first
// lets in-flight work settle, as the engine serialises a round with ledger
// switches.
func (n *simNet) close() {
	n.t.Helper()
	synctest.Wait()
	n.txSeq++
	payee := jtx.NewAccount(fmt.Sprintf("simnet-%d", n.txSeq))
	txs := [][]byte{canonicalSignedPaymentBlob(n.t, n.env, jtx.MasterAccount(), payee, n.txSeq)}
	closeTime := time.Now().Truncate(time.Second)
	for _, node := range n.validators() {
		_, err := node.svc.AcceptConsensusResult(n.ctx, node.svc.GetClosedLedger(), txs, nil, closeTime, true)
		require.NoError(n.t, err)
		require.Equal(n.t, n.nodes[0].svc.GetClosedLedger().Hash(), node.svc.GetClosedLedger().Hash(), "validators diverged")
	}
	for _, node := range n.validators() {
		node.adaptor.OnPhaseChange(consensus.PhaseEstablish, consensus.PhaseAccepted)
		closed := node.svc.GetClosedLedger()
		v := &consensus.Validation{
			LedgerID:  consensus.LedgerID(closed.Hash()),
			LedgerSeq: closed.Sequence(),
			SignTime:  time.Now(),
			SeenTime:  time.Now(),
			Full:      true,
		}
		require.NoError(n.t, node.adaptor.SignValidation(v))
		node.tracker.Add(v)
		require.NoError(n.t, node.adaptor.BroadcastValidation(v))
	}
}

func (n *simNet) closeEvery(count int, interval time.Duration) {
	for range count {
		n.close()
		time.Sleep(interval)
	}
}

func (n *simNet) closeLedgers(count int) { n.closeEvery(count, simCloseInterval) }

// waitSynced keeps the network closing until node has validated the
// validators' tip, with the same hash, and reached Full.
func (n *simNet) waitSynced(node *simNode, within time.Duration) {
	n.t.Helper()
	deadline := time.Now().Add(within)
	for {
		tip := n.nodes[0].svc.GetClosedLedger()
		validated := node.svc.GetValidatedLedger()
		if validated != nil && validated.Hash() == tip.Hash() && node.adaptor.GetOperatingMode() == consensus.OpModeFull {
			return
		}
		if time.Now().After(deadline) {
			n.t.Fatalf("node %d not synced within %v: tip %d, validated %d, closed %d, mode %v",
				node.id, within, tip.Sequence(), node.svc.GetValidatedLedgerIndex(), node.svc.GetClosedLedgerIndex(),
				node.adaptor.GetOperatingMode())
		}
		n.closeLedgers(1)
	}
}

// waitStateRequest returns the peer that receives node's first state-node request.
func (n *simNet) waitStateRequest(node *simNode) *simNode {
	n.t.Helper()
	for range 1000 {
		if calls := node.net.calls("RequestStateNodes"); len(calls) > 0 {
			return n.node(calls[0].peer)
		}
		time.Sleep(time.Millisecond)
	}
	n.t.Fatalf("node %d sent no state request", node.id)
	return nil
}

// A follower that missed a few ledgers replays them from its own closed
// ledger without fetching any state, even while a peer floods it with
// another network's sequences (#1663).
func TestSimnetLaggingNodeCatchesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newSimNet(t, 3, 2, 0)
		lag, outlier := n.nodes[3], n.nodes[4]
		n.connectAll(n.validators()...)
		n.closeLedgers(20)
		n.connectAll(n.nodes...)
		for i := range uint32(seqHashRetain + 10) {
			require.NoError(t, n.broadcast(outlier, 0, &message.StatusChange{
				NewEvent:           message.NodeEventClosingLedger,
				LedgerSeq:          106_400_000 + i,
				LedgerHash:         []byte{31: 0xee},
				LedgerHashPrevious: []byte{31: 0xed},
			}))
		}
		n.waitSynced(lag, time.Minute)
		require.Empty(t, lag.fullStateFetches())
	})
}

// A follower too far behind to replay fetches one state pivot. The trusted
// head moves more than maxForwardDeltaGap while the pivot is in flight; the
// follower must replay forward from that pivot rather than chase the head
// with another full-state fetch (#1668).
func TestSimnetMovingTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newSimNet(t, 3, 1, 0)
		lag := n.nodes[3]
		n.connectAll(n.validators()...)
		n.closeLedgers(maxForwardDeltaGap + 12)
		n.connectAll(n.nodes...)
		n.close()
		peer := n.waitStateRequest(lag)
		n.setFault(peer, lag, simStall)
		n.closeEvery(maxForwardDeltaGap+16, 5*time.Millisecond)
		n.setFault(peer, lag, 0)
		n.waitSynced(lag, 2*time.Minute)
		require.Len(t, lag.fullStateFetches(), 1)
	})
}

// The peer serving a follower's state pivot fails mid-acquisition; the
// follower must finish the pivot from another peer. When every peer stops
// serving long enough for replay fetches to exhaust their retries, the
// follower must resume the same session once they return (#2026).
func TestSimnetServingPeerLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(n *simNet, lag, peer *simNode)
	}{
		{"disconnect", func(n *simNet, lag, peer *simNode) { n.disconnect(lag, peer) }},
		{"stall", func(n *simNet, lag, peer *simNode) { n.setFault(peer, lag, simStall) }},
		{"drop", func(n *simNet, lag, peer *simNode) { n.setFault(lag, peer, simDrop) }},
		{"no-ledger", func(n *simNet, lag, peer *simNode) { n.setFault(lag, peer, simNoLedger) }},
		{"bad-data", func(n *simNet, lag, peer *simNode) { n.setFault(peer, lag, simBadData) }},
		{"outage", func(n *simNet, lag, peer *simNode) {
			n.setFault(peer, lag, simStall)
			n.closeLedgers(3)
			n.setFault(peer, lag, 0)
			for _, v := range n.validators() {
				n.setFault(lag, v, simNoLedger)
			}
			n.closeLedgers(15)
			for _, v := range n.validators() {
				n.setFault(lag, v, 0)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newSimNet(t, 3, 1, 0)
				lag := n.nodes[3]
				n.connectAll(n.validators()...)
				n.closeLedgers(maxForwardDeltaGap + 12)
				n.connectAll(n.nodes...)
				n.close()
				tc.fail(n, lag, n.waitStateRequest(lag))
				n.waitSynced(lag, time.Minute)
				require.Len(t, lag.fullStateFetches(), 1)
			})
		})
	}
}

// A follower restarted after downtime resumes from the validated ledger it
// persisted, not from genesis, and catches up.
func TestSimnetRestartCatchesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newSimNet(t, 3, 0, 1)
		lag := n.nodes[3]
		n.connectAll(n.nodes...)
		n.waitSynced(lag, time.Minute)
		validated := lag.svc.GetValidatedLedger()
		n.shutdown(lag)
		n.closeLedgers(30)

		lag = n.restart(lag)
		loaded := lag.svc.GetClosedLedger()
		require.GreaterOrEqual(t, loaded.Sequence(), validated.Sequence())
		canonical, err := n.nodes[0].svc.GetLedgerBySequence(loaded.Sequence())
		require.NoError(t, err)
		require.Equal(t, canonical.Hash(), loaded.Hash())
		require.True(t, lag.svc.IsFastLoadProvisional())

		var published [][32]byte
		lag.svc.SetEventSink(service.EventSinkFunc(func(event *service.LedgerAcceptedEvent) error {
			if event.Ledger.IsValidated() {
				published = append(published, event.Ledger.Hash())
			}
			return nil
		}))

		n.connectAll(n.nodes...)
		n.closeLedgers(1)
		pivot := n.nodes[0].svc.GetClosedLedger()
		n.waitSynced(lag, time.Minute)

		// Recovery jumps directly to the first trusted tip. Publication then
		// fetches the skipped ledgers even with history backfill disabled.
		tip := lag.svc.GetValidatedLedgerIndex()
		require.Eventually(t, func() bool {
			return lag.svc.GetServerInfo().PublishedLedgerSeq == tip
		}, time.Minute, simLatency)
		synctest.Wait()
		requests := lag.net.calls("RequestStateNodes")
		require.NotEmpty(t, requests)
		require.Equal(t, pivot.Hash(), requests[0].hash)
		fetches := lag.fullStateFetches()
		require.Len(t, published, int(tip-loaded.Sequence()))
		for seq := loaded.Sequence() + 1; seq <= tip; seq++ {
			l, err := n.nodes[0].svc.GetLedgerBySequence(seq)
			require.NoError(t, err)
			require.Equal(t, l.Hash(), published[seq-loaded.Sequence()-1], "ledger %d", seq)
			if seq < pivot.Sequence() {
				delete(fetches, l.Hash())
			}
		}
		require.Len(t, fetches, 1)
	})
}

func TestSimnetRestartCompletesStoredHistory(t *testing.T) {
	for _, tc := range []struct {
		name         string
		history      fixtureOption
		onlineDelete bool
		downtime     int
		gapComplete  bool
	}{
		{name: "stored beyond ledger_history", history: withHistory(true, 10, false), gapComplete: true},
		{name: "online_delete", history: withHistory(true, 10, true), onlineDelete: true, gapComplete: true},
		{name: "history disabled", history: withHistory(false, 0, false), downtime: 30, gapComplete: true},
		{name: "outage longer than the publication gap", history: withHistory(true, 10, false), downtime: 110},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newSimNet(t, 3, 0, 1)
				lag := n.nodes[3]
				n.connectAll(n.nodes...)
				n.waitSynced(lag, time.Minute)
				first := lag.svc.GetValidatedLedgerIndex()
				n.closeLedgers(40)
				synctest.Wait()
				n.shutdown(lag)
				n.closeLedgers(tc.downtime)

				floor := &settableFloor{}
				lag = n.restart(lag, tc.history, withFloor(floor))
				loaded := lag.svc.GetValidatedLedgerIndex()
				if tc.onlineDelete {
					first += 5
					floor.Store(first)
					lag.svc.AdvanceMinimumOnlineFloor(first)
				}
				if tc.downtime != 0 {
					time.Sleep(time.Second)
					require.False(t, lag.svc.HasCompleteLedger(first), "filled before the node is in sync")
				}
				n.connectAll(n.nodes...)
				n.waitSynced(lag, time.Minute)
				require.Eventually(t, func() bool { return lag.svc.HasCompleteLedger(first) }, time.Minute, simLatency)
				require.False(t, lag.svc.HasLedgerPublicationGap(), "filled before the publication gap closed")
				n.closeLedgers(20)
				synctest.Wait()

				complete := lag.svc.GetServerInfo().CompleteLedgers
				for seq := first; seq <= loaded; seq++ {
					require.Truef(t, lag.svc.HasCompleteLedger(seq), "ledger %d of %s", seq, complete)
					want, err := n.nodes[0].svc.GetLedgerBySequence(seq)
					require.NoError(t, err)
					got, err := lag.svc.GetLedgerBySequence(seq)
					require.NoError(t, err)
					require.Equal(t, want.Hash(), got.Hash())
				}
				if tc.onlineDelete {
					require.False(t, lag.svc.HasCompleteLedger(first-1), complete)
				}
				require.Equal(t, tc.gapComplete, lag.svc.HasCompleteLedger(loaded+1), complete)
				for _, call := range lag.net.calls("RequestLedgerBaseFromPeer") {
					require.Greater(t, call.seq, loaded)
				}
			})
		})
	}
}

func TestSimnetRestartDoesNotFetchGapBelowStoredHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newSimNet(t, 3, 0, 1)
		lag := n.nodes[3]
		n.connectAll(n.nodes...)
		n.waitSynced(lag, time.Minute)
		n.shutdown(lag)
		n.closeLedgers(110)

		lag = n.restart(lag)
		gap := lag.svc.GetValidatedLedgerIndex() + 1
		n.connectAll(n.nodes...)
		n.waitSynced(lag, time.Minute)
		resumed, ok := lag.svc.CompleteLedgerBelow(lag.svc.GetValidatedLedgerIndex())
		require.True(t, ok)
		n.closeLedgers(30)
		synctest.Wait()
		n.shutdown(lag)

		floor := &settableFloor{}
		floor.Store(1)
		lag = n.restart(lag, withHistory(true, 10, true), withFloor(floor))
		n.connectAll(n.nodes...)
		n.waitSynced(lag, time.Minute)
		n.closeLedgers(20)
		synctest.Wait()

		require.True(t, lag.svc.HasCompleteLedger(resumed), lag.svc.GetServerInfo().CompleteLedgers)
		require.False(t, lag.svc.HasCompleteLedger(gap))
		for _, call := range lag.net.calls("RequestLedgerBaseFromPeer") {
			require.Greater(t, call.seq, resumed)
		}
	})
}
