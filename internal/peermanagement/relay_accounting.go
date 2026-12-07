package peermanagement

import (
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
)

const (
	maxRelayedBalance             int64 = 2500
	maxRelayedRepliesPerRequester       = 10
	softMaxRelayedReplyBytes            = 8 << 20
)

// RelayedRequestAnswer describes whether a cookied ledger reply matched a
// request recorded on the peer connection that supplied it.
type RelayedRequestAnswer uint8

const (
	RelayedRequestUnrequested RelayedRequestAnswer = iota
	RelayedRequestAwaited
	RelayedRequestLate
)

type relayedLedgerRequest struct {
	requester  PeerID
	ledgerHash [32]byte
	infoType   message.LedgerInfoType
}

type relayedLedgerRequestState struct {
	count     uint32
	expires   time.Time
	forgotten time.Time
}

func (p *Peer) dropForgottenRelayedRequestsLocked(now time.Time) {
	for request, state := range p.relayedLedgerRequests {
		if now.After(state.forgotten) {
			delete(p.relayedLedgerRequests, request)
		}
	}
}

func relayedReplyReserve() int64 {
	return int64(resource.ReplyBytesFee(softMaxRelayedReplyBytes).Cost() / resource.DecayWindowSeconds)
}

func (p *Peer) ensureRelayedStateLocked() {
	if p.relayedLedgerRequests == nil {
		p.relayedLedgerRequests = make(map[relayedLedgerRequest]relayedLedgerRequestState)
	}
}

func (p *Peer) hasRelayedBalanceRoomLocked(requester PeerID, now time.Time) bool {
	p.dropForgottenRelayedRequestsLocked(now)
	balance := p.relayedBalance.Value(now)
	reserve := relayedReplyReserve()
	pending := int64(0)
	fromRequester := int64(0)
	for request, state := range p.relayedLedgerRequests {
		pending += int64(state.count)
		if request.requester == requester {
			fromRequester += int64(state.count)
		}
	}
	if balance+pending*reserve >= maxRelayedBalance {
		return false
	}
	return fromRequester < maxRelayedRepliesPerRequester
}

// hasRelayedRequestRoom reports whether this peer can accept another relayed
// request from requester without exceeding either relay balance reservation.
func (p *Peer) hasRelayedRequestRoom(requester PeerID) bool {
	if p == nil {
		return false
	}
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	now := time.Now()
	p.ensureRelayedStateLocked()
	return p.hasRelayedBalanceRoomLocked(requester, now)
}

// AddRelayedRequest records a request forwarded to this peer and charges the
// forwarding balance. The room check and insertion are atomic.
func (p *Peer) AddRelayedRequest(
	requester PeerID,
	ledgerHash [32]byte,
	infoType message.LedgerInfoType,
	fee resource.Charge,
) bool {
	if p == nil {
		return false
	}
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	now := time.Now()
	p.ensureRelayedStateLocked()
	if !p.hasRelayedBalanceRoomLocked(requester, now) {
		return false
	}
	request := relayedLedgerRequest{requester: requester, ledgerHash: ledgerHash, infoType: infoType}
	state := p.relayedLedgerRequests[request]
	if state.count == ^uint32(0) {
		return false
	}
	state.count++
	state.expires = now.Add(30 * time.Second)
	state.forgotten = state.expires.Add(30 * time.Second)
	p.relayedLedgerRequests[request] = state
	p.relayedBalance.Add(int64(fee.Cost()), now)
	return true
}

// CancelRelayedRequest removes a request whose relay send failed. The relay
// minimum remains charged, matching admission-time accounting.
func (p *Peer) CancelRelayedRequest(requester PeerID, ledgerHash [32]byte, infoType message.LedgerInfoType) {
	if p == nil {
		return
	}
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	request := relayedLedgerRequest{requester: requester, ledgerHash: ledgerHash, infoType: infoType}
	state := p.relayedLedgerRequests[request]
	if state.count <= 1 {
		delete(p.relayedLedgerRequests, request)
	} else {
		state.count--
		p.relayedLedgerRequests[request] = state
	}
}

// TakeRelayedRequest consumes a matching reply and adds its serialized size
// to this peer's forwarding balance. Unknown replies are not forwarded.
func (p *Peer) TakeRelayedRequest(
	requester PeerID,
	ledgerHash [32]byte,
	infoType message.LedgerInfoType,
	replyBytes int,
) RelayedRequestAnswer {
	if p == nil {
		return RelayedRequestUnrequested
	}
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	now := time.Now()
	p.ensureRelayedStateLocked()
	p.dropForgottenRelayedRequestsLocked(now)
	request := relayedLedgerRequest{requester: requester, ledgerHash: ledgerHash, infoType: infoType}
	state, exists := p.relayedLedgerRequests[request]
	if !exists {
		return RelayedRequestUnrequested
	}
	answer := RelayedRequestAwaited
	if now.After(state.expires) {
		answer = RelayedRequestLate
	}
	state.count--
	if state.count == 0 {
		delete(p.relayedLedgerRequests, request)
	} else {
		p.relayedLedgerRequests[request] = state
	}
	p.relayedBalance.Add(int64(resource.ReplyBytesFee(replyBytes).Cost()), now)
	return answer
}

// AdmitRelayedRequest charges a peer's served-relay balance before a cookied
// request enters the serving worker. A peer at its allowance is rejected.
func (p *Peer) AdmitRelayedRequest(fee resource.Charge) bool {
	if p == nil {
		return false
	}
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	now := time.Now()
	p.ensureRelayedStateLocked()
	if p.servedRelayedBalance.Value(now) >= maxRelayedBalance {
		return false
	}
	p.servedRelayedBalance.Add(int64(fee.Cost()), now)
	return true
}

// HasRelayedAllowance rechecks a cookied request after admission, covering
// replies that consumed the serving allowance while the request was queued.
func (p *Peer) HasRelayedAllowance() bool {
	if p == nil {
		return false
	}
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	now := time.Now()
	p.ensureRelayedStateLocked()
	return p.servedRelayedBalance.Value(now) < maxRelayedBalance
}

// RecordServedRelayedReply adds the reply-size fee to the peer's served-relay
// balance. Zero-cost replies do not affect the balance.
func (p *Peer) RecordServedRelayedReply(fee resource.Charge) {
	if p == nil || fee.Cost() <= 0 {
		return
	}
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	now := time.Now()
	p.ensureRelayedStateLocked()
	p.servedRelayedBalance.Add(int64(fee.Cost()), now)
}

// ChargePeer applies an immediate resource charge to a peer. It is exposed
// for protocol-serving layers whose response is produced outside Overlay's
// inbound event handler.
func (o *Overlay) ChargePeer(peerID PeerID, fee resource.Charge, reason string) {
	if o == nil {
		return
	}
	o.chargeServePeer(peerID, fee, reason)
}

// PeerWithLedgerForRelay selects a ledger peer that has room for a relayed
// request from requester.
func (o *Overlay) PeerWithLedgerForRelay(
	target [32]byte,
	seq uint32,
	exclude PeerID,
	requester PeerID,
) (PeerID, bool) {
	return o.bestPeer(exclude, func(p *Peer) bool {
		return p.HasLedger(target, seq) && p.hasRelayedRequestRoom(requester)
	})
}

// PeerWithTxSetForRelay selects a tx-set peer that has room for a relayed
// request from requester.
func (o *Overlay) PeerWithTxSetForRelay(target [32]byte, exclude, requester PeerID) (PeerID, bool) {
	return o.bestPeer(exclude, func(p *Peer) bool {
		return p.HasTxSet(target) && p.hasRelayedRequestRoom(requester)
	})
}

// AddRelayedRequest records a request forwarded to peerID.
func (o *Overlay) AddRelayedRequest(
	peerID, requester PeerID,
	ledgerHash [32]byte,
	infoType message.LedgerInfoType,
	fee resource.Charge,
) bool {
	peer, ok := o.getPeer(peerID)
	return ok && peer.AddRelayedRequest(requester, ledgerHash, infoType, fee)
}

// CancelRelayedRequest removes a request whose relay send failed.
func (o *Overlay) CancelRelayedRequest(
	peerID, requester PeerID,
	ledgerHash [32]byte,
	infoType message.LedgerInfoType,
) {
	if peer, ok := o.getPeer(peerID); ok {
		peer.CancelRelayedRequest(requester, ledgerHash, infoType)
	}
}

// TakeRelayedRequest consumes a matching reply from peerID.
func (o *Overlay) TakeRelayedRequest(
	peerID, requester PeerID,
	ledgerHash [32]byte,
	infoType message.LedgerInfoType,
	replyBytes int,
) RelayedRequestAnswer {
	peer, ok := o.getPeer(peerID)
	if !ok {
		return RelayedRequestUnrequested
	}
	return peer.TakeRelayedRequest(requester, ledgerHash, infoType, replyBytes)
}

// AdmitRelayedRequest applies the serving-side minimum charge and allowance
// gate to peerID.
func (o *Overlay) AdmitRelayedRequest(peerID PeerID, fee resource.Charge) bool {
	peer, ok := o.getPeer(peerID)
	return ok && peer.AdmitRelayedRequest(fee)
}

// HasRelayedAllowance rechecks the serving-side allowance for peerID.
func (o *Overlay) HasRelayedAllowance(peerID PeerID) bool {
	peer, ok := o.getPeer(peerID)
	return ok && peer.HasRelayedAllowance()
}

// RecordServedRelayedReply records a reply-size fee against peerID's served
// relay balance.
func (o *Overlay) RecordServedRelayedReply(peerID PeerID, fee resource.Charge) {
	if peer, ok := o.getPeer(peerID); ok {
		peer.RecordServedRelayedReply(fee)
	}
}
