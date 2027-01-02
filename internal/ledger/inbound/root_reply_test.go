package inbound

import (
	"errors"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound/inboundtest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/stretchr/testify/require"
)

func TestPeerHeaderWithoutTransactionsCompletes(t *testing.T) {
	root, _, wire := buildSourceState(t)
	hdr, hash := encodeHeader(header.LedgerHeader{LedgerIndex: 601, AccountHash: root})
	l := NewGeneric(hash, 0, 7, discardLogger())
	require.NoError(t, l.GotBase([]message.LedgerNode{{NodeData: hdr}}))
	snap := l.Snapshot()
	require.True(t, snap.HaveHeader)
	require.True(t, snap.HaveTransactions)
	require.False(t, snap.HaveState)
	require.False(t, snap.Complete)
	require.Equal(t, []any{protocol.Hash256Hex(root)}, LedgerRequestJSON(snap)["needed_state_hashes"])
	require.Equal(t, [][]byte{wire[0].NodeID}, l.NeedsMissingNodeIDs())
	require.Empty(t, l.NeedsMissingTxNodeIDs())

	plan, err := l.PlanMissingReplyRequestsContext(t.Context(), []uint64{7})
	require.NoError(t, err)
	require.Len(t, plan.Requests, 1)
	require.Equal(t, [][32]byte{root}, plan.Requests[0].NodeHashes)
	require.Equal(t, [][]byte{wire[0].NodeID}, plan.Requests[0].NodeIDs)
	require.False(t, plan.Requests[0].Transaction)
	reply, err := l.ApplyMissingReplyContext(t.Context(), 7, false, wire[:1])
	require.NoError(t, err)
	require.Equal(t, 1, reply.Fulfilled)
	require.Equal(t, 1, reply.Useful)
	require.False(t, reply.Complete)

	snap = l.Snapshot()
	require.Zero(t, snap.OutstandingNodes)
	require.Nil(t, snap.NeededState)
	needed := LedgerRequestJSON(snap)["needed_state_hashes"]
	require.Len(t, needed, 4)
	plan, err = l.PlanMissingReplyRequestsContext(t.Context(), []uint64{7})
	require.NoError(t, err)
	require.Len(t, plan.Requests, 1)
	require.ElementsMatch(t, needed, hashList(plan.Requests[0].NodeHashes))

	reply, err = l.ApplyMissingReplyContext(t.Context(), 7, false, wire[1:])
	require.NoError(t, err)
	require.Equal(t, 4, reply.Fulfilled)
	require.True(t, reply.Complete)
	require.NoError(t, l.Err())
	require.NotContains(t, LedgerRequestJSON(l.Snapshot()), "needed_state_hashes")
	gotHeader, state, tx, err := l.Result()
	require.NoError(t, err)
	require.Equal(t, uint32(601), gotHeader.LedgerIndex)
	require.Nil(t, tx)
	gotRoot, err := state.Hash()
	require.NoError(t, err)
	require.Equal(t, root, gotRoot)
}

func TestGenericTimeoutBudgetIncludesStallsBeforeProgress(t *testing.T) {
	clock := inboundtest.NewFakeClock(time.Unix(1_700_000_000, 0))
	root, _, _ := buildSourceState(t)
	hdr, hash := encodeHeader(header.LedgerHeader{LedgerIndex: 602, AccountHash: root})
	l := NewGeneric(hash, 602, 7, discardLogger(), WithClock(clock))
	tick := func() TimerAction {
		clock.Advance(acquireTimerInterval)
		return l.OnTimer(clock.Now())
	}
	require.Equal(t, TimerEscalate, tick())
	require.NoError(t, l.GotBase([]message.LedgerNode{{NodeData: hdr}}))
	require.Equal(t, TimerRefresh, tick())
	for i := 1; i < ledgerTimeoutRetriesMax; i++ {
		require.Equal(t, TimerEscalate, tick())
	}
	state, tx := l.TakeByHashRequest(4)
	require.Equal(t, [][32]byte{root}, state)
	require.Empty(t, tx)
	require.Equal(t, TimerFailed, tick())
	require.Equal(t, ledgerTimeoutRetriesMax+1, l.Snapshot().Timeouts)
	require.Equal(t, true, LedgerRequestJSON(l.Snapshot())["failed"])
}

func TestSeparateTransactionRootWithChildren(t *testing.T) {
	stateRoot, _, stateWire := buildSourceState(t)
	txRoot, _, txWire := buildSourceMap(t, shamap.TypeTransaction)
	hdr, hash := encodeHeader(header.LedgerHeader{LedgerIndex: 602, AccountHash: stateRoot, TxHash: txRoot})
	l := New(hash, 602, 7, discardLogger())
	require.NoError(t, l.GotBase([]message.LedgerNode{{NodeData: hdr}}))

	plan, err := l.PlanMissingReplyRequestsContext(t.Context(), []uint64{7, 8})
	require.NoError(t, err)
	require.Len(t, plan.Requests, 1)
	require.False(t, plan.Requests[0].Transaction)
	require.Equal(t, [][32]byte{stateRoot}, plan.Requests[0].NodeHashes)
	require.NoError(t, l.GotBase([]message.LedgerNode{{NodeData: hdr}, stateWire[0]}))
	require.Zero(t, l.Snapshot().OutstandingNodes)
	plan, err = l.PlanMissingReplyRequestsContext(t.Context(), []uint64{8, 7})
	require.NoError(t, err)
	require.Len(t, plan.Requests, 2)
	require.True(t, plan.Requests[0].Transaction)
	require.Equal(t, [][32]byte{txRoot}, plan.Requests[0].NodeHashes)
	txWire[0].ID, txWire[0].NodeID = txWire[0].NodeID, nil
	reply, err := l.ApplyMissingReplyContext(t.Context(), 8, true, txWire)
	require.NoError(t, err)
	require.Equal(t, len(txWire), reply.Useful)
	require.Equal(t, 1, reply.Fulfilled)
	require.False(t, reply.Complete)
	snap := l.Snapshot()
	require.True(t, snap.HaveTransactions)
	require.Equal(t, 4, snap.OutstandingNodes)
	require.ElementsMatch(t, hashList(plan.Requests[1].NodeHashes), LedgerRequestJSON(snap)["needed_state_hashes"])
	require.NotContains(t, LedgerRequestJSON(snap), "needed_transaction_hashes")

	reply, err = l.ApplyMissingReplyContext(t.Context(), 7, false, stateWire[1:])
	require.NoError(t, err)
	require.True(t, reply.Complete)
	require.Zero(t, l.Snapshot().OutstandingNodes)
}

func TestRootReplyRequiresMatchingHeaderAndPersistsOnce(t *testing.T) {
	root, _, wire := buildSourceState(t)
	_, _, wrong := buildSourceMap(t, shamap.TypeTransaction)
	hdr, hash := encodeHeader(header.LedgerHeader{LedgerIndex: 603, AccountHash: root})
	var stored []shamap.FlushEntry
	family := blockingPersistenceFamily{
		Family: backend.NewMemory(),
		store: func(entries []shamap.FlushEntry) error {
			stored = append(stored, entries...)
			return nil
		},
	}
	l := New(hash, 603, 7, discardLogger(), WithFamily(family))
	require.ErrorIs(t, l.GotStateNodes(wire[:1]), ErrInvalidPeerNode)
	require.NoError(t, l.GotBase([]message.LedgerNode{{NodeData: hdr}}))
	for _, bad := range []message.LedgerNode{wrong[0], wire[1]} {
		reply, err := l.ApplyMissingReplyContext(t.Context(), 7, false, []message.LedgerNode{bad, wire[0]})
		require.ErrorIs(t, err, ErrInvalidPeerNode)
		require.Equal(t, 1, reply.Consumed)
		require.Zero(t, reply.Useful)
		require.Nil(t, l.stateMap)
		require.Empty(t, stored)
		require.Equal(t, []any{protocol.Hash256Hex(root)}, LedgerRequestJSON(l.Snapshot())["needed_state_hashes"])
	}

	added, err := l.GotStateNodesUseful(wire[:1])
	require.NoError(t, err)
	require.Equal(t, 1, added)
	added, err = l.GotStateNodesUseful(wire[:1])
	require.NoError(t, err)
	require.Zero(t, added)
	require.Len(t, stored, 1)
	require.Equal(t, root, stored[0].Hash)
	require.Equal(t, uint64(1), l.Snapshot().StateUseful)
}

func TestSeparateRootPersistenceFailurePreventsCompletion(t *testing.T) {
	root, _, wire := buildSourceState(t)
	hdr, hash := encodeHeader(header.LedgerHeader{LedgerIndex: 604, AccountHash: root})
	storeErr := errors.New("store failed")
	family := failingStoreFamily{base: backend.NewMemory(), err: storeErr}
	l := New(hash, 604, 7, discardLogger(), WithFamily(family))
	require.NoError(t, l.GotBase([]message.LedgerNode{{NodeData: hdr}}))
	reply, err := l.ApplyMissingReplyContext(t.Context(), 7, false, wire)
	require.ErrorIs(t, err, ErrPersistence)
	require.ErrorIs(t, err, storeErr)
	require.False(t, reply.Complete)
	require.False(t, l.IsComplete())
}

func TestSeparateRootResumesAtFirstUnconsumedChild(t *testing.T) {
	root, _, wire := buildSourceMap(t, shamap.TypeTransaction)
	hdr, hash := encodeHeader(header.LedgerHeader{LedgerIndex: 605, AccountHash: [32]byte{1}, TxHash: root})
	const limit = 8 << 20
	budget := shamap.NewAcquisitionBudget(limit)
	l := New(hash, 605, 7, discardLogger(), WithTransactionOnly(), WithAcquisitionBudget(budget))
	require.NoError(t, l.GotBase([]message.LedgerNode{{NodeData: hdr}}))
	require.Empty(t, l.NeedsMissingNodeIDs())
	require.Equal(t, [][]byte{wire[0].NodeID}, l.NeedsMissingTxNodeIDs())
	require.True(t, budget.TryReserve(limit))
	first, err := l.ApplyMissingReplyContext(t.Context(), 7, true, wire)
	require.ErrorIs(t, err, shamap.ErrAcquisitionMemory)
	require.Equal(t, 1, first.Consumed)
	require.Equal(t, 1, first.Useful)
	require.False(t, first.Complete)
	budget.Release(limit)

	rest, err := l.ApplyMissingReplyContext(t.Context(), 7, true, wire[first.Consumed:])
	require.NoError(t, err)
	require.True(t, rest.Complete)
	require.Equal(t, len(wire), first.Useful+rest.Useful)
	require.Zero(t, budget.Snapshot().Used)
}
