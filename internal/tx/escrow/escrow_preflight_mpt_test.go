package escrow

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestEscrowCreatePreflightRejectsOverCapMPT(t *testing.T) {
	amount := state.NewMPTAmountWithIssuanceID(
		1,
		"rIssuer",
		"00000001A407AF5856CFF3379E2FFDDB66CA1AF87C78C5D2",
	).WithRawMPTValue(binarytypes.RawMPTValue{Magnitude: protocol.MaxMPTokenAmount + 1})
	escrow := &EscrowCreate{
		BaseTx:      *tx.NewBaseTx(tx.TypeEscrowCreate, "rAlice"),
		Amount:      amount,
		Destination: "rBob",
		FinishAfter: ptrUint32(700000000),
	}

	require.Equal(t, ter.TemBAD_AMOUNT, preflightCode(t, escrow.PreflightRules(amendment.AllSupportedRules())))
}
