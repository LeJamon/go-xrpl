package adaptor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newReplayFaultBlockedAdaptor(t *testing.T) *Adaptor {
	a, _ := newReplayFaultBlockedAdaptorWithService(t)
	return a
}

func newReplayFaultBlockedAdaptorWithService(t *testing.T) (*Adaptor, *service.Service) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "replay-fault.json")
	fault, err := json.Marshal(replayfault.Fault{
		ID:         "fault-1",
		Class:      replayfault.ExecutionDisagreement,
		Sequence:   genesis.GenesisLedgerSequence,
		TargetHash: [32]byte{0x99},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, fault, 0o600))

	svc := newTestService(t, func(c *service.Config) { c.ReplayFaultPath = path })
	t.Cleanup(svc.Stop)
	identity, err := NewValidatorIdentity(testValidatorSeed)
	require.NoError(t, err)
	return New(Config{
		LedgerService: svc,
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
	}), svc
}

func TestAdaptorReplayFaultBlocksAllValidatorDuties(t *testing.T) {
	a := newReplayFaultBlockedAdaptor(t)

	assert.False(t, a.IsValidator())
	assert.ErrorIs(t, a.SignProposal(&consensus.Proposal{}), replayfault.ErrBlocked)
	assert.ErrorIs(t, a.SignValidation(&consensus.Validation{}), replayfault.ErrBlocked)
	assert.ErrorIs(t, a.BroadcastProposal(&consensus.Proposal{}), replayfault.ErrBlocked)
	assert.ErrorIs(t, a.BroadcastValidation(&consensus.Validation{LedgerSeq: 99}), replayfault.ErrBlocked)
	assert.Zero(t, a.lastIssuedValidationSeq.Load(), "blocked broadcast must not advance the sequence floor")
}

func TestAdaptorTrustedQuorumAuthenticatesReplayFault(t *testing.T) {
	a, svc := newReplayFaultBlockedAdaptorWithService(t)
	fault := svc.ReplayFaultStatus().Fault
	tip := svc.GetValidatedLedger()
	require.NotNil(t, tip)
	require.Greater(t, tip.Sequence(), fault.Sequence)

	a.OnLedgerFullyValidated(consensus.LedgerID{0x98}, fault.Sequence)
	require.False(t, svc.ReplayFaultStatus().Fault.Authenticated)

	a.OnLedgerFullyValidated(consensus.LedgerID(fault.TargetHash), fault.Sequence)
	status := svc.ReplayFaultStatus()
	require.True(t, status.Fault.Authenticated)
	require.True(t, status.Blocked, "authentication must not clear the fault")
	require.Same(t, tip, svc.GetValidatedLedger())
}
