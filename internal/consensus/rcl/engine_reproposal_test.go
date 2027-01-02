package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
)

// A proposing node whose position hasn't changed but has gone stale (older
// than ProposeInterval) must re-broadcast it with a bumped seq, so peers
// don't prune it at ProposeFreshness during a long round (rippled
// Consensus.h:1636-1642).
func TestEngine_UpdatePosition_FreshnessRepropose(t *testing.T) {
	adaptor := newMockAdaptor()
	adaptor.validator = true
	adaptor.opMode = consensus.OpModeFull

	engine := NewEngine(adaptor, DefaultConfig())
	ctx := t.Context()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer engine.Stop()

	round := consensus.RoundID{Seq: 101, ParentHash: consensus.LedgerID{1}}
	engine.StartRound(round, true)

	engine.mu.Lock()
	engine.setMode(consensus.ModeProposing)
	engine.disputeTracker = newDisputeTracker()
	set := buildMockTxSet(consensus.TxSetID{0x5E})
	engine.ourTxSet = set
	// Position last emitted well beyond ProposeInterval ago.
	engine.state.OurPosition = &consensus.Proposal{
		Round:     round,
		Position:  1,
		TxSet:     set.ID(),
		Timestamp: engine.adaptor.Now().Add(-engine.timing.ProposeInterval - time.Second),
	}
	adaptor.mu.Lock()
	adaptor.proposalsBroadcast = nil
	adaptor.mu.Unlock()

	engine.updatePosition()
	engine.updateCloseTimePosition()
	engine.publishPositionLocked(engine.adaptor.Now())
	newSeq := engine.state.OurPosition.Position
	engine.mu.Unlock()

	adaptor.mu.RLock()
	n := len(adaptor.proposalsBroadcast)
	adaptor.mu.RUnlock()

	if n != 1 {
		t.Fatalf("stale unchanged position must be re-broadcast once, got %d", n)
	}
	if newSeq != 2 {
		t.Fatalf("re-proposal must bump the position seq to 2, got %d", newSeq)
	}
}

// A fresh position (updated within ProposeInterval) must NOT be re-broadcast.
func TestEngine_UpdatePosition_FreshPositionNoRepropose(t *testing.T) {
	adaptor := newMockAdaptor()
	adaptor.validator = true
	adaptor.opMode = consensus.OpModeFull

	engine := NewEngine(adaptor, DefaultConfig())
	ctx := t.Context()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer engine.Stop()

	round := consensus.RoundID{Seq: 101, ParentHash: consensus.LedgerID{1}}
	engine.StartRound(round, true)

	engine.mu.Lock()
	engine.setMode(consensus.ModeProposing)
	engine.disputeTracker = newDisputeTracker()
	set := buildMockTxSet(consensus.TxSetID{0x5E})
	engine.ourTxSet = set
	engine.state.OurPosition = &consensus.Proposal{
		Round:     round,
		Position:  1,
		TxSet:     set.ID(),
		Timestamp: engine.adaptor.Now(), // fresh
	}
	adaptor.mu.Lock()
	adaptor.proposalsBroadcast = nil
	adaptor.mu.Unlock()

	engine.updatePosition()
	engine.updateCloseTimePosition()
	engine.publishPositionLocked(engine.adaptor.Now())
	engine.mu.Unlock()

	adaptor.mu.RLock()
	n := len(adaptor.proposalsBroadcast)
	adaptor.mu.RUnlock()
	if n != 0 {
		t.Fatalf("a fresh unchanged position must not be re-broadcast, got %d", n)
	}
}

// leaveConsensusLocked must broadcast a seqLeave bow-out so peers drop our
// position immediately (rippled Consensus.h:1807-1810), instead of leaving
// them to prune it at ProposeFreshness.
func TestEngine_LeaveConsensus_BroadcastsBowOut(t *testing.T) {
	adaptor := newMockAdaptor()
	adaptor.validator = true
	adaptor.opMode = consensus.OpModeFull

	engine := NewEngine(adaptor, DefaultConfig())
	ctx := t.Context()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer engine.Stop()

	round := consensus.RoundID{Seq: 101, ParentHash: consensus.LedgerID{1}}
	engine.StartRound(round, true)

	engine.mu.Lock()
	engine.setMode(consensus.ModeProposing)
	set := buildMockTxSet(consensus.TxSetID{0x5E})
	engine.state.OurPosition = &consensus.Proposal{
		Round: round, Position: 3, TxSet: set.ID(), Timestamp: engine.adaptor.Now(),
	}
	adaptor.mu.Lock()
	adaptor.proposalsBroadcast = nil
	adaptor.mu.Unlock()

	engine.leaveConsensusLocked()
	modeAfter := engine.mode
	engine.mu.Unlock()

	adaptor.mu.RLock()
	defer adaptor.mu.RUnlock()
	if len(adaptor.proposalsBroadcast) != 1 {
		t.Fatalf("leaveConsensus must broadcast one bow-out, got %d", len(adaptor.proposalsBroadcast))
	}
	if got := adaptor.proposalsBroadcast[0].Position; got != 0xFFFFFFFF {
		t.Fatalf("bow-out must carry seqLeave (0xFFFFFFFF), got %d", got)
	}
	if modeAfter != consensus.ModeObserving {
		t.Fatalf("leaveConsensus must drop to Observing, got %v", modeAfter)
	}
}

func TestEngine_TimerEntry_BowsOutWhenOperatingModeLosesFull(t *testing.T) {
	adaptor := newMockAdaptor()
	engine := NewEngine(adaptor, DefaultConfig())
	round := consensus.RoundID{Seq: 101, ParentHash: consensus.LedgerID{1}}
	engine.StartRound(round, true)

	engine.mu.Lock()
	engine.prevLedger = adaptor.lastLCL
	engine.setMode(consensus.ModeProposing)
	set := buildMockTxSet(consensus.TxSetID{0x5E})
	engine.state.OurPosition = &consensus.Proposal{
		Round: round, Position: 3, TxSet: set.ID(), Timestamp: engine.adaptor.Now(),
	}
	engine.mu.Unlock()
	adaptor.mu.Lock()
	adaptor.proposalsBroadcast = nil
	adaptor.opMode = consensus.OpModeConnected
	adaptor.mu.Unlock()

	engine.timerEntry()

	if got := engine.Mode(); got != consensus.ModeObserving {
		t.Fatalf("operating-mode demotion must bow out, got %v", got)
	}
	adaptor.mu.RLock()
	defer adaptor.mu.RUnlock()
	if len(adaptor.proposalsBroadcast) != 1 {
		t.Fatalf("operating-mode demotion must broadcast one bow-out, got %d", len(adaptor.proposalsBroadcast))
	}
	if got := adaptor.proposalsBroadcast[0].Position; got != 0xFFFFFFFF {
		t.Fatalf("demotion proposal must carry seqLeave, got %d", got)
	}
}

func TestEngine_TimerEntry_FreezesAcceptedRoundWhileBuildingLedger(t *testing.T) {
	adaptor := newMockAdaptor()
	engine := NewEngine(adaptor, DefaultConfig())
	round := consensus.RoundID{Seq: 101, ParentHash: consensus.LedgerID{1}}
	if err := engine.StartRound(round, true); err != nil {
		t.Fatalf("StartRound: %v", err)
	}

	engine.mu.Lock()
	engine.phase = consensus.PhaseAccepted
	engine.buildInProgress = true
	engine.setMode(consensus.ModeProposing)
	set := buildMockTxSet(consensus.TxSetID{0x5E})
	engine.state.OurPosition = &consensus.Proposal{
		Round: round, Position: 3, TxSet: set.ID(), Timestamp: engine.adaptor.Now(),
	}
	engine.mu.Unlock()
	adaptor.mu.Lock()
	adaptor.proposalsBroadcast = nil
	adaptor.opMode = consensus.OpModeConnected
	adaptor.mu.Unlock()

	engine.timerEntry()

	if got := engine.Mode(); got != consensus.ModeProposing {
		t.Fatalf("ledger build must preserve proposing mode, got %v", got)
	}
	if got := engine.Phase(); got != consensus.PhaseAccepted {
		t.Fatalf("ledger build must preserve accepted phase, got %v", got)
	}
	adaptor.mu.RLock()
	defer adaptor.mu.RUnlock()
	if len(adaptor.proposalsBroadcast) != 0 {
		t.Fatalf("ledger build must not broadcast a bow-out, got %d proposals", len(adaptor.proposalsBroadcast))
	}
}
