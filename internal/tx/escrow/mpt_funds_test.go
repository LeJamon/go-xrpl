package escrow

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestEscrowCreatePreclaimMPTRejectsPositiveWideAmount(t *testing.T) {
	rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Disable(amendment.FeatureFixCleanup3_2_0).Build()
	view := &rulesMapView{mapView: newMapView(), rules: rules}
	var sender, destination, issuer [20]byte
	sender[0], destination[0], issuer[0] = 0x10, 0x20, 0x30

	issuanceID := keylet.MakeMPTID(1, issuer)
	putFreezeAccount(t, view, issuer, [32]byte{})
	putFreezeAccount(t, view, sender, [32]byte{})
	putFreezeAccount(t, view, destination, [32]byte{})
	putFreezeIssuance(t, view, issuanceID, entry.LsfMPTCanEscrow|entry.LsfMPTCanTransfer, nil)
	putFreezeHolding(t, view, issuanceID, sender, protocol.MaxMPTokenAmount)
	putFreezeHolding(t, view, issuanceID, destination, 0)

	amount := state.NewMPTAmountWithIssuanceID(
		0,
		state.EncodeAccountIDSafe(issuer),
		mptutil.EncodeID(issuanceID),
	).WithRawMPTValue(binarytypes.RawMPTValue{Magnitude: protocol.MaxMPTokenAmount + 1})

	require.Equal(t, ter.TecINSUFFICIENT_FUNDS, escrowCreatePreclaimMPT(
		view,
		view.rules,
		sender,
		destination,
		amount,
		0,
	))
}
