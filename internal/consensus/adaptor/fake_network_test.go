package adaptor

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// netCall is one recorded network call. Only the fields the method carries
// are set; peer holds the method's single peer argument, whether target,
// origin or excluded peer.
type netCall struct {
	method   string
	peer     uint64
	hash     [32]byte
	seq      uint32
	nodes    [][]byte
	depth    uint32
	indirect bool
	frame    []byte
	reason   string
	key      []byte
	peers    []uint64
	excluded map[uint64]bool
	max      int
	loaded   bool
	value    any
}

// fakeNetwork satisfies every router and adaptor network interface. It
// records each call in order and answers like noopSender unless the matching
// hook is set. Hooks run outside the lock and must be set before the router
// can call them.
type fakeNetwork struct {
	noopSender

	mu  sync.Mutex
	log []netCall

	broadcastProposal                func(*consensus.Proposal) error
	broadcastValidation              func(*consensus.Validation) error
	broadcastStatusChange            func(*message.StatusChange) error
	relayProposal                    func(*consensus.Proposal, uint64) error
	relayValidation                  func(*consensus.Validation, uint64) error
	requestTxSet                     func(consensus.TxSetID) error
	takeTxSetRequest                 func(uint64, consensus.TxSetID) bool
	requestLedger                    func(consensus.LedgerID) error
	requestTxSetMissingNodes         func(consensus.TxSetID, [][]byte, map[uint64]bool, bool) error
	requestTxSetMissingNodesFromPeer func(consensus.TxSetID, [][]byte, uint64, bool) error
	peerWithTxSet                    func([32]byte, uint64) (uint64, bool)
	notePeerHasTxSet                 func(uint64, [32]byte) bool
	requestLedgerBaseFromPeer        func(uint64, [32]byte, uint32, bool) error
	requestLedgerHeaderFromPeer      func(uint64, [32]byte, uint32, bool) error
	requestReplayDelta               func(uint64, [32]byte) error
	requestStateNodes                func(uint64, [32]byte, [][]byte, uint32, bool) error
	requestTransactionNodes          func(uint64, [32]byte, [][]byte, uint32, bool) error
	peerSupportsReplay               func(uint64) bool
	peerLedgerAvailability           func(uint64, [32]byte, uint32) (bool, uint32, uint32)
	replayCapablePeersExcluding      func([]uint64, int) []uint64
	selectLedgerPeers                func([32]byte, uint32, []uint64, int) []uint64
	peerLatency                      func(uint64) (time.Duration, bool)
	sendPriorityToPeer               func(uint64, []byte) error
	incPeerBadData                   func(uint64, string)
	messageRelayedRecently           func([32]byte) bool
	peerSupportsNodeDepth            func(uint64) bool
	sendToPeer                       func(uint64, []byte) error
	shouldShedLedgerRequest          func(uint64, bool) bool
	peerWithLedger                   func([32]byte, uint32, uint64) (uint64, bool)
}

// headerNetwork adds the optional ledger-header request capability, which
// switches header discovery on for the router that holds it.
type headerNetwork struct{ *fakeNetwork }

var _ ledgerHeaderNetwork = headerNetwork{}

func (f *fakeNetwork) record(c netCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, c)
}

var fakeNetworkType = reflect.TypeFor[*fakeNetwork]()

// calls returns the recorded calls to the named methods in call order, or
// every call when no method is named.
func (f *fakeNetwork) calls(methods ...string) []netCall {
	for _, m := range methods {
		if _, ok := fakeNetworkType.MethodByName(m); !ok && m != "RequestLedgerHeaderFromPeer" {
			panic(fmt.Sprintf("fakeNetwork has no method %q", m))
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(methods) == 0 {
		return slices.Clone(f.log)
	}
	var out []netCall
	for _, c := range f.log {
		if slices.Contains(methods, c.method) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeNetwork) count(method string) int {
	return len(f.calls(method))
}

func (f *fakeNetwork) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = nil
}

// pickPeers returns up to max peers from pool, skipping excluded ones.
func pickPeers(pool, excluded []uint64, max int) []uint64 {
	out := make([]uint64, 0, max)
	for _, id := range pool {
		if len(out) >= max {
			break
		}
		if !slices.Contains(excluded, id) {
			out = append(out, id)
		}
	}
	return out
}

// ledgerPeers answers SelectLedgerPeers from pool.
func ledgerPeers(pool ...uint64) func([32]byte, uint32, []uint64, int) []uint64 {
	return func(_ [32]byte, _ uint32, excluded []uint64, max int) []uint64 {
		return pickPeers(pool, excluded, max)
	}
}

// replayPeers answers ReplayCapablePeersExcluding from pool.
func replayPeers(pool ...uint64) func([]uint64, int) []uint64 {
	return func(excluded []uint64, max int) []uint64 {
		return pickPeers(pool, excluded, max)
	}
}

func peerLatencies(latencies map[uint64]time.Duration) func(uint64) (time.Duration, bool) {
	return func(peerID uint64) (time.Duration, bool) {
		latency, ok := latencies[peerID]
		return latency, ok
	}
}

func (f *fakeNetwork) badData() []badDataCall {
	calls := f.calls("IncPeerBadData")
	out := make([]badDataCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, badDataCall{peerID: c.peer, reason: c.reason})
	}
	return out
}

func cloneNodes(nodes [][]byte) [][]byte {
	out := make([][]byte, len(nodes))
	for i, n := range nodes {
		out[i] = slices.Clone(n)
	}
	return out
}

func (f *fakeNetwork) BroadcastProposal(p *consensus.Proposal) error {
	f.record(netCall{method: "BroadcastProposal", value: p})
	if f.broadcastProposal != nil {
		return f.broadcastProposal(p)
	}
	return f.noopSender.BroadcastProposal(p)
}

func (f *fakeNetwork) BroadcastValidation(v *consensus.Validation) error {
	f.record(netCall{method: "BroadcastValidation", value: v})
	if f.broadcastValidation != nil {
		return f.broadcastValidation(v)
	}
	return f.noopSender.BroadcastValidation(v)
}

func (f *fakeNetwork) BroadcastStatusChange(sc *message.StatusChange) error {
	f.record(netCall{method: "BroadcastStatusChange", value: sc})
	if f.broadcastStatusChange != nil {
		return f.broadcastStatusChange(sc)
	}
	return f.noopSender.BroadcastStatusChange(sc)
}

func (f *fakeNetwork) CheckTracking(validSeq uint32) {
	f.record(netCall{method: "CheckTracking", seq: validSeq})
}

func (f *fakeNetwork) RelayProposal(p *consensus.Proposal, exceptPeer uint64) error {
	f.record(netCall{method: "RelayProposal", value: p, peer: exceptPeer})
	if f.relayProposal != nil {
		return f.relayProposal(p, exceptPeer)
	}
	return f.noopSender.RelayProposal(p, exceptPeer)
}

func (f *fakeNetwork) RelayValidation(v *consensus.Validation, exceptPeer uint64) error {
	f.record(netCall{method: "RelayValidation", value: v, peer: exceptPeer})
	if f.relayValidation != nil {
		return f.relayValidation(v, exceptPeer)
	}
	return f.noopSender.RelayValidation(v, exceptPeer)
}

func (f *fakeNetwork) UpdateRelaySlot(validatorKey []byte, originPeer uint64, seenPeers []uint64) {
	f.record(netCall{method: "UpdateRelaySlot", key: slices.Clone(validatorKey), peer: originPeer, peers: slices.Clone(seenPeers)})
}

func (f *fakeNetwork) RequestTxSet(id consensus.TxSetID) error {
	f.record(netCall{method: "RequestTxSet", hash: id})
	if f.requestTxSet != nil {
		return f.requestTxSet(id)
	}
	return f.noopSender.RequestTxSet(id)
}

func (f *fakeNetwork) RequestLedger(id consensus.LedgerID) error {
	f.record(netCall{method: "RequestLedger", hash: id})
	if f.requestLedger != nil {
		return f.requestLedger(id)
	}
	return f.noopSender.RequestLedger(id)
}

func (f *fakeNetwork) TakeTxSetRequest(peerID uint64, id consensus.TxSetID) bool {
	if f.takeTxSetRequest != nil {
		return f.takeTxSetRequest(peerID, id)
	}
	return true
}

func (f *fakeNetwork) RequestTxSetMissingNodes(id consensus.TxSetID, nodeIDs [][]byte, excluded map[uint64]bool, indirect bool) error {
	f.record(netCall{method: "RequestTxSetMissingNodes", hash: id, nodes: cloneNodes(nodeIDs), excluded: maps.Clone(excluded), indirect: indirect})
	if f.requestTxSetMissingNodes != nil {
		return f.requestTxSetMissingNodes(id, nodeIDs, excluded, indirect)
	}
	return f.noopSender.RequestTxSetMissingNodes(id, nodeIDs, excluded, indirect)
}

func (f *fakeNetwork) RequestTxSetMissingNodesFromPeer(id consensus.TxSetID, nodeIDs [][]byte, peerID uint64, indirect bool) error {
	f.record(netCall{method: "RequestTxSetMissingNodesFromPeer", hash: id, nodes: cloneNodes(nodeIDs), peer: peerID, indirect: indirect})
	if f.requestTxSetMissingNodesFromPeer != nil {
		return f.requestTxSetMissingNodesFromPeer(id, nodeIDs, peerID, indirect)
	}
	return f.noopSender.RequestTxSetMissingNodesFromPeer(id, nodeIDs, peerID, indirect)
}

func (f *fakeNetwork) PeerWithTxSet(target [32]byte, exclude uint64) (uint64, bool) {
	f.record(netCall{method: "PeerWithTxSet", hash: target, peer: exclude})
	if f.peerWithTxSet != nil {
		return f.peerWithTxSet(target, exclude)
	}
	return f.noopSender.PeerWithTxSet(target, exclude)
}

func (f *fakeNetwork) NotePeerHasTxSet(peerID uint64, hash [32]byte) bool {
	f.record(netCall{method: "NotePeerHasTxSet", peer: peerID, hash: hash})
	if f.notePeerHasTxSet != nil {
		return f.notePeerHasTxSet(peerID, hash)
	}
	return f.noopSender.NotePeerHasTxSet(peerID, hash)
}

func (f *fakeNetwork) RequestLedgerBaseFromPeer(peerID uint64, hash [32]byte, seq uint32, indirect bool) error {
	f.record(netCall{method: "RequestLedgerBaseFromPeer", peer: peerID, hash: hash, seq: seq, indirect: indirect})
	if f.requestLedgerBaseFromPeer != nil {
		return f.requestLedgerBaseFromPeer(peerID, hash, seq, indirect)
	}
	return f.noopSender.RequestLedgerBaseFromPeer(peerID, hash, seq, indirect)
}

func (h headerNetwork) RequestLedgerHeaderFromPeer(peerID uint64, hash [32]byte, seq uint32, indirect bool) error {
	h.record(netCall{method: "RequestLedgerHeaderFromPeer", peer: peerID, hash: hash, seq: seq, indirect: indirect})
	if h.requestLedgerHeaderFromPeer != nil {
		return h.requestLedgerHeaderFromPeer(peerID, hash, seq, indirect)
	}
	return nil
}

func (f *fakeNetwork) RequestReplayDelta(peerID uint64, hash [32]byte) error {
	f.record(netCall{method: "RequestReplayDelta", peer: peerID, hash: hash})
	if f.requestReplayDelta != nil {
		return f.requestReplayDelta(peerID, hash)
	}
	return f.noopSender.RequestReplayDelta(peerID, hash)
}

func (f *fakeNetwork) RequestStateNodes(peerID uint64, ledgerHash [32]byte, nodeIDs [][]byte, queryDepth uint32, indirect bool) error {
	f.record(netCall{method: "RequestStateNodes", peer: peerID, hash: ledgerHash, nodes: cloneNodes(nodeIDs), depth: queryDepth, indirect: indirect})
	if f.requestStateNodes != nil {
		return f.requestStateNodes(peerID, ledgerHash, nodeIDs, queryDepth, indirect)
	}
	return f.noopSender.RequestStateNodes(peerID, ledgerHash, nodeIDs, queryDepth, indirect)
}

func (f *fakeNetwork) RequestTransactionNodes(peerID uint64, ledgerHash [32]byte, nodeIDs [][]byte, queryDepth uint32, indirect bool) error {
	f.record(netCall{method: "RequestTransactionNodes", peer: peerID, hash: ledgerHash, nodes: cloneNodes(nodeIDs), depth: queryDepth, indirect: indirect})
	if f.requestTransactionNodes != nil {
		return f.requestTransactionNodes(peerID, ledgerHash, nodeIDs, queryDepth, indirect)
	}
	return f.noopSender.RequestTransactionNodes(peerID, ledgerHash, nodeIDs, queryDepth, indirect)
}

func (f *fakeNetwork) PeerSupportsReplay(peerID uint64) bool {
	f.record(netCall{method: "PeerSupportsReplay", peer: peerID})
	if f.peerSupportsReplay != nil {
		return f.peerSupportsReplay(peerID)
	}
	return f.noopSender.PeerSupportsReplay(peerID)
}

func (f *fakeNetwork) PeerLedgerAvailability(peerID uint64, hash [32]byte, seq uint32) (bool, uint32, uint32) {
	f.record(netCall{method: "PeerLedgerAvailability", peer: peerID, hash: hash, seq: seq})
	if f.peerLedgerAvailability != nil {
		return f.peerLedgerAvailability(peerID, hash, seq)
	}
	return f.noopSender.PeerLedgerAvailability(peerID, hash, seq)
}

func (f *fakeNetwork) ReplayCapablePeersExcluding(excluded []uint64, max int) []uint64 {
	f.record(netCall{method: "ReplayCapablePeersExcluding", peers: slices.Clone(excluded), max: max})
	if f.replayCapablePeersExcluding != nil {
		return f.replayCapablePeersExcluding(excluded, max)
	}
	return f.noopSender.ReplayCapablePeersExcluding(excluded, max)
}

func (f *fakeNetwork) SelectLedgerPeers(target [32]byte, seq uint32, excluded []uint64, max int) []uint64 {
	f.record(netCall{method: "SelectLedgerPeers", hash: target, seq: seq, peers: slices.Clone(excluded), max: max})
	if f.selectLedgerPeers != nil {
		return f.selectLedgerPeers(target, seq, excluded, max)
	}
	return f.noopSender.SelectLedgerPeers(target, seq, excluded, max)
}

func (f *fakeNetwork) PeerLatency(peerID uint64) (time.Duration, bool) {
	f.record(netCall{method: "PeerLatency", peer: peerID})
	if f.peerLatency != nil {
		return f.peerLatency(peerID)
	}
	return f.noopSender.PeerLatency(peerID)
}

func (f *fakeNetwork) SendPriorityToPeer(peerID uint64, frame []byte) error {
	f.record(netCall{method: "SendPriorityToPeer", peer: peerID, frame: slices.Clone(frame)})
	if f.sendPriorityToPeer != nil {
		return f.sendPriorityToPeer(peerID, frame)
	}
	return f.noopSender.SendPriorityToPeer(peerID, frame)
}

func (f *fakeNetwork) IncPeerBadData(peerID uint64, reason string) {
	f.record(netCall{method: "IncPeerBadData", peer: peerID, reason: reason})
	if f.incPeerBadData != nil {
		f.incPeerBadData(peerID, reason)
	}
}

func (f *fakeNetwork) RecordMessageSource(suppressionHash [32]byte, peerID uint64) {
	f.record(netCall{method: "RecordMessageSource", hash: suppressionHash, peer: peerID})
}

func (f *fakeNetwork) MessageRelayedRecently(suppressionHash [32]byte) bool {
	f.record(netCall{method: "MessageRelayedRecently", hash: suppressionHash})
	if f.messageRelayedRecently != nil {
		return f.messageRelayedRecently(suppressionHash)
	}
	return f.noopSender.MessageRelayedRecently(suppressionHash)
}

func (f *fakeNetwork) PeerSupportsNodeDepth(peerID uint64) bool {
	f.record(netCall{method: "PeerSupportsNodeDepth", peer: peerID})
	if f.peerSupportsNodeDepth != nil {
		return f.peerSupportsNodeDepth(peerID)
	}
	return f.noopSender.PeerSupportsNodeDepth(peerID)
}

func (f *fakeNetwork) SendToPeer(peerID uint64, frame []byte) error {
	f.record(netCall{method: "SendToPeer", peer: peerID, frame: slices.Clone(frame)})
	if f.sendToPeer != nil {
		return f.sendToPeer(peerID, frame)
	}
	return f.noopSender.SendToPeer(peerID, frame)
}

func (f *fakeNetwork) ShouldShedLedgerRequest(peerID uint64, loadedLocal bool) bool {
	f.record(netCall{method: "ShouldShedLedgerRequest", peer: peerID, loaded: loadedLocal})
	if f.shouldShedLedgerRequest != nil {
		return f.shouldShedLedgerRequest(peerID, loadedLocal)
	}
	return f.noopSender.ShouldShedLedgerRequest(peerID, loadedLocal)
}

func (f *fakeNetwork) PeerWithLedger(target [32]byte, seq uint32, exclude uint64) (uint64, bool) {
	f.record(netCall{method: "PeerWithLedger", hash: target, seq: seq, peer: exclude})
	if f.peerWithLedger != nil {
		return f.peerWithLedger(target, seq, exclude)
	}
	return f.noopSender.PeerWithLedger(target, seq, exclude)
}
