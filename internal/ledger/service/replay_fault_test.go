package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func replayFaultService(t *testing.T, path string) *Service {
	t.Helper()
	svc, err := New(Config{Standalone: true, GenesisConfig: genesis.DefaultConfig(), ReplayFaultPath: path})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	return svc
}

func mustReplayEngineConfig(t testing.TB, svc *Service, parent *ledger.Ledger) tx.EngineConfig {
	t.Helper()
	cfg, err := svc.EngineConfigForReplay(context.Background(), parent)
	require.NoError(t, err)
	return cfg
}

func replayFaultTarget(t *testing.T, parent *ledger.Ledger, divergent bool) *ledger.Ledger {
	t.Helper()
	closeTime := parent.CloseTime().Add(10 * time.Second)
	target, err := ledger.NewOpen(parent, closeTime)
	require.NoError(t, err)
	require.NoError(t, target.Close(closeTime, 0))
	if !divergent {
		return target
	}
	h := target.Header()
	h.AccountHash[0] ^= 1
	h.Hash = header.CalculateHash(h)
	state, err := parent.StateMapSnapshot()
	require.NoError(t, err)
	target, err = ledger.NewFromHeader(h, state, shamap.New(shamap.TypeTransaction), parent.Fees())
	require.NoError(t, err)
	return target
}

func TestReplayFaultPreservesFrontierAndRestartGate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	svc := replayFaultService(t, path)
	parent := svc.GetClosedLedger()
	validated := svc.GetValidatedLedger()
	target := replayFaultTarget(t, parent, true)
	replay, err := inbound.NewStoredLedgerReplay(parent, target, nil)
	require.NoError(t, err)
	_, err = svc.ApplyReplay(context.Background(), replay, mustReplayEngineConfig(t, svc, parent), true)
	require.Error(t, err)
	require.True(t, svc.ReplayBlocked())
	require.Same(t, parent, svc.GetClosedLedger())
	require.Same(t, validated, svc.GetValidatedLedger())
	require.ErrorIs(t, svc.SwitchToPreferredLedger(target), replayfault.ErrBlocked)
	state, err := parent.StateMapSnapshot()
	require.NoError(t, err)
	h := parent.Header()
	require.ErrorIs(t, svc.StoreLedgerWithState(context.Background(), &h, state, nil), replayfault.ErrBlocked)
	calls := 0
	require.ErrorIs(t, svc.WithValidatorDuty(func() error { calls++; return nil }), replayfault.ErrBlocked)
	require.Zero(t, calls)
	require.Eventually(t, func() bool {
		f := svc.replayFaults.Snapshot()
		return f != nil && f.Class == replayfault.ExecutionDisagreement
	}, progressTimeout, time.Millisecond)
	f := svc.replayFaults.Snapshot()
	require.Error(t, svc.RevalidateReplayFault(context.Background(), f.ID))
	svc.Stop()
	restarted := replayFaultService(t, path)
	require.True(t, restarted.ReplayBlocked())
	require.Equal(t, f.ID, restarted.replayFaults.Snapshot().ID)
	require.Error(t, restarted.RevalidateReplayFault(context.Background(), f.ID))
	require.NoError(t, os.Remove(restarted.replayParentPath(f.ID)))
	restarted.SetReplayHooks(ReplayHooks{AcquireParent: func(_ uint32, hash [32]byte) error {
		require.Equal(t, f.ParentHash, hash)
		require.True(t, restarted.ReplayRecoveryParent(hash))
		return nil
	}})
	require.Error(t, restarted.RevalidateReplayFault(context.Background(), f.ID))
	require.Equal(t, replayfault.ExecutionDisagreement, restarted.replayFaults.Snapshot().Class)
	require.Equal(t, 1, restarted.replayFaults.Snapshot().AcquisitionAttempts)
	require.True(t, restarted.ReplayBlocked())
}

func TestReplayFaultExplicitRevalidationUsesSavedTransition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	svc := replayFaultService(t, path)
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), Fees: parent.Fees(), Authenticated: true, ParentSnapshot: true}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{Class: replayfault.ExecutionDisagreement, ParentHash: parent.Hash(), TargetHash: target.Hash(), Sequence: target.Sequence(), Message: "previous engine disagreed", Evidence: raw}))
	fault := svc.replayFaults.Snapshot()
	_, err = svc.captureReplayParent(context.Background(), fault.ID, parent)
	require.NoError(t, err)
	svc.Stop()
	restarted := replayFaultService(t, path)
	require.Error(t, restarted.RevalidateReplayFault(context.Background(), "wrong-id"))
	require.True(t, restarted.ReplayBlocked())
	require.NoError(t, restarted.RevalidateReplayFault(context.Background(), fault.ID))
	require.False(t, restarted.ReplayBlocked())
	require.NoError(t, restarted.WithValidatorDuty(func() error { return nil }))
	reopened, err := replayfault.Open(path)
	require.NoError(t, err)
	require.False(t, reopened.Blocked())
}

func TestReplayFaultRejectsTamperedParentEvidence(t *testing.T) {
	svc := replayFaultService(t, filepath.Join(t.TempDir(), "fault.json"))
	parent := svc.GetClosedLedger()
	fault := replayfault.Fault{ID: "fixture", ParentHash: parent.Hash()}
	_, err := svc.captureReplayParent(context.Background(), fault.ID, parent)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(svc.replayParentPath(fault.ID), nil, 0600))
	_, err = svc.loadReplayParent(context.Background(), fault, replayEvidence{Parent: parent.Header(), ParentSnapshot: true})
	require.ErrorIs(t, err, errReplayParentCorrupt)
	require.NoError(t, os.WriteFile(svc.replayParentPath(fault.ID), []byte("{broken"), 0600))
	_, err = svc.loadReplayParent(context.Background(), fault, replayEvidence{Parent: parent.Header(), ParentSnapshot: true})
	require.Equal(t, replayfault.CorruptState, replayStateFailureClass(err))
}

func TestReplayFaultAcquisitionBudgetPersists(t *testing.T) {
	svc := replayFaultService(t, filepath.Join(t.TempDir(), "fault.json"))
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), Authenticated: true}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{Class: replayfault.MissingState, ParentHash: parent.Hash(), TargetHash: target.Hash(), Sequence: target.Sequence(), Evidence: raw}))
	calls := 0
	svc.SetReplayHooks(ReplayHooks{AcquireParent: func(seq uint32, hash [32]byte) error {
		require.Equal(t, parent.Sequence(), seq)
		require.Equal(t, parent.Hash(), hash)
		require.True(t, svc.ReplayRecoveryParent(hash))
		calls++
		return errors.New("transient network failure")
	}})
	for i := 0; i < 5; i++ {
		fault := svc.replayFaults.Snapshot()
		require.NoError(t, json.Unmarshal(fault.Evidence, &evidence))
		require.Error(t, svc.requestReplayParentRepair(*fault, evidence))
	}
	require.Equal(t, 3, calls)
	fault := svc.replayFaults.Snapshot()
	require.NoError(t, json.Unmarshal(fault.Evidence, &evidence))
	require.Equal(t, 3, svc.replayFaults.Snapshot().AcquisitionAttempts)
	require.True(t, svc.ReplayBlocked())
}

func TestReplayFaultCannotClearUnauthenticatedTransition(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	raw, err := json.Marshal(replayEvidence{Parent: parent.Header(), Target: target.Header()})
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{Class: replayfault.Unclassified, ParentHash: parent.Hash(), TargetHash: target.Hash(), Sequence: target.Sequence(), Evidence: raw}))
	require.ErrorContains(t, svc.RevalidateReplayFault(context.Background(), svc.replayFaults.Snapshot().ID), "authentication")
	require.True(t, svc.ReplayBlocked())
}

func TestReplayFaultMissingParentRequiresVerifiedRepairAndExplicitResume(t *testing.T) {
	svc := replayFaultService(t, filepath.Join(t.TempDir(), "fault.json"))
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	svc.SetReplayHooks(ReplayHooks{AcquireParent: func(uint32, [32]byte) error { return nil }})
	svc.RecordReplayPreparationFailure(context.Background(), target.Header(), shamap.New(shamap.TypeTransaction), nil, true, shamap.ErrNodeNotInStore)
	fault := svc.replayFaults.Snapshot()
	require.Equal(t, replayfault.MissingState, fault.Class)
	require.True(t, svc.ReplayBlocked())
	h := parent.Header()
	require.Error(t, svc.StoreLedgerWithState(context.Background(), &h, shamap.New(shamap.TypeState), nil))
	state, err := parent.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := parent.TxMapSnapshot()
	require.NoError(t, err)
	require.NoError(t, svc.StoreLedgerWithState(context.Background(), &h, state, txMap))
	require.True(t, svc.ReplayBlocked())
	require.Same(t, parent, svc.GetClosedLedger())
	require.NoError(t, svc.RevalidateReplayFault(context.Background(), fault.ID))
	require.False(t, svc.ReplayBlocked())
}

func TestReplayFaultCorruptParentIsNotExecutionDisagreement(t *testing.T) {
	svc := replayFaultService(t, filepath.Join(t.TempDir(), "fault.json"))
	parent := svc.GetClosedLedger()
	broken, err := ledger.NewFromHeader(parent.Header(), shamap.New(shamap.TypeState), shamap.New(shamap.TypeTransaction), parent.Fees())
	require.NoError(t, err)
	_, err = svc.captureReplayParent(context.Background(), "corrupt", broken)
	require.ErrorIs(t, err, errReplayParentCorrupt)
	require.Equal(t, replayfault.CorruptState, replayStateFailureClass(err))
	require.Equal(t, replayfault.MissingState, replayStateFailureClass(shamap.ErrNodeNotInStore))
	require.Equal(t, replayfault.Unclassified, replayStateFailureClass(context.Canceled))
}

func TestReplayFaultKnownMissingStateSurvivesCanceledDiagnosis(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	replay, err := inbound.NewStoredLedgerReplay(parent, target, nil)
	require.NoError(t, err)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), Authenticated: true, NetworkID: svc.config.NetworkID}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class: replayfault.MissingState, ParentHash: parent.Hash(), TargetHash: target.Hash(),
		Sequence: target.Sequence(), Evidence: raw,
	}))
	fault := svc.replayFaults.Snapshot()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.diagnoseReplayFault(ctx, *fault, evidence, parent, replay, mustReplayEngineConfig(t, svc, parent), shamap.ErrNodeNotInStore)
	require.Equal(t, replayfault.MissingState, svc.replayFaults.Snapshot().Class)
}

func TestRecordLiveStateVerificationFailureDoesNotTakeServiceMu(t *testing.T) {
	svc := replayFaultService(t, "")
	h := svc.GetValidatedLedger().Header()
	svc.mu.Lock()
	svc.recordLiveStateVerificationFailure(t.Context(), h, shamap.TypeState, &shamap.MissingNodeError{Hash: [32]byte{0x42}}, false)
	svc.mu.Unlock()
	require.True(t, svc.ReplayBlocked())
	fault := svc.replayFaults.Snapshot()
	require.NotNil(t, fault)
	require.Equal(t, replayfault.MissingState, fault.Class)
}

func TestStartupVerificationEnrichesMatchedLegacyFaultWithoutReclassifyingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	svc := replayFaultService(t, path)
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	originalDetail := json.RawMessage(`{"failure":"legacy execution evidence"}`)
	original := replayEvidence{
		Parent:         parent.Header(),
		Target:         target.Header(),
		Transactions:   []inbound.DecodedTx{{Index: 7, TxBytes: []byte{1, 2, 3}}},
		NetworkID:      svc.config.NetworkID,
		Authenticated:  false,
		ParentSnapshot: false,
		Detail:         originalDetail,
	}
	raw, err := json.Marshal(original)
	require.NoError(t, err)
	rawFields := make(map[string]json.RawMessage)
	require.NoError(t, json.Unmarshal(raw, &rawFields))
	rawFields["legacy_extra"] = json.RawMessage(`{"preserve":true}`)
	raw, err = json.Marshal(rawFields)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class:      replayfault.Unclassified,
		ParentHash: parent.Hash(),
		TargetHash: target.Hash(),
		Sequence:   target.Sequence(),
		Message:    "legacy replay disagreement",
		Evidence:   raw,
	}))
	faultBefore := svc.replayFaults.Snapshot()
	require.NotNil(t, faultBefore)
	missingHash := [32]byte{0x42}
	svc.recordStartupVerificationFailure(t.Context(), parent.Header(), &storedSHAMapVerificationFailure{
		mapType: shamap.TypeState,
		err:     &shamap.MissingNodeError{Hash: missingHash},
	})

	fault := svc.replayFaults.Snapshot()
	require.NotNil(t, fault)
	require.Equal(t, faultBefore.ID, fault.ID)
	require.Equal(t, faultBefore.Class, fault.Class)
	require.Equal(t, faultBefore.Message, fault.Message)
	var enriched replayEvidence
	require.NoError(t, json.Unmarshal(fault.Evidence, &enriched))
	require.Equal(t, original.Authenticated, enriched.Authenticated)
	require.Equal(t, original.Transactions, enriched.Transactions)
	require.Equal(t, originalDetail, enriched.Detail)
	enrichedFields := make(map[string]json.RawMessage)
	require.NoError(t, json.Unmarshal(fault.Evidence, &enrichedFields))
	require.JSONEq(t, `{"preserve":true}`, string(enrichedFields["legacy_extra"]))
	require.NotNil(t, enriched.StartupVerification)
	require.Equal(t, parent.Hash(), enriched.StartupVerification.Ledger.Hash)
	require.Equal(t, replayfault.MissingState, enriched.StartupVerification.Class)
	require.Equal(t, missingHash, enriched.StartupVerification.MissingNodeHash)
	require.Equal(t, "state", enriched.StartupVerification.MissingTree)
	require.Contains(t, svc.ReplayFaultStatus().Recovery.BlockedReason, "startup_verification_missing_state")
	require.Contains(t, svc.ReplayFaultStatus().Recovery.OperatorAction, "reauthenticated")
	require.Contains(t, svc.ReplayFaultStatus().Recovery.LastError, "missing_node=42")

	reopened, err := replayfault.Open(path)
	require.NoError(t, err)
	status := reopened.Status()
	require.Equal(t, svc.ReplayFaultStatus().Recovery.BlockedReason, status.Recovery.BlockedReason)
	require.Equal(t, svc.ReplayFaultStatus().Recovery.OperatorAction, status.Recovery.OperatorAction)
	require.Equal(t, svc.ReplayFaultStatus().Recovery.LastError, status.Recovery.LastError)
}

func TestStartupVerificationRejectsUnrelatedOrInvalidEvidence(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), NetworkID: svc.config.NetworkID}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class:      replayfault.Unclassified,
		ParentHash: parent.Hash(),
		TargetHash: target.Hash(),
		Sequence:   target.Sequence(),
		Evidence:   raw,
	}))
	faultBefore := svc.replayFaults.Snapshot()
	require.NotNil(t, faultBefore)

	wrongParent := parent.Header()
	wrongParent.Hash[0] ^= 1
	svc.recordStartupVerificationFailure(t.Context(), wrongParent, &storedSHAMapVerificationFailure{
		mapType: shamap.TypeState,
		err:     &shamap.MissingNodeError{Hash: [32]byte{0x43}},
	})
	faultAfterMismatch := svc.replayFaults.Snapshot()
	require.Equal(t, faultBefore.Evidence, faultAfterMismatch.Evidence)

	invalidTarget := target.Header()
	invalidTarget.Hash[0] ^= 1
	invalid := evidence
	invalid.Target = invalidTarget
	invalidRaw, err := json.Marshal(invalid)
	require.NoError(t, err)
	require.NoError(t, svc.replayFaults.Update(faultBefore.ID, replayfault.Fault{
		Evidence: invalidRaw,
	}))
	invalidBefore := svc.replayFaults.Snapshot()
	svc.recordStartupVerificationFailure(t.Context(), parent.Header(), &storedSHAMapVerificationFailure{
		mapType: shamap.TypeState,
		err:     &shamap.MissingNodeError{Hash: [32]byte{0x44}},
	})
	invalidAfter := svc.replayFaults.Snapshot()
	require.True(t, bytes.Equal(invalidBefore.Evidence, invalidAfter.Evidence))
}

func TestStartupVerificationPreservesExecutionDisagreementClass(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), NetworkID: svc.config.NetworkID}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class:      replayfault.ExecutionDisagreement,
		ParentHash: parent.Hash(),
		TargetHash: target.Hash(),
		Sequence:   target.Sequence(),
		Evidence:   raw,
	}))
	svc.recordStartupVerificationFailure(t.Context(), parent.Header(), &storedSHAMapVerificationFailure{
		mapType: shamap.TypeState,
		err:     &shamap.MissingNodeError{Hash: [32]byte{0x46}},
	})
	fault := svc.replayFaults.Snapshot()
	require.Equal(t, replayfault.ExecutionDisagreement, fault.Class)
	var enriched replayEvidence
	require.NoError(t, json.Unmarshal(fault.Evidence, &enriched))
	require.NotNil(t, enriched.StartupVerification)
}

func TestStartupVerificationRequiresMatchingNetwork(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), NetworkID: svc.config.NetworkID + 1}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class:      replayfault.Unclassified,
		ParentHash: parent.Hash(),
		TargetHash: target.Hash(),
		Sequence:   target.Sequence(),
		Evidence:   raw,
	}))
	faultBefore := svc.replayFaults.Snapshot()
	svc.recordStartupVerificationFailure(t.Context(), parent.Header(), &storedSHAMapVerificationFailure{
		mapType: shamap.TypeState,
		err:     &shamap.MissingNodeError{Hash: [32]byte{0x45}},
	})
	require.Equal(t, faultBefore.Evidence, svc.replayFaults.Snapshot().Evidence)
}

func TestStateBaseRecertificationFaultPersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	svc := replayFaultService(t, path)
	h := svc.GetValidatedLedger().Header()
	svc.SetReplayHooks(ReplayHooks{AuthenticateTarget: func(header.LedgerHeader) bool { return true }})
	svc.recordStateBaseRecertificationFailure(t.Context(), h, shamap.TypeState, &shamap.MissingNodeError{Hash: [32]byte{0x42}})
	fault := svc.replayFaults.Snapshot()
	require.NotNil(t, fault)
	var evidence replayEvidence
	require.NoError(t, json.Unmarshal(fault.Evidence, &evidence))
	require.Equal(t, replayFaultOriginStateBaseRecertification, evidence.Origin)
	svc.Stop()

	restarted := replayFaultService(t, path)
	restartedFault := restarted.replayFaults.Snapshot()
	require.NotNil(t, restartedFault)
	require.Equal(t, fault.ID, restartedFault.ID)
	require.Equal(t, replayfault.MissingState, restartedFault.Class)
	require.True(t, restarted.ReplayBlocked())
	var restartedEvidence replayEvidence
	require.NoError(t, json.Unmarshal(restartedFault.Evidence, &restartedEvidence))
	require.Equal(t, evidence.Target.Hash, restartedEvidence.Target.Hash)
	require.Equal(t, evidence.MissingNodeHash, restartedEvidence.MissingNodeHash)
}

func TestExecutionStateFailureIgnoresSupersededClosedFrontier(t *testing.T) {
	svc := replayFaultService(t, "")
	closed := svc.GetClosedLedger()
	stateMap, err := closed.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := closed.TxMapSnapshot()
	require.NoError(t, err)
	replacementHeader := closed.Header()
	replacementHeader.CloseFlags ^= header.LCFNoConsensusTime
	replacementHeader.Hash = header.CalculateHash(replacementHeader)
	replacement, err := ledger.NewFromHeader(replacementHeader, stateMap, txMap, closed.Fees())
	require.NoError(t, err)

	svc.SetReplayHooks(ReplayHooks{AuthenticateTarget: func(header.LedgerHeader) bool {
		svc.mu.Lock()
		svc.closedLedger = replacement
		svc.mu.Unlock()
		return true
	}})
	svc.recordExecutionStateFailure(t.Context(), closed, &shamap.MissingNodeError{Hash: [32]byte{0x43}})
	require.False(t, svc.ReplayBlocked())
	require.Same(t, replacement, svc.GetClosedLedger())
}

func TestReplayFaultRestoresNonemptyParentTransactionsAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	svc := replayFaultService(t, path)
	original := svc.GetClosedLedger()
	state, err := original.StateMapSnapshot()
	require.NoError(t, err)
	txMap := shamap.New(shamap.TypeTransaction)
	key := [32]byte{0x42}
	require.NoError(t, txMap.PutWithNodeType(key, []byte("parent transaction fixture"), shamap.NodeTypeTransactionWithMeta))
	h := original.Header()
	h.TxHash, err = txMap.Hash()
	require.NoError(t, err)
	h.Hash = header.CalculateHash(h)
	parent, err := ledger.NewFromHeader(h, state, txMap, original.Fees())
	require.NoError(t, err)
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: h, Target: target.Header(), Fees: parent.Fees(), Authenticated: true, ParentSnapshot: true}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{Class: replayfault.CorruptState, ParentHash: parent.Hash(), TargetHash: target.Hash(), Sequence: target.Sequence(), Evidence: raw}))
	fault := svc.replayFaults.Snapshot()
	_, err = svc.captureReplayParent(context.Background(), fault.ID, parent)
	require.NoError(t, err)
	svc.Stop()
	restarted := replayFaultService(t, path)
	require.NoError(t, restarted.RevalidateReplayFault(context.Background(), fault.ID))
	repaired, err := restarted.GetLedgerByHash(parent.Hash())
	require.NoError(t, err)
	actual, err := repaired.TxMapHash()
	require.NoError(t, err)
	require.Equal(t, h.TxHash, actual)
	require.False(t, restarted.ReplayBlocked())
}

type replayUnavailableFamily struct {
	shamap.Family
	data []byte
}

func (f replayUnavailableFamily) Fetch(context.Context, [32]byte) ([]byte, error) { return f.data, nil }

type blockingReplayPreparationFamily struct {
	started chan struct{}
	once    sync.Once
}

func (f *blockingReplayPreparationFamily) Fetch(ctx context.Context, _ [32]byte) ([]byte, error) {
	f.once.Do(func() { close(f.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (f *blockingReplayPreparationFamily) StoreBatch(context.Context, []shamap.FlushEntry) error {
	return nil
}

func TestReplayFaultClassifiesIncompleteTransactionInputs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		data  []byte
		class replayfault.Class
	}{
		{"missing", nil, replayfault.MissingState}, {"corrupt", []byte("invalid stored node"), replayfault.CorruptState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := replayFaultService(t, "")
			parent := svc.GetClosedLedger()
			target := replayFaultTarget(t, parent, false)
			full := shamap.New(shamap.TypeTransaction)
			require.NoError(t, full.PutWithNodeType([32]byte{0x42}, []byte("transaction bytes fixture"), shamap.NodeTypeTransactionWithMeta))
			h := target.Header()
			var err error
			h.TxHash, err = full.Hash()
			require.NoError(t, err)
			h.Hash = header.CalculateHash(h)
			root, err := full.SerializeRoot()
			require.NoError(t, err)
			incomplete := shamap.New(shamap.TypeTransaction)
			require.NoError(t, incomplete.AddRootNode(h.TxHash, root))
			incomplete.SetFamily(replayUnavailableFamily{data: tc.data})
			calls := 0
			svc.SetReplayHooks(ReplayHooks{AcquireParent: func(seq uint32, hash [32]byte) error {
				calls++
				require.Equal(t, h.LedgerIndex, seq)
				require.Equal(t, h.Hash, hash)
				require.True(t, svc.ReplayRecoveryParent(hash))
				return nil
			}})
			svc.RecordReplayPreparationFailure(context.Background(), h, incomplete, parent, true, errors.New("transaction input unavailable"))
			require.Equal(t, tc.class, svc.replayFaults.Snapshot().Class)
			require.Equal(t, 1, calls)
			require.True(t, svc.ReplayBlocked())
		})
	}
}

func TestReplayPreparationCanceledInputWalkClearsIntent(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	txMap := shamap.New(shamap.TypeTransaction)
	require.NoError(t, txMap.PutWithNodeType([32]byte{0x42}, []byte("transaction bytes fixture"), shamap.NodeTypeTransactionWithMeta))
	svc.SetReplayHooks(ReplayHooks{AcquireParent: func(uint32, [32]byte) error { return nil }})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	svc.RecordReplayPreparationFailure(ctx, target.Header(), txMap, parent, true, shamap.ErrNodeNotInStore)
	fault := svc.replayFaults.Snapshot()
	require.Nil(t, fault)
	require.False(t, svc.ReplayBlocked())
}

func TestReplayPreparationCancellationDuringInputWalkClearsIntent(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	full := shamap.New(shamap.TypeTransaction)
	require.NoError(t, full.PutWithNodeType([32]byte{0x43}, []byte("transaction bytes fixture"), shamap.NodeTypeTransactionWithMeta))
	txHash, err := full.Hash()
	require.NoError(t, err)
	root, err := full.SerializeRoot()
	require.NoError(t, err)
	txMap := shamap.New(shamap.TypeTransaction)
	require.NoError(t, txMap.AddRootNode(txHash, root))
	family := &blockingReplayPreparationFamily{started: make(chan struct{})}
	txMap.SetFamily(family)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.RecordReplayPreparationFailure(ctx, target.Header(), txMap, parent, true, shamap.ErrNodeNotInStore)
		close(done)
	}()
	select {
	case <-family.started:
	case <-time.After(progressTimeout):
		t.Fatal("transaction walk did not reach the blocking family")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("canceled transaction walk did not return")
	}
	require.Nil(t, svc.replayFaults.Snapshot())
	require.False(t, svc.ReplayBlocked())
}

func TestReplayFaultPersistsReproducedMetadataDisagreement(t *testing.T) {
	svc := replayFaultService(t, filepath.Join(t.TempDir(), "fault.json"))
	parent := svc.GetClosedLedger()
	blob, txHash := startupPaymentBlob(t, "replay-fault-destination", 1)
	parsed, err := tx.ParseFromBinary(blob)
	require.NoError(t, err)
	_, err = svc.SubmitTransaction(parsed, blob, false)
	require.NoError(t, err)
	_, err = svc.AcceptLedger(context.Background())
	require.NoError(t, err)
	closed := svc.GetClosedLedger()
	targetMap, err := closed.TxMapSnapshot()
	require.NoError(t, err)
	targetMap, err = targetMap.SnapshotMutable()
	require.NoError(t, err)
	item, found, err := targetMap.Get(txHash)
	require.NoError(t, err)
	require.True(t, found)
	txBytes, metaBytes, err := tx.SplitTxWithMetaBlob(item.Data())
	require.NoError(t, err)
	meta, err := binarycodec.Decode(hex.EncodeToString(metaBytes))
	require.NoError(t, err)
	if meta["TransactionResult"] == "tesSUCCESS" {
		meta["TransactionResult"] = "tecNO_AUTH"
	} else {
		meta["TransactionResult"] = "tesSUCCESS"
	}
	encoded, err := binarycodec.Encode(meta)
	require.NoError(t, err)
	peerMeta, err := hex.DecodeString(encoded)
	require.NoError(t, err)
	txVL, err := tx.EncodeWithVL(txBytes)
	require.NoError(t, err)
	metaVL, err := tx.EncodeWithVL(peerMeta)
	require.NoError(t, err)
	require.NoError(t, targetMap.PutWithNodeType(txHash, append(txVL, metaVL...), shamap.NodeTypeTransactionWithMeta))
	h := closed.Header()
	h.TxHash, err = targetMap.Hash()
	require.NoError(t, err)
	h.Hash = header.CalculateHash(h)
	state, err := parent.StateMapSnapshot()
	require.NoError(t, err)
	target, err := ledger.NewFromHeader(h, state, targetMap, parent.Fees())
	require.NoError(t, err)
	replay, err := inbound.NewStoredLedgerReplay(parent, target, nil)
	require.NoError(t, err)
	_, err = svc.ApplyReplay(context.Background(), replay, mustReplayEngineConfig(t, svc, parent), true)
	require.ErrorIs(t, err, inbound.ErrReplayMetadataDiverged)
	require.Eventually(t, func() bool {
		f := svc.replayFaults.Snapshot()
		return f != nil && f.Class == replayfault.ExecutionDisagreement
	}, progressTimeout, time.Millisecond)
	fault := svc.replayFaults.Snapshot()
	var evidence replayEvidence
	require.NoError(t, json.Unmarshal(fault.Evidence, &evidence))
	require.Len(t, evidence.Transactions, 1)
	require.Equal(t, blob, evidence.Transactions[0].TxBytes)
	var detail inbound.ReplayFailure
	require.NoError(t, json.Unmarshal(evidence.Detail, &detail))
	require.Equal(t, txHash, detail.TxHash)
	require.Equal(t, peerMeta, detail.ExpectedMetadata)
	require.NotEqual(t, detail.ExpectedMetadata, detail.ActualMetadata)
	require.Same(t, closed, svc.GetClosedLedger())
	require.Error(t, svc.RevalidateReplayFault(context.Background(), fault.ID))
	require.True(t, svc.ReplayBlocked())
}

func recordTestReplayFault(store *replayfault.Store, fault replayfault.Fault) error {
	id, err := store.BeginReplay(fault)
	if err != nil {
		return err
	}
	return store.FailReplay(id, fault)
}

func TestReplayFaultQuorumAuthenticationSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	svc := replayFaultService(t, path)
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), Fees: parent.Fees(), ParentSnapshot: true}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{Class: replayfault.ExecutionDisagreement, ParentHash: parent.Hash(), TargetHash: target.Hash(), Sequence: target.Sequence(), Message: "previous engine disagreed", Evidence: raw}))
	fault := svc.replayFaults.Snapshot()
	_, err = svc.captureReplayParent(context.Background(), fault.ID, parent)
	require.NoError(t, err)
	require.ErrorContains(t, svc.RevalidateReplayFault(context.Background(), fault.ID), "lacks trusted-validation authentication")

	svc.AuthenticateReplayFault(target.Sequence(), [32]byte{0x01})
	require.False(t, svc.replayFaults.Snapshot().Authenticated)
	svc.AuthenticateReplayFault(target.Sequence(), target.Hash())
	require.True(t, svc.replayFaults.Snapshot().Authenticated)
	svc.Stop()

	restarted := replayFaultService(t, path)
	require.True(t, restarted.ReplayBlocked())
	require.NoError(t, restarted.RevalidateReplayFault(context.Background(), fault.ID))
	require.False(t, restarted.ReplayBlocked())
}

func TestReplayFaultAuthenticatedByQuorumBeforeFailure(t *testing.T) {
	svc := replayFaultService(t, filepath.Join(t.TempDir(), "fault.json"))
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, true)
	svc.AuthenticateReplayFault(target.Sequence(), target.Hash())
	replay, err := inbound.NewStoredLedgerReplay(parent, target, nil)
	require.NoError(t, err)
	_, err = svc.ApplyReplay(context.Background(), replay, mustReplayEngineConfig(t, svc, parent), false)
	require.Error(t, err)
	require.True(t, svc.replayFaults.Snapshot().Authenticated)
	require.Eventually(t, func() bool {
		f := svc.replayFaults.Snapshot()
		return f != nil && f.Class == replayfault.ExecutionDisagreement && f.Authenticated
	}, progressTimeout, time.Millisecond)
}

func TestReplayFaultAuthenticatedDuringRecovery(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	raw, err := json.Marshal(replayEvidence{Parent: parent.Header(), Target: target.Header(), Fees: parent.Fees()})
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Sequence: target.Sequence(), TargetHash: target.Hash(), ParentHash: parent.Hash(), Evidence: raw,
	}))
	svc.SetReplayHooks(ReplayHooks{AuthenticateTarget: func(h header.LedgerHeader) bool {
		svc.AuthenticateReplayFault(h.LedgerIndex, h.Hash)
		return false
	}})
	require.NoError(t, svc.RevalidateReplayFault(t.Context(), svc.replayFaults.Snapshot().ID))
	require.False(t, svc.ReplayBlocked())
}

func TestReplayFaultDiagnosisUsesPersistedAuthenticationOnParentFailure(t *testing.T) {
	svc := replayFaultService(t, "")
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), NetworkID: svc.config.NetworkID}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class:         replayfault.Unclassified,
		ParentHash:    parent.Hash(),
		TargetHash:    target.Hash(),
		Sequence:      target.Sequence(),
		Evidence:      raw,
		Authenticated: true,
	}))
	fault := svc.replayFaults.Snapshot()
	replay, err := inbound.NewStoredLedgerReplay(parent, target, nil)
	require.NoError(t, err)
	var repairCalls int
	svc.SetReplayHooks(ReplayHooks{AcquireParent: func(seq uint32, hash [32]byte) error {
		repairCalls++
		require.Equal(t, parent.Sequence(), seq)
		require.Equal(t, parent.Hash(), hash)
		return nil
	}})

	svc.diagnoseReplayFault(context.Background(), *fault, evidence, nil, replay, mustReplayEngineConfig(t, svc, parent), errors.New("replay parent unavailable"))

	require.Equal(t, 1, repairCalls)
	updated := svc.replayFaults.Snapshot()
	require.Equal(t, replayfault.MissingState, updated.Class)
	require.True(t, updated.Authenticated)
	var updatedEvidence replayEvidence
	require.NoError(t, json.Unmarshal(updated.Evidence, &updatedEvidence))
	require.True(t, updatedEvidence.Authenticated)
}

func TestReplayFaultCachedAuthenticationDrivesLiveRepair(t *testing.T) {
	tests := []struct {
		name   string
		origin string
		target func(*Service) *ledger.Ledger
		run    func(*Service, header.LedgerHeader, error)
	}{
		{
			name:   "state base recertification",
			origin: replayFaultOriginStateBaseRecertification,
			target: func(svc *Service) *ledger.Ledger { return svc.GetValidatedLedger() },
			run: func(svc *Service, h header.LedgerHeader, cause error) {
				svc.recordStateBaseRecertificationFailure(context.Background(), h, shamap.TypeState, cause)
			},
		},
		{
			name:   "execution",
			origin: replayFaultOriginExecution,
			target: func(svc *Service) *ledger.Ledger { return svc.GetClosedLedger() },
			run: func(svc *Service, h header.LedgerHeader, cause error) {
				svc.recordExecutionStateFailure(context.Background(), svc.GetClosedLedger(), cause)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			svc := replayFaultService(t, "")
			target := test.target(svc)
			h := target.Header()
			svc.AuthenticateReplayFault(h.LedgerIndex, h.Hash)
			var repairCalls int
			svc.SetReplayHooks(ReplayHooks{
				AuthenticateTarget: func(header.LedgerHeader) bool { return false },
				AcquireParent: func(seq uint32, hash [32]byte) error {
					repairCalls++
					require.Equal(t, h.LedgerIndex, seq)
					require.Equal(t, h.Hash, hash)
					return nil
				},
			})

			test.run(svc, h, &shamap.MissingNodeError{Hash: [32]byte{0x42}})

			require.Equal(t, 1, repairCalls)
			fault := svc.replayFaults.Snapshot()
			require.NotNil(t, fault)
			require.True(t, fault.Authenticated)
			var evidence replayEvidence
			require.NoError(t, json.Unmarshal(fault.Evidence, &evidence))
			require.Equal(t, test.origin, evidence.Origin)
			require.True(t, evidence.Authenticated)
		})
	}
}

func TestReplayFaultLiveRepairRejectsDifferentOrigin(t *testing.T) {
	svc := replayFaultService(t, "")
	h := svc.GetValidatedLedger().Header()
	evidence := replayEvidence{
		Origin:         replayFaultOriginExecution,
		Target:         h,
		NetworkID:      svc.config.NetworkID,
		RepairHash:     h.Hash,
		RepairSequence: h.LedgerIndex,
	}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class:         replayfault.MissingState,
		ParentHash:    h.ParentHash,
		TargetHash:    h.Hash,
		Sequence:      h.LedgerIndex,
		Evidence:      raw,
		Authenticated: true,
	}))
	var repairCalls int
	svc.SetReplayHooks(ReplayHooks{AcquireParent: func(uint32, [32]byte) error {
		repairCalls++
		return nil
	}})

	svc.recordStateBaseRecertificationFailure(context.Background(), h, shamap.TypeState, &shamap.MissingNodeError{Hash: [32]byte{0x43}})

	require.Zero(t, repairCalls)
	require.True(t, svc.ReplayBlocked())
}

func TestReplayFaultStartupActionRefreshesAfterQuorumAuthentication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fault.json")
	svc := replayFaultService(t, path)
	parent := svc.GetClosedLedger()
	target := replayFaultTarget(t, parent, false)
	evidence := replayEvidence{Parent: parent.Header(), Target: target.Header(), NetworkID: svc.config.NetworkID}
	raw, err := json.Marshal(evidence)
	require.NoError(t, err)
	require.NoError(t, recordTestReplayFault(svc.replayFaults, replayfault.Fault{
		Class:      replayfault.Unclassified,
		ParentHash: parent.Hash(),
		TargetHash: target.Hash(),
		Sequence:   target.Sequence(),
		Evidence:   raw,
	}))
	failure := &storedSHAMapVerificationFailure{
		mapType: shamap.TypeState,
		err:     &shamap.MissingNodeError{Hash: [32]byte{0x44}},
	}
	svc.recordStartupVerificationFailure(t.Context(), parent.Header(), failure)
	require.Equal(t, replayStartupUnauthenticatedAction, svc.ReplayFaultStatus().Recovery.OperatorAction)

	svc.AuthenticateReplayFault(target.Sequence(), target.Hash())
	status := svc.ReplayFaultStatus()
	require.Equal(t, replayStartupAuthenticatedAction, status.Recovery.OperatorAction)
	require.Equal(t, replayStartupAuthenticatedAction, status.Fault.OperatorAction)
	svc.Stop()
	restarted := replayFaultService(t, path)
	require.Equal(t, replayStartupAuthenticatedAction, restarted.ReplayFaultStatus().Recovery.OperatorAction)
	restarted.recordStartupVerificationFailure(t.Context(), parent.Header(), failure)
	require.Equal(t, replayStartupAuthenticatedAction, restarted.replayFaults.Snapshot().OperatorAction)
}
