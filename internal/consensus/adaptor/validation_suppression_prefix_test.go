package adaptor

import (
	"encoding/binary"
	"encoding/hex"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type proposalCountingEngine struct {
	mockEngine
	calls int
}

func (e *proposalCountingEngine) OnProposal(*consensus.Proposal, uint64) error {
	e.calls++
	return nil
}

func TestValidationSuppressionKey_UsesValidationPrefix(t *testing.T) {
	blob := make([]byte, minValidationBytes)
	blob[0] = 0x22
	key := hashValidationSuppression(blob)
	require.Equal(t, "499b19d984b295cb09e950a9584ba2217caa136ac55d29e0c34aba2c8741b6f2", hex.EncodeToString(key[:]))
	require.NotEqual(t, sha512half.Sum(blob), hashValidationSuppression(blob))
}

// A validation whose bytes are a proposal's key preimage must not suppress that proposal.
func TestValidationSuppressionKey_CannotShadowProposal(t *testing.T) {
	svc := newTestLedgerService(t)
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	a := New(Config{LedgerService: svc, RouterLedgers: svc, CatchupLedgers: svc, Identity: identity, Validators: []consensus.NodeID{identity.NodeID}})
	engine := &proposalCountingEngine{}
	router := newTestRouter(engine, a, make(chan *peermanagement.InboundMessage, 1))
	router.messageSeen = newMessageSuppression(time.Minute, 1024)

	ps := &message.ProposeSet{
		ProposeSeq:     1,
		CurrentTxHash:  make([]byte, 32),
		NodePubKey:     make([]byte, 33),
		CloseTime:      timeToXrplEpoch(time.Unix(1_700_000_000, 0)),
		Signature:      make([]byte, signatureMinLen),
		PreviousLedger: make([]byte, 32),
	}
	ps.NodePubKey[0] = 0x02
	ps.CurrentTxHash[0] = 0xAB
	p := proposalFromMessage(ps)

	preimage := append([]byte{}, p.TxSet[:]...)
	preimage = append(preimage, p.PreviousLedger[:]...)
	preimage = binary.BigEndian.AppendUint32(preimage, p.Position)
	preimage = binary.BigEndian.AppendUint32(preimage, protocol.ToRippleTime(p.CloseTime))
	preimage = append(preimage, byte(len(p.SigningPubKey)))
	preimage = append(preimage, p.SigningPubKey[:]...)
	preimage = append(preimage, byte(len(p.Signature)))
	preimage = append(preimage, p.Signature...)
	require.Equal(t, hashProposalSuppression(p), sha512half.Sum(preimage))
	require.GreaterOrEqual(t, len(preimage), minValidationBytes)

	router.handleValidation(&peermanagement.InboundMessage{
		PeerID: 9, Type: message.TypeValidation,
		Payload: encodePayload(t, &message.Validation{Validation: preimage}),
	})
	router.handleProposal(&peermanagement.InboundMessage{
		PeerID: 7, Type: message.TypeProposeLedger, Payload: encodePayload(t, ps),
	})
	require.Equal(t, 1, engine.calls)
}
