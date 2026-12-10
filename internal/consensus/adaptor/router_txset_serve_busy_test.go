package adaptor

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

type busyCandidateServeNetwork struct {
	workspaceServeNetwork
	busy bool
}

func (n *busyCandidateServeNetwork) ShouldShedRelayedLedgerData(_ uint64, candidate bool) bool {
	return candidate && n.busy
}

func TestRouter_TxSetRequestHeldBackWhileSendQueueOverBytes(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "over bytes"}[busy], func(t *testing.T) {
			a, _ := newTxSetWireAdaptor(t)
			r := newTestRouter(&mockEngine{}, a, nil)
			var sends int
			r.serve = &busyCandidateServeNetwork{
				workspaceServeNetwork: workspaceServeNetwork{send: func([]byte) error {
					sends++
					return nil
				}},
				busy: busy,
			}
			r.handleGetLedger(context.Background(), &peermanagement.InboundMessage{
				PeerID:  7,
				Type:    message.TypeGetLedger,
				Payload: encodePayload(t, workspaceTxSetRequest(t, a)),
			})
			if busy {
				require.Zero(t, sends)
			} else {
				require.Equal(t, 1, sends)
			}
		})
	}
}
