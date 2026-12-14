package adaptor

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/stretchr/testify/require"
)

func TestHeaderDiscoveryPreservesVerifiedReplayPipeline(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 3)
	armStandardReplayTestPipeline(t, r, a, sender, links)
	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.True(t, r.catchupReplay.replay.phase.isPivotReady())
	generation := r.catchupReplay.replay.generation

	startTestHeaderDiscovery(t, r, base.Sequence(), links[len(links)-1], 7, catchupSourceQuorum)
	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Equal(t, generation, r.catchupReplay.replay.generation)
	require.NotNil(t, r.catchupReplay.registry.Find(links[0].hash))
	require.NotNil(t, r.catchupReplay.registry.Find(links[1].hash))

	for i := len(links) - 1; i >= 0; i-- {
		sendTestHeaderReply(t, r, 7, links[i])
	}
	require.Nil(t, r.catchupReplay.headerDiscovery.session)
	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Equal(t, generation, r.catchupReplay.replay.generation)
	require.NotNil(t, r.catchupReplay.registry.Find(links[0].hash))
	require.NotNil(t, r.catchupReplay.registry.Find(links[1].hash))
}

func TestHeaderDiscoveryRetiresContradictoryVerifiedReplayPipeline(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 3)
	armStandardReplayTestPipeline(t, r, a, sender, links)
	require.True(t, r.catchupReplay.replay.phase.isActive())

	contradictory := buildAlternativeReplaySuccessor(t, base, 2*time.Second)
	startTestHeaderDiscovery(t, r, base.Sequence(), contradictory, 7, catchupSourceQuorum)
	require.False(t, r.catchupReplay.replay.phase.isActive())
	for _, link := range links {
		require.Nil(t, r.catchupReplay.registry.Find(link.hash))
	}
}

func TestStandardReplayBaseConsumesStoredPrefixAndKeepsPreparedSuffix(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 3)
	armStandardReplayTestPipeline(t, r, a, sender, links)
	completeStandardReplayTestLink(t, r, links[2])
	completeStandardReplayTestLink(t, r, links[1])
	storeRecoveryLedger(t, svc, links[0].ledger)

	_, identity, current := r.catchupReplay.replay.base(svc, base, links[2].seq, links[2].hash)
	require.True(t, current)
	require.True(t, identity.phase.isActive())
	require.Equal(t, links[0].seq, identity.anchorSeq)
	require.Equal(t, links[0].hash, identity.anchorHash)
	require.Nil(t, r.catchupReplay.replay.entries[links[0].seq])
	require.NotNil(t, r.catchupReplay.replay.entries[links[1].seq])
	require.NotNil(t, r.catchupReplay.replay.entries[links[2].seq])
	require.Nil(t, r.catchupReplay.registry.Find(links[0].hash))
	require.True(t, r.catchupReplay.replay.phase.isApplying())
	require.Len(t, r.catchupReplay.replay.drainWake, 1)
}

func TestHeaderDiscoveryKeepsPreparedTailWhenTrustedTargetFallsBehind(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 5)
	armStandardReplayTestPipeline(t, r, a, sender, links)
	oldTarget := links[len(links)-1]

	startTestHeaderDiscovery(t, r, base.Sequence(), links[2], 7, catchupSourceQuorum)
	for i := 2; i >= 0; i-- {
		sendTestHeaderReply(t, r, 7, links[i])
	}

	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Equal(t, oldTarget.seq, r.catchupReplay.replay.targetSeq)
	require.Equal(t, oldTarget.hash, r.catchupReplay.replay.targetHash)
	require.NotNil(t, r.catchupReplay.replay.entries[links[3].seq])
	require.NotNil(t, r.catchupReplay.replay.entries[links[4].seq])
}

func TestHeaderDiscoveryKeepsTailBeyondPreparedWindowWhenTargetFallsBehind(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, standardReplayPipelineWindow)
	armStandardReplayTestPipeline(t, r, a, sender, links)

	// The active target is beyond the resident window. Header discovery proves
	// only a lower target, so entries after that target must remain the next
	// verified frontier rather than being cleared when the lower target drains.
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.replay.targetSeq = base.Sequence() + 100
	r.catchupReplay.replay.targetHash = [32]byte{0xa1}
	r.catchupReplay.acquisitionMu.Unlock()

	startTestHeaderDiscovery(t, r, base.Sequence(), links[4], 7, catchupSourceQuorum)
	for i := 4; i >= 0; i-- {
		sendTestHeaderReply(t, r, 7, links[i])
	}

	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Equal(t, links[standardReplayPipelineWindow-1].seq, r.catchupReplay.replay.targetSeq)
	require.Equal(t, links[standardReplayPipelineWindow-1].hash, r.catchupReplay.replay.targetHash)
	for i := 5; i < len(links); i++ {
		require.NotNil(t, r.catchupReplay.replay.entries[links[i].seq])
	}
}

func TestHeaderDiscoverySuffixRetirementLogsIdentity(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 3)
	armStandardReplayTestPipeline(t, r, a, sender, links)

	var logs bytes.Buffer
	r.logger = slog.New(slog.NewTextHandler(&logs, nil))
	r.catchupReplay.logger = r.logger
	r.catchupReplay.acquisitionMu.Lock()
	r.catchupReplay.replay.entries[links[1].seq].parentHash = [32]byte{0xff}
	generation := r.catchupReplay.replay.generation
	r.catchupReplay.acquisitionMu.Unlock()

	r.catchupReplay.replay.reconcileAfterHeaderDiscovery(
		base.Sequence(),
		base.Hash(),
		links[0].seq,
		links[0].hash,
		[]header.LedgerHeader{links[0].ledger.Header()},
	)

	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Equal(t, links[0].seq, r.catchupReplay.replay.targetSeq)
	require.Nil(t, r.catchupReplay.replay.entries[links[1].seq])
	require.Nil(t, r.catchupReplay.replay.entries[links[2].seq])
	require.Contains(t, logs.String(), "reason=header_discovery_conflict")
	require.Contains(t, logs.String(), "generation="+fmt.Sprint(generation))
	require.Contains(t, logs.String(), "discarded_entries=2")
}

func TestContinueFrozenPivotRecoveryKeepsPreparedTailForLowerTarget(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 3)
	armStandardReplayTestPipeline(t, r, a, sender, links)

	r.catchupReplay.view.setTarget(catchupTarget{
		seq:    links[0].seq,
		hash:   links[0].hash,
		peerID: 7,
		source: catchupSourceQuorum,
	})
	require.True(t, r.catchupReplay.recovery.continueFrozenPivotRecovery(links[0].seq, links[0].hash, 7))
	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.NotNil(t, r.catchupReplay.replay.entries[links[1].seq])
	require.NotNil(t, r.catchupReplay.replay.entries[links[2].seq])
}

func TestStandardReplayCancellationLogsIdentity(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	links := buildStandardReplayTestChain(t, r, svc.GetClosedLedger(), 3)
	armStandardReplayTestPipeline(t, r, a, sender, links)

	var logs bytes.Buffer
	r.logger = slog.New(slog.NewTextHandler(&logs, nil))
	r.catchupReplay.logger = r.logger
	identity := r.catchupReplay.replay.identityLocked()
	_, current := r.catchupReplay.replay.cancelIfCurrent(identity, "test_conflict")
	require.True(t, current)
	require.Contains(t, logs.String(), "reason=test_conflict")
	require.Contains(t, logs.String(), "generation=1")
	require.Contains(t, logs.String(), "anchor_seq=")
	require.Contains(t, logs.String(), "target_seq=")
	require.Contains(t, logs.String(), "discarded_entries=3")
}

func TestStandardReplayAnchorAdvanceRejectsLateConflictingLinkAtomically(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 3)
	armStandardReplayTestPipeline(t, r, a, sender, links)
	identity := r.catchupReplay.replay.identityLocked()
	firstAcquisition := r.catchupReplay.registry.Find(links[0].hash)
	require.NotNil(t, firstAcquisition)
	contradictory := buildAlternativeReplaySuccessor(t, links[0].ledger, 2*time.Second)

	updated, retirement, current := r.catchupReplay.replay.advanceAnchor(identity, []standardReplayLink{
		{seq: links[0].seq, hash: links[0].hash, parentHash: base.Hash()},
		{seq: contradictory.seq, hash: contradictory.hash, parentHash: links[0].hash},
	}, contradictory.ledger)
	require.False(t, current)
	require.Equal(t, identity, updated)
	require.Empty(t, retirement.ledgers)
	require.Equal(t, base.Sequence(), r.catchupReplay.replay.anchorSeq)
	require.Equal(t, base.Hash(), r.catchupReplay.replay.anchorHash)
	require.Same(t, firstAcquisition, r.catchupReplay.registry.Find(links[0].hash))
	require.NotNil(t, r.catchupReplay.replay.entries[links[0].seq])
}

func TestHeaderDiscoveryPreservesPipelineAlreadyPastFrozenTarget(t *testing.T) {
	r, a, sender, svc := makeRouter(t)
	_, err := svc.AcceptLedger(t.Context())
	require.NoError(t, err)
	base := svc.GetClosedLedger()
	links := buildStandardReplayTestChain(t, r, base, 5)
	armStandardReplayTestPipeline(t, r, a, sender, links)
	startTestHeaderDiscovery(t, r, base.Sequence(), links[2], 7, catchupSourceQuorum)

	for i := 0; i < 4; i++ {
		storeRecoveryLedger(t, svc, links[i].ledger)
	}
	_, identity, current := r.catchupReplay.replay.base(svc, base, links[4].seq, links[4].hash)
	require.True(t, current)
	require.True(t, identity.phase.isActive())
	require.Equal(t, links[3].seq, identity.anchorSeq)

	for i := 2; i >= 0; i-- {
		sendTestHeaderReply(t, r, 7, links[i])
	}
	require.True(t, r.catchupReplay.replay.phase.isActive())
	require.Equal(t, links[3].seq, r.catchupReplay.replay.anchorSeq)
	require.NotNil(t, r.catchupReplay.replay.entries[links[4].seq])
}
