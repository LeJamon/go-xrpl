package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOverlaySenderUnknownPeer(t *testing.T) {
	overlay, err := peermanagement.New()
	require.NoError(t, err)
	s := NewOverlaySender(overlay)
	const unknown = 999
	nodeIDs := [][]byte{make([]byte, 33)}

	tests := []struct {
		name    string
		call    func() error
		wantErr error
	}{
		{name: "send to peer", call: func() error { return s.SendToPeer(unknown, []byte{0x01}) }, wantErr: peermanagement.ErrPeerNotFound},
		{name: "request ledger base", call: func() error { return s.RequestLedgerBaseFromPeer(unknown, [32]byte{}, 3, false) }, wantErr: peermanagement.ErrPeerNotFound},
		{name: "request replay delta", call: func() error { return s.RequestReplayDelta(unknown, [32]byte{}) }, wantErr: peermanagement.ErrPeerNotFound},
		{name: "request state nodes", call: func() error { return s.RequestStateNodes(unknown, [32]byte{}, nodeIDs, 1, false) }, wantErr: peermanagement.ErrPeerNotFound},
		{name: "request transaction nodes", call: func() error { return s.RequestTransactionNodes(unknown, [32]byte{}, nodeIDs, 1, false) }, wantErr: peermanagement.ErrPeerNotFound},
		{name: "tx set missing nodes without node IDs", call: func() error {
			return s.RequestTxSetMissingNodes(consensus.TxSetID{0x01}, nil, nil, false)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}

	assert.False(t, s.ShouldShedLedgerRequest(unknown, true))
	assert.False(t, s.PeerSupportsReplay(unknown))
}
