package adaptor

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

type busyCandidateServeNetwork struct {
	*fakeNetwork
	busy bool
}

func (n *busyCandidateServeNetwork) ShouldShedRelayedLedgerData(_ uint64, candidate bool) bool {
	return candidate && n.busy
}

func TestRouter_TxSetRequestHeldBackWhileSendQueueOverBytes(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "over bytes"}[busy], func(t *testing.T) {
			serve := &busyCandidateServeNetwork{busy: busy}
			f := newRouterFixture(t, withEngine(&mockEngine{}), withNetwork(func(n *routerNetworkConfig) { n.serve = serve }))
			serve.fakeNetwork = f.net
			f.router.handleGetLedger(context.Background(), &peermanagement.InboundMessage{
				PeerID:  7,
				Type:    message.TypeGetLedger,
				Payload: encodePayload(t, workspaceTxSetRequest(t, f.adaptor)),
			})
			if busy {
				require.Zero(t, f.net.count("SendToPeer"))
			} else {
				require.Equal(t, 1, f.net.count("SendToPeer"))
			}
		})
	}
}
