package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/stretchr/testify/require"
)

func TestOnConsensusReached_PeersStillOnParent(t *testing.T) {
	parent, own, other := consensus.LedgerID{0x99}, consensus.LedgerID{0xAA}, consensus.LedgerID{0xBB}
	for _, tt := range []struct {
		name    string
		reports []consensus.LedgerID
		want    consensus.OperatingMode
		left    []consensus.LedgerID
	}{
		{"one", []consensus.LedgerID{parent}, consensus.OpModeFull, nil},
		{"several", []consensus.LedgerID{parent, parent, parent}, consensus.OpModeFull, nil},
		{"with one on our ledger", []consensus.LedgerID{parent, parent, own}, consensus.OpModeFull, []consensus.LedgerID{own}},
		{"with one on another ledger", []consensus.LedgerID{parent, parent, other}, consensus.OpModeConnected, []consensus.LedgerID{other}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestAdaptor(t)
			a.SetOperatingMode(consensus.OpModeConnected)
			for i, ledger := range tt.reports {
				a.UpdatePeerLCL(uint64(i+1), ledger)
			}

			a.OnConsensusReached(stubLedger{id: own, seq: 3, parentID: parent, closeTime: a.Now()}, nil, 0)

			require.Equal(t, tt.want, a.GetOperatingMode())
			require.Equal(t, tt.left, a.PeerReportedLedgers())
		})
	}
}

func TestOnConsensusReached_SilentPeerIsNotCountedInLaterRounds(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	a := f.adaptor
	a.SetOperatingMode(consensus.OpModeFull)
	parent := f.svc.GetClosedLedger()
	first := stubLedger{id: consensus.LedgerID{0xAA}, seq: parent.Sequence() + 1, parentID: parent.Hash(), closeTime: a.Now()}
	second := stubLedger{id: consensus.LedgerID{0xAB}, seq: first.seq + 1, parentID: first.id, closeTime: a.Now()}
	f.router.handleStatusChange(statusChangeMessage(t, 1, parent.Sequence(), parent.Hash()))
	require.Equal(t, []consensus.LedgerID{first.parentID}, a.PeerReportedLedgers())

	a.OnConsensusReached(first, nil, 0)
	require.Empty(t, a.PeerReportedLedgers())
	a.SetOperatingMode(consensus.OpModeConnected)
	a.OnConsensusReached(second, nil, 0)
	require.Equal(t, consensus.OpModeFull, a.GetOperatingMode())

	other := consensus.LedgerID{0xBB}
	f.router.handleStatusChange(statusChangeMessage(t, 1, first.seq, other))
	require.Equal(t, []consensus.LedgerID{other}, a.PeerReportedLedgers())
	a.SetOperatingMode(consensus.OpModeConnected)
	a.OnConsensusReached(stubLedger{id: consensus.LedgerID{0xAC}, seq: second.seq + 1, parentID: second.id, closeTime: a.Now()}, nil, 0)
	require.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
}

func TestOnConsensusReached_TrustedValidationsStillOnParent(t *testing.T) {
	a := newTestAdaptor(t)
	a.SetOperatingMode(consensus.OpModeConnected)
	parent := consensus.LedgerID{0x99}
	node := consensus.NodeID{1}
	tracker := rcl.NewValidationTracker(1)
	tracker.SetNow(a.Now)
	tracker.SetTrustedAndQuorum([]consensus.NodeID{node}, 1)
	require.True(t, tracker.Add(&consensus.Validation{
		NodeID: node, LedgerID: parent, LedgerSeq: 2, Full: true, SignTime: a.Now(), SeenTime: a.Now(),
	}))
	a.SetValidationHistorian(tracker)

	a.OnConsensusReached(stubLedger{id: consensus.LedgerID{0xAA}, seq: 3, parentID: parent, closeTime: a.Now()}, nil, 0)

	require.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
}
