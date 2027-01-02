package adaptor

import (
	"math"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/proto"
	"github.com/stretchr/testify/require"
	pb "google.golang.org/protobuf/proto"
)

func TestSignedBowOutWireFormat(t *testing.T) {
	identity, err := NewValidatorIdentity(testValidatorSeed)
	require.NoError(t, err)
	bow := &consensus.Proposal{
		Position:       math.MaxUint32,
		TxSet:          consensus.TxSetID{0xAB},
		PreviousLedger: consensus.LedgerID{0xCD},
		CloseTime:      time.Date(2000, 1, 1, 0, 0, 1, 0, time.UTC),
	}
	require.NoError(t, identity.SignProposal(bow))
	wire, err := message.Encode(proposalToMessage(bow))
	require.NoError(t, err)
	var msg proto.TMProposeSet
	require.NoError(t, pb.Unmarshal(wire, &msg))
	require.Equal(t, uint32(0xFFFFFFFF), msg.GetProposeSeq())
	require.Equal(t, bow.TxSet[:], msg.GetCurrentTxHash())
	require.Equal(t, bow.SigningPubKey[:], msg.GetNodePubKey())
	require.Equal(t, uint32(1), msg.GetCloseTime())
	require.Equal(t, bow.Signature, msg.GetSignature())
	require.Equal(t, bow.PreviousLedger[:], msg.GetPreviousledger())

	decoded, err := message.Decode(message.TypeProposeLedger, wire)
	require.NoError(t, err)
	require.NoError(t, verifyProposal(proposalFromMessage(decoded.(*message.ProposeSet))))
}
