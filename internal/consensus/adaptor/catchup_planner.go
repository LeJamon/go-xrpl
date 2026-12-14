package adaptor

import "time"

type catchupAction uint8

const (
	catchupIdle catchupAction = iota
	catchupDiscoverHeaders
	catchupContinuePivot
	catchupAcquireTarget
	catchupReplayChain
	catchupAcquireChild
	catchupWaitForLinkage
	catchupFollowRecovery
	catchupFreezePivot
)

// catchupState is a snapshot for one target. A declined attempt removes only
// that candidate so the next call can select a fallback in the same turn.
type catchupState struct {
	target                 catchupTarget
	base                   uint32
	initial, provisional   bool
	missingHeaders         bool
	phase                  syncPhase
	held, childHeld        bool
	exact                  bool
	inFlight               int
	linked, replayPeer     bool
	next                   ledgerHashEntry
	baseHash, recordedHash [32]byte
	tipHasParent           bool
	peerEvidence           bool
	linkageAge             time.Duration
	recoveryMiss           bool
}

func planCatchup(s catchupState) catchupAction {
	// An exact consensus hash can be acquired before its sequence is known.
	if s.exact {
		if s.inFlight >= maxConcurrentCatchup {
			return catchupIdle
		}
		if s.linked {
			return catchupAcquireChild
		}
		return catchupAcquireTarget
	}

	t := s.target
	full := s.inFlight >= maxConcurrentSpeculativeCatchup
	switch {
	case t.seq == 0:
		return catchupIdle
	case s.missingHeaders:
		return catchupDiscoverHeaders
	case s.phase.isActive():
		return catchupContinuePivot
	case t.seq <= s.base:
		if t.source == catchupSourceQuorum && !s.held && !full {
			return catchupAcquireTarget
		}
		return catchupIdle
	}
	gap := t.seq - s.base
	peer := t.source == catchupSourcePeer
	if peer && !s.initial && !s.provisional && gap == 1 {
		return catchupIdle
	}
	if gap <= maxForwardDeltaGap && s.linked && !s.replayPeer {
		return catchupReplayChain
	}
	if full {
		return catchupIdle
	}
	if s.useClosedLedger() && gap <= maxForwardDeltaGap && !s.childHeld && s.childLinked() {
		return catchupAcquireChild
	}
	wait := gap > 1 && gap <= maxForwardDeltaGap && s.linkageAge < catchupLinkageGracePeriod && s.linkagePending()
	if s.pendingPeerEvidence() && wait {
		return catchupWaitForLinkage
	}
	if !s.recoveryMiss {
		return catchupFollowRecovery
	}
	if s.provisional && wait {
		return catchupWaitForLinkage
	}
	return catchupFreezePivot
}

// Peer hints and provisional ledgers follow the observed close. Trusted
// targets can replay from the validated base after a local fork.
func (s catchupState) useClosedLedger() bool {
	return s.target.source == catchupSourcePeer || s.provisional
}

func (s catchupState) pendingPeerEvidence() bool {
	return s.peerEvidence && s.target.source == catchupSourcePeer && !s.initial && !s.provisional
}

func (s catchupState) childLinked() bool {
	if s.next.hash == ([32]byte{}) {
		return false
	}
	if s.next.haveParent {
		return s.next.parentHash == s.baseHash
	}
	return s.provisional || s.recordedHash != ([32]byte{}) && s.recordedHash == s.baseHash
}

func (s catchupState) linkagePending() bool {
	if s.next.hash == ([32]byte{}) {
		return !s.tipHasParent
	}
	return !s.next.haveParent && s.recordedHash == ([32]byte{})
}
