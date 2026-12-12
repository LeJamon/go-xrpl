package adaptor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/stretchr/testify/require"
)

type blockedReplayRootFamily struct {
	shamap.Family
	root    [32]byte
	blocked atomic.Bool
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (f *blockedReplayRootFamily) Fetch(ctx context.Context, hash [32]byte) ([]byte, error) {
	if f.blocked.Load() && hash == f.root {
		f.once.Do(func() { close(f.entered) })
		// Keep the read alive after cancellation to check ownership until I/O returns.
		<-f.resume
	}
	return f.Family.Fetch(ctx, hash)
}

func TestReplayCancellationKeepsActiveDrainMemoryUntilItReturns(t *testing.T) {
	svc := newTestService(t)
	t.Cleanup(svc.Stop)
	target := paymentReplayLedger(t, svc.GetClosedLedger())
	hash := target.Hash()
	parent := shamap.NewAcquisitionBudget(2 << 30)
	budget, err := shamap.NewAcquisitionBudgetWithParent(2<<30, parent)
	require.NoError(t, err)
	base := backend.NewMemory()
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	family := &blockedReplayRootFamily{Family: base, root: target.Header().TxHash, entered: make(chan struct{}), resume: make(chan struct{})}
	release := sync.OnceFunc(func() { close(family.resume) })
	defer release()
	f := newRouterFixture(t, withService(svc), withReplaySupport(), withAcquisitionMemory(budget), withAcquisitionFamily(family))
	store := f.router.catchupReplay.acquisitionStore
	store.start(t.Context())
	t.Cleanup(store.stopDrain)
	head := standardReplayTestLink{seq: target.Sequence(), hash: hash, ledger: target,
		response: &message.ReplayDeltaResponse{LedgerHeader: header.AddRaw(target.Header(), false)}}
	tail := buildAlternativeReplaySuccessor(t, target, time.Second)
	c := f.router.catchupReplay
	c.recordSeqHash(head.seq, head.hash, target.ParentHash(), true)
	c.recordSeqHash(tail.seq, tail.hash, head.hash, true)
	f.net.peerSupportsReplay = func(uint64) bool { return false }
	trackCatchupPeer(f.router, 7, tail.seq, tail.hash)
	require.True(t, c.tryArmStandardReplayPipeline(f.svc, f.svc.GetClosedLedger(), tail.seq, tail.hash, 7))
	c.standardReplay.phase = standardReplayAcquiringPivot
	completePaymentReplayTestLink(t, f.router, head, target)
	entry := c.standardReplay.entries[head.seq]
	require.True(t, entry.durable)
	family.blocked.Store(true)
	c.standardReplay.phase = standardReplayPivotReady
	done := make(chan struct{})
	go func() { c.drainStandardReplayPipeline(); close(done) }()
	select {
	case <-family.entered:
	case <-time.After(progressTimeout):
		t.Fatal("replay drain did not reach the cold transaction root")
	}
	c.acquisitionMu.Lock()
	identity := c.standardReplayIdentityLocked()
	c.acquisitionMu.Unlock()
	_, canceled := c.cancelStandardReplayPipelineIdentity(identity, "test_cancellation")
	require.True(t, canceled)
	require.GreaterOrEqual(t, budget.Snapshot().Used, uint64(standardReplayProcessingBytes+standardReplayEntryMetadataBytes),
		"the active reader must retain its entry and processing admission after cancellation")
	require.False(t, budget.Close(), "cancellation cannot close a budget still owned by the reader")
	release()
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("canceled drain did not finish after its read returned")
	}
	require.False(t, f.svc.ReplayBlocked())
	f.router.StopAcquisitions()
	store.stopDrain()
	require.Zero(t, budget.Snapshot().Used)
	require.True(t, f.router.CloseAcquisitionMemoryBudget())
	require.Zero(t, parent.Snapshot().Used)
}
