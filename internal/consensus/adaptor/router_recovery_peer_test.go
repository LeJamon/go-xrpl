package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPendingFrozenPivotWaitsForConnectedPeerAfterCapacityDeferral(t *testing.T) {
	for _, tc := range []struct {
		name        string
		peerID      peermanagement.PeerID
		admitStatus bool
	}{
		{name: "original peer reconnects", peerID: 7, admitStatus: true},
		{name: "alternative peer connects", peerID: 8, admitStatus: true},
		{name: "alternative peer connects before status", peerID: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{7: true}}
			r, sender, svc := makeProvisionalWarmRouter(t, withPeerSessions(sessions))
			c := r.catchupReplay
			occupiedSeq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
			occupiedHash, targetHash := [32]byte{0xa1}, [32]byte{0xa2}
			targetSeq := occupiedSeq + 2
			trackCatchupPeer(r, 7, targetSeq, targetHash)
			c.startLedgerAcquisitionLegacy(occupiedSeq, occupiedHash, 7)
			require.NotNil(t, c.registry.Find(occupiedHash))
			c.recordValidationCatchupTarget(targetSeq, targetHash, 7, catchupSourceQuorum)
			generation := c.replay.generation
			require.False(t, c.recovery.beginFrozenPivotRecovery(targetSeq, targetHash, 7))
			intent := frozenPivotPendingIntent{seq: targetSeq, hash: targetHash, peerID: 7}
			require.Equal(t, intent, c.recovery.pendingFrozenPivot)
			require.Len(t, sender.legacyCalls(), 1)

			sessions.set(7, false)
			r.HandlePeerDisconnect(7)
			c.registry.Remove(occupiedHash, false)
			require.Empty(t, c.registry.Active())
			for range 20 {
				r.maintenanceTick()
				require.Empty(t, c.registry.Active())
				require.Equal(t, generation, c.replay.generation)
				require.False(t, c.replay.phase.isActive())
				require.Equal(t, intent, c.recovery.pendingFrozenPivot)
				require.False(t, c.admission.catchupRetryBlocked(targetHash, time.Now()))
			}
			assert.Len(t, sender.legacyCalls(), 1)
			assert.Empty(t, sender.replayCalls())

			sessions.set(tc.peerID, true)
			sender.mu.Lock()
			sender.acquisitionPeers = []uint64{uint64(tc.peerID)}
			sender.mu.Unlock()
			r.handlePeerConnect(tc.peerID)
			if tc.admitStatus {
				trackCatchupPeer(r, tc.peerID, targetSeq, targetHash)
			} else {
				require.Empty(t, c.view.Peers())
			}
			r.maintenanceTick()

			require.True(t, c.replay.phase.isActive())
			assert.Equal(t, generation+1, c.replay.generation)
			assert.Equal(t, targetHash, c.replay.pivotHash)
			assert.Empty(t, c.recovery.pendingFrozenPivot)
			require.NotNil(t, c.registry.Find(targetHash))
			calls := sender.legacyCalls()
			require.Len(t, calls, 2)
			assert.Equal(t, uint64(tc.peerID), calls[1].peerID)
			assert.Equal(t, targetHash, calls[1].hash)
			assert.Equal(t, targetSeq, calls[1].seq)
		})
	}
}

func TestHashOnlyConsensusAcquisitionUsesPeerWithoutAdmittedStatus(t *testing.T) {
	for _, tc := range []struct {
		name          string
		receiveStatus bool
	}{
		{name: "before status"},
		{name: "status awaiting corroboration", receiveStatus: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withPeerSessions(&testPeerSessions{connected: map[peermanagement.PeerID]bool{7: true}}))
			r, svc := f.router, f.svc
			c := r.catchupReplay
			f.net.selectLedgerPeers = ledgerPeers(7)
			r.handlePeerConnect(7)
			hash := [32]byte{0xa4}
			if tc.receiveStatus {
				seq := svc.GetClosedLedgerIndex() + maxForwardDeltaGap + 1
				r.handleMessage(statusChangeMessage(t, 7, seq, hash))
				_, staged := c.view.candidate(7)
				require.True(t, staged)
			}
			require.Empty(t, c.view.Peers())
			require.NoError(t, c.requestConsensusLedger(consensus.LedgerID(hash)))

			acquisition := c.registry.Find(hash)
			require.NotNil(t, acquisition)
			assert.True(t, acquisition.SequenceInitiallyUnknown())
			assert.Zero(t, acquisition.Seq())
			assert.Equal(t, hash, c.recovery.consensus.targetHash)
			assert.Equal(t, hash, c.recovery.consensus.stepHash)
			assert.False(t, c.replay.phase.isActive())
			assert.Equal(t, []netCall{{method: "RequestLedgerBaseFromPeer", peer: 7, hash: hash}}, f.net.calls("RequestLedgerBaseFromPeer"))
		})
	}
}

func TestPendingFrozenPivotJoinsExistingAcquisitionWithoutPeers(t *testing.T) {
	sessions := &testPeerSessions{connected: map[peermanagement.PeerID]bool{7: true}}
	r, sender, svc := makeProvisionalWarmRouter(t, withPeerSessions(sessions))
	c := r.catchupReplay
	seq, hash := svc.GetClosedLedgerIndex()+maxForwardDeltaGap+1, [32]byte{0xa3}
	c.startLedgerAcquisitionLegacy(seq, hash, 7)
	existing := c.registry.Find(hash)
	require.NotNil(t, existing)
	c.acquisitionMu.Lock()
	c.recovery.rememberFrozenPivotPendingLocked(seq, hash, 7)
	c.acquisitionMu.Unlock()
	generation := c.replay.generation
	sessions.set(7, false)
	r.HandlePeerDisconnect(7)

	require.True(t, c.recovery.retryPendingFrozenPivot())
	assert.Same(t, existing, c.registry.Find(hash))
	assert.Equal(t, generation+1, c.replay.generation)
	assert.True(t, c.replay.phase.isActive())
	assert.Equal(t, hash, c.replay.pivotHash)
	assert.Empty(t, c.recovery.pendingFrozenPivot)
	assert.Len(t, sender.legacyCalls(), 1)
}

func TestPendingFrozenPivotUsesCompleteLocalLedgerWithoutPeers(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport(), withPeerSessions(&testPeerSessions{connected: make(map[peermanagement.PeerID]bool)}))
	r, svc := f.router, f.svc
	c := r.catchupReplay
	_, candidate, hash, seq := buildSuccessorAgainstParent(t, svc.GetClosedLedger())
	storeRecoveryLedger(t, svc, candidate)
	_, _, _, err := c.recovery.localReplayReplacementCandidate(seq, hash)
	require.NoError(t, err)
	c.acquisitionMu.Lock()
	c.recovery.rememberFrozenPivotPendingLocked(seq, hash, 7)
	c.acquisitionMu.Unlock()
	generation := c.replay.generation

	assert.False(t, c.recovery.retryPendingFrozenPivot())
	assert.Empty(t, c.recovery.pendingFrozenPivot)
	assert.Empty(t, c.registry.Active())
	assert.Equal(t, generation, c.replay.generation)
	assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	assert.Empty(t, f.net.calls("RequestReplayDelta"))
}
