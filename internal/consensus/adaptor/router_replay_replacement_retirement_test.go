package adaptor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type replayReplacementRetirementFamily struct {
	retired atomic.Uint32
}

func (f *replayReplacementRetirementFamily) Fetch(context.Context, [32]byte) ([]byte, error) {
	return nil, nil
}

func (f *replayReplacementRetirementFamily) StoreBatch(context.Context, []shamap.FlushEntry) error {
	return nil
}

func (f *replayReplacementRetirementFamily) Retire(context.Context) error {
	f.retired.Add(1)
	return nil
}

func newReplayReplacementRetirementAcquisition(
	t *testing.T,
	c *catchupReplayCoordinator,
	seq uint32,
	hash [32]byte,
) (*inbound.Ledger, *replayReplacementRetirementFamily) {
	t.Helper()
	family := &replayReplacementRetirementFamily{}
	acquisition := inbound.New(hash, seq, 7, c.logger, inbound.WithFamily(family))
	c.registry.Track(acquisition)
	return acquisition, family
}

func TestStandardReplayBaseRetiresObsoleteReplacementAfterStoredAdvance(t *testing.T) {
	for _, tc := range []struct {
		name             string
		replacementIndex int
		matchingStep     bool
	}{
		{name: "at replacement", replacementIndex: 2, matchingStep: true},
		{name: "past replacement", replacementIndex: 1, matchingStep: true},
		{name: "unrelated recovery step", replacementIndex: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withPeerSessions(&testPeerSessions{}))
			_, err := f.svc.AcceptLedger(t.Context())
			require.NoError(t, err)
			base := f.svc.GetClosedLedger()
			links := buildStandardReplayTestChain(t, f.router, base, 4)
			for _, link := range links[:3] {
				storeRecoveryLedger(t, f.svc, link.ledger)
			}

			c := f.router.catchupReplay
			const generation = 41
			buffered := &standardReplayEntry{
				generation: generation,
				seq:        links[3].seq,
				hash:       links[3].hash,
				parentHash: links[2].hash,
			}
			replacementAcquisition, retirementFamily := newReplayReplacementRetirementAcquisition(
				t, c, links[tc.replacementIndex].seq, links[tc.replacementIndex].hash,
			)
			replacement := &standardReplayReplacement{
				generation:  generation,
				seq:         links[tc.replacementIndex].seq,
				hash:        links[tc.replacementIndex].hash,
				peerID:      7,
				acquisition: replacementAcquisition,
			}
			c.replay.replaySession = replaySession{
				generation:  generation,
				phase:       syncPivotReady,
				pivotSeq:    base.Sequence(),
				pivotHash:   base.Hash(),
				anchorSeq:   base.Sequence(),
				anchorHash:  base.Hash(),
				collectSeq:  base.Sequence(),
				collectHash: base.Hash(),
				targetSeq:   links[3].seq,
				targetHash:  links[3].hash,
				entries:     map[uint32]*standardReplayEntry{buffered.seq: buffered},
				replacement: replacement,
			}
			stepHash := [32]byte{0xee}
			if tc.matchingStep {
				stepHash = replacement.hash
			}
			c.recovery.consensus = consensusRecovery{targetHash: links[3].hash, stepHash: stepHash}
			c.acquisitionMu.Lock()
			identity := c.replay.identityLocked()
			c.acquisitionMu.Unlock()

			// No peer is available and no suffix is ready; the only progress comes
			// from the complete locally stored prefix.
			_, connected := c.admission.resolveAcquisitionPeer(replacement.seq, replacement.hash, replacement.peerID)
			require.False(t, connected)
			_, updated, current := c.replay.base(f.svc, base, links[3].seq, links[3].hash)
			require.True(t, current)
			require.Equal(t, identity.generation, updated.generation)
			require.Equal(t, links[2].seq, updated.anchorSeq)
			require.Equal(t, links[2].hash, updated.anchorHash)
			require.Same(t, buffered, c.replay.entries[buffered.seq])
			require.Nil(t, c.replay.replacement)
			require.Nil(t, c.registry.Find(replacement.hash))
			require.Equal(t, uint32(1), retirementFamily.retired.Load())
			if tc.matchingStep {
				assert.Zero(t, c.recovery.consensus.stepHash)
			} else {
				assert.Equal(t, stepHash, c.recovery.consensus.stepHash)
			}
			assert.Zero(t, c.FastSyncMetrics().ReplayPipelineReadyDepth)
			assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
		})
	}
}

func TestRetryStandardReplayReplacementRetiresObsoleteBeforeRetryGates(t *testing.T) {
	cases := []struct {
		name    string
		retryAt bool
		tracked bool
	}{
		{name: "cooldown", retryAt: true, tracked: true},
		{name: "no peer", tracked: false},
		{name: "tracked live acquisition", tracked: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withReplaySupport(), withPeerSessions(&testPeerSessions{}))
			base := f.svc.GetClosedLedger()
			seq := base.Sequence() + 1
			hash := [32]byte{0xa2}
			c := f.router.catchupReplay
			var acquisition *inbound.Ledger
			var retirementFamily *replayReplacementRetirementFamily
			if tc.tracked {
				acquisition, retirementFamily = newReplayReplacementRetirementAcquisition(t, c, seq, hash)
			}
			now := time.Unix(100, 0)
			replacement := &standardReplayReplacement{
				generation:  7,
				seq:         seq,
				hash:        hash,
				peerID:      7,
				acquisition: acquisition,
			}
			if tc.retryAt {
				replacement.retryAt = now.Add(time.Hour)
			}
			c.replay.replaySession = replaySession{
				generation:  7,
				phase:       syncAcquiringPivot,
				anchorSeq:   seq,
				anchorHash:  hash,
				targetSeq:   seq,
				targetHash:  hash,
				replacement: replacement,
			}
			c.recovery.consensus.stepHash = hash
			_, connected := c.admission.resolveAcquisitionPeer(replacement.seq, replacement.hash, replacement.peerID)
			require.False(t, connected)

			c.recovery.retryReplacement(now)

			assert.Nil(t, c.replay.replacement)
			assert.Zero(t, c.recovery.consensus.stepHash)
			if tc.tracked {
				assert.Nil(t, c.registry.Find(hash))
				assert.Equal(t, uint32(1), retirementFamily.retired.Load())
			}
			assert.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
		})
	}
}

func TestRetryStandardReplayReplacementWaitsForReplayCommitBeforeRetirement(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	seq := base.Sequence() + 1
	hash := [32]byte{0xa3}
	c := f.router.catchupReplay
	acquisition, retirementFamily := newReplayReplacementRetirementAcquisition(t, c, seq, hash)
	replacement := &standardReplayReplacement{
		generation:  9,
		seq:         seq,
		hash:        hash,
		acquisition: acquisition,
	}
	c.replay.replaySession = replaySession{
		generation:  9,
		phase:       syncAcquiringPivot,
		anchorSeq:   seq,
		anchorHash:  hash,
		replacement: replacement,
	}
	c.recovery.consensus.stepHash = hash

	done := make(chan struct{})
	func() {
		defer c.holdCommit()()
		go func() {
			c.recovery.retryReplacement(time.Now())
			close(done)
		}()
		select {
		case <-done:
			t.Fatal("replacement retry returned while replay commit was held")
		case <-time.After(50 * time.Millisecond):
		}
		c.acquisitionMu.Lock()
		assert.Same(t, replacement, c.replay.replacement)
		c.acquisitionMu.Unlock()
		assert.Zero(t, retirementFamily.retired.Load())
	}()

	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("replacement retry did not finish after replay commit release")
	}
	assert.Nil(t, c.replay.replacement)
	assert.Equal(t, uint32(1), retirementFamily.retired.Load())
}

func TestReplayReplacementLateCallbacksCannotRetireFreshSameHashAcquisition(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	base := f.svc.GetClosedLedger()
	seq := base.Sequence() + 1
	hash := [32]byte{0xa4}
	c := f.router.catchupReplay

	oldAcquisition, oldFamily := newReplayReplacementRetirementAcquisition(t, c, seq, hash)
	oldReplacement := &standardReplayReplacement{
		generation:  1,
		seq:         seq,
		hash:        hash,
		acquisition: oldAcquisition,
	}
	c.replay.replaySession = replaySession{
		generation:  1,
		phase:       syncPivotReady,
		anchorSeq:   seq,
		anchorHash:  hash,
		targetSeq:   seq,
		targetHash:  hash,
		replacement: oldReplacement,
	}
	oldIdentity := c.replay.identityLocked()
	c.recovery.retryReplacement(time.Now())
	require.Nil(t, c.replay.replacement)
	c.recovery.retryReplacement(time.Now())
	require.Equal(t, uint32(1), oldFamily.retired.Load())

	newAcquisition, newFamily := newReplayReplacementRetirementAcquisition(t, c, seq, hash)
	newReplacement := &standardReplayReplacement{
		generation:  2,
		seq:         seq,
		hash:        hash,
		acquisition: newAcquisition,
	}
	c.replay.generation = 2
	c.replay.anchorSeq, c.replay.anchorHash = base.Sequence(), base.Hash()
	c.replay.replacement = newReplacement
	c.recovery.consensus = consensusRecovery{targetHash: hash, stepHash: hash}
	currentIdentity := c.replay.identityLocked()

	_, current := c.replay.cancelIfCurrent(oldIdentity, "late_stale_cancellation")
	require.False(t, current)
	require.False(t, c.recovery.failReplacement(oldAcquisition, errors.New("late failure")))
	require.False(t, c.recovery.completeReplacement(oldAcquisition, nil, nil))
	c.failInboundAcquisition(oldAcquisition)

	assert.Equal(t, currentIdentity, c.replay.identityLocked())
	assert.Same(t, newAcquisition, c.registry.Find(hash))
	assert.Same(t, newReplacement, c.replay.replacement)
	assert.Equal(t, hash, c.recovery.consensus.stepHash)
	assert.Equal(t, uint32(1), oldFamily.retired.Load())
	assert.Zero(t, newFamily.retired.Load())
}
