package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRouter_AdoptVerifiedLedger_NotifiesEngine pins issue #359. When a
// replay-delta acquisition succeeds and the router adopts the new
// ledger via adoptVerifiedLedger, it must switch the consensus engine to the
// acquired ledger so recovery can leave ModeWrongLedger.
func TestRouter_AdoptVerifiedLedger_NotifiesEngine(t *testing.T) {
	engine := &mockEngine{switchResult: consensus.LedgerSwitchAccepted}
	f := newRouterFixture(t, withEngine(engine), withReplaySupport())
	r, svc := f.router, f.svc
	resp, expectedHash, seq := buildEmptyClosedSuccessorResponse(t, svc)

	parent := svc.GetClosedLedger()
	require.NoError(t, r.catchupReplay.startReplayDeltaAcquisition(seq, expectedHash, 7, parent))

	payload, err := message.Encode(resp)
	require.NoError(t, err)
	r.handleMessage(&peermanagement.InboundMessage{
		PeerID:  7,
		Type:    message.TypeReplayDeltaResponse,
		Payload: payload,
	})

	ledgers := engine.getLedgers()
	require.Len(t, ledgers, 1, "router must notify engine of adopted ledger after replay-delta succeeds")
	assert.Equal(t, consensus.LedgerID(expectedHash), ledgers[0])
}
