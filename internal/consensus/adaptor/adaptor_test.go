package adaptor

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/LeJamon/go-xrpl/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestLedgerService(t *testing.T) *service.Service {
	t.Helper()
	cfg := service.Config{
		Standalone:    true, // standalone for tests that expect seq 2
		GenesisConfig: genesis.DefaultConfig(),
	}
	svc, err := service.New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	return svc
}

func newTestAdaptor(t *testing.T) *Adaptor {
	t.Helper()
	svc := newTestLedgerService(t)

	// Create a validator identity from a known test seed
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	require.NotNil(t, identity)

	validators := []consensus.NodeID{identity.NodeID}

	return New(Config{
		LedgerService: svc,
		Identity:      identity,
		Validators:    validators,
	})
}

func newTestAdaptorWithFeeEscalation(t *testing.T) *Adaptor {
	t.Helper()
	queueCfg := txq.StandaloneConfig()
	queueCfg.MinimumTxnInLedgerStandalone = 1
	queueCfg.TargetTxnInLedger = 1
	svc, err := service.New(service.Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
		TxQ:           &queueCfg,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	return New(Config{
		LedgerService: svc,
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
	})
}

func TestAdaptorCreation(t *testing.T) {
	a := newTestAdaptor(t)
	require.NotNil(t, a)

	// Should be a validator
	assert.True(t, a.IsValidator())

	// Should have a validator key
	key, err := a.GetValidatorKey()
	assert.NoError(t, err)
	assert.NotEqual(t, consensus.NodeID{}, key)

	// Quorum for 1 validator should be 1
	assert.Equal(t, 1, a.GetQuorum())

	// Initial operating mode should be disconnected
	assert.Equal(t, consensus.OpModeDisconnected, a.GetOperatingMode())

	// The single validator should be trusted
	assert.True(t, a.IsTrusted(key))

	// A random node should not be trusted
	assert.False(t, a.IsTrusted(consensus.NodeID{0x99}))

	// GetTrustedValidators should return our validator
	validators := a.GetTrustedValidators()
	assert.Len(t, validators, 1)
	assert.Equal(t, key, validators[0])
}

// TestComputeQuorum pins R6b.3 dynamic quorum math. Mirrors rippled's
// calculateQuorum (ValidatorList.cpp:1906-1907,2061-2087):
// max(ceil(0.8 * (trusted - disabled)), ceil(0.6 * trusted)). The second
// term is the negative-UNL AbsoluteMinimumQuorum floor — within the 25%
// negUNL cap the 0.8 term dominates, so the floor only engages beyond the
// cap. Pre-R6b.3 quorum was frozen at ceil(0.8 * trusted) at Adaptor
// construction and never recomputed, so partial-UNL outages slowed
// finality vs. rippled.
func TestComputeQuorum(t *testing.T) {
	tests := []struct {
		name     string
		trusted  int
		disabled int
		want     int
	}{
		{"standalone", 0, 0, 0},
		{"single_validator_no_negunl", 1, 0, 1},
		{"five_validators_no_negunl", 5, 0, 4},
		{"five_validators_two_negunl", 5, 2, 3},   // max(ceil(0.8*3),ceil(0.6*5)) = max(3,3) = 3
		{"ten_validators_three_negunl", 10, 3, 6}, // max(ceil(0.8*7),ceil(0.6*10)) = max(6,6) = 6
		// Floor binds: disabled beyond the 25% cap, so ceil(0.6*trusted)
		// dominates ceil(0.8*effective) — matching rippled's clamp.
		{"five_validators_four_negunl", 5, 4, 3},         // max(ceil(0.8*1),ceil(0.6*5))  = max(1,3)  = 3
		{"twenty_validators_ten_negunl", 20, 10, 12},     // max(ceil(0.8*10),ceil(0.6*20)) = max(8,12) = 12
		{"hundred_validators_forty_negunl", 100, 40, 60}, // max(ceil(0.8*60),ceil(0.6*100)) = max(48,60) = 60
		// Edge: all trusted on negUNL → unreachable quorum.
		{"all_disabled", 5, 5, math.MaxInt},
		// More disabled than trusted (shouldn't happen but must be safe)
		{"over_disabled", 5, 7, math.MaxInt},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeQuorum(tc.trusted, tc.disabled)
			assert.Equal(t, tc.want, got,
				"computeQuorum(trusted=%d, disabled=%d)", tc.trusted, tc.disabled)
		})
	}
}

// TestAdaptor_CookieIsAlwaysNonZero pins the boot-cookie contract
// rippled relies on for sfCookie under HardenedValidations
// (RCLConsensus.cpp:813-818): the cookie generated at construction is
// never zero, so soeDEFAULT serialization always includes the field.
// Issue #363 E2.
func TestAdaptor_CookieIsAlwaysNonZero(t *testing.T) {
	for range 16 {
		a := newTestAdaptor(t)
		assert.NotZero(t, a.GetCookie(),
			"Adaptor.cookie must be non-zero at boot; serializer omits zero (soeDEFAULT)")
	}
}

func TestAdaptorNonValidator(t *testing.T) {
	svc := newTestLedgerService(t)
	a := New(Config{
		LedgerService: svc,
		Identity:      nil, // no validator identity
	})

	assert.False(t, a.IsValidator())

	_, err := a.GetValidatorKey()
	assert.ErrorIs(t, err, errNoValidatorKey)
}

func TestAdaptorOperatingMode(t *testing.T) {
	a := newTestAdaptor(t)

	assert.Equal(t, consensus.OpModeDisconnected, a.GetOperatingMode())

	a.SetOperatingMode(consensus.OpModeConnected)
	assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())

	a.SetOperatingMode(consensus.OpModeFull)
	assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
}

func TestOperatingModeChangeCallbackRunsAfterEffectiveTransition(t *testing.T) {
	a := New(Config{})
	changed := make(chan consensus.OperatingMode, 1)
	a.SetOnOperatingModeChange(func(mode consensus.OperatingMode) {
		if got := a.GetOperatingMode(); got != mode {
			t.Errorf("callback mode = %v, current mode = %v", mode, got)
		}
		changed <- mode
	})

	a.SetOperatingMode(consensus.OpModeDisconnected)
	select {
	case mode := <-changed:
		t.Fatalf("same-mode update published %v", mode)
	default:
	}

	go a.SetOperatingMode(consensus.OpModeConnected)
	select {
	case mode := <-changed:
		if mode != consensus.OpModeConnected {
			t.Fatalf("callback mode = %v", mode)
		}
	case <-time.After(progressTimeout):
		t.Fatal("mode callback deadlocked on adaptor re-entry")
	}
}

func TestOperatingModeChangeCallbacksPreserveConcurrentTransitionOrder(t *testing.T) {
	a := New(Config{})
	callbackEntered := make(chan struct{})
	releaseCallback := make(chan struct{})
	callbacks := make(chan consensus.OperatingMode, 2)
	a.SetOnOperatingModeChange(func(mode consensus.OperatingMode) {
		if mode == consensus.OpModeConnected {
			close(callbackEntered)
			<-releaseCallback
		}
		callbacks <- mode
	})

	firstDone := make(chan struct{})
	go func() {
		a.SetOperatingMode(consensus.OpModeConnected)
		close(firstDone)
	}()
	select {
	case <-callbackEntered:
	case <-time.After(progressTimeout):
		t.Fatal("first mode callback did not start")
	}

	secondDone := make(chan struct{})
	go func() {
		a.SetOperatingMode(consensus.OpModeSyncing)
		close(secondDone)
	}()
	select {
	case <-secondDone:
	case <-time.After(progressTimeout):
		t.Fatal("second mode transition blocked behind callback")
	}
	select {
	case mode := <-callbacks:
		t.Fatalf("later mode callback overtook blocked transition: %v", mode)
	default:
	}

	close(releaseCallback)
	select {
	case <-firstDone:
	case <-time.After(progressTimeout):
		t.Fatal("mode callback drain did not complete")
	}
	for _, want := range []consensus.OperatingMode{consensus.OpModeConnected, consensus.OpModeSyncing} {
		select {
		case got := <-callbacks:
			if got != want {
				t.Fatalf("callback mode = %v, want %v", got, want)
			}
		case <-time.After(progressTimeout):
			t.Fatalf("missing callback for mode %v", want)
		}
	}
}

func TestOperatingModeChangeCallbackMaySetOperatingMode(t *testing.T) {
	a := New(Config{})
	callbacks := make(chan consensus.OperatingMode, 2)
	a.SetOnOperatingModeChange(func(mode consensus.OperatingMode) {
		callbacks <- mode
		if mode == consensus.OpModeConnected {
			a.SetOperatingMode(consensus.OpModeSyncing)
		}
	})

	done := make(chan struct{})
	go func() {
		a.SetOperatingMode(consensus.OpModeConnected)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("recursive mode transition deadlocked")
	}
	for _, want := range []consensus.OperatingMode{consensus.OpModeConnected, consensus.OpModeSyncing} {
		select {
		case got := <-callbacks:
			if got != want {
				t.Fatalf("callback mode = %v, want %v", got, want)
			}
		case <-time.After(progressTimeout):
			t.Fatalf("missing callback for mode %v", want)
		}
	}
}

func TestAdaptorGetLastClosedLedger(t *testing.T) {
	a := newTestAdaptor(t)

	lcl, err := a.GetLastClosedLedger()
	require.NoError(t, err)
	require.NotNil(t, lcl)

	// After Start(), the LCL should be sequence 2
	assert.Equal(t, uint32(2), lcl.Seq())
	assert.NotEqual(t, consensus.LedgerID{}, lcl.ID())
}

func TestAdaptorQuorumCalculation(t *testing.T) {
	svc := newTestLedgerService(t)

	tests := []struct {
		numValidators  int
		expectedQuorum int
	}{
		{1, 1},
		{2, 2},
		{3, 3},
		{4, 4},
		{5, 4},
		{10, 8},
		{20, 16},
		{100, 80},
	}

	for _, tt := range tests {
		validators := make([]consensus.NodeID, tt.numValidators)
		for i := range validators {
			validators[i] = consensus.NodeID{byte(i)}
		}
		a := New(Config{
			LedgerService: svc,
			Validators:    validators,
		})
		assert.Equal(t, tt.expectedQuorum, a.GetQuorum(),
			"quorum for %d validators", tt.numValidators)
	}
}

func TestAdaptorQuorumUnavailableValidatorList(t *testing.T) {
	quorumUnavailable := false
	a := New(Config{
		Validators:        []consensus.NodeID{{1}, {2}, {3}},
		UNLBlocked:        func() bool { return true },
		QuorumUnavailable: func() bool { return quorumUnavailable },
	})
	assert.Equal(t, 3, a.GetQuorum(), "UNL lock-down alone does not disable quorum")

	quorumUnavailable = true
	assert.Equal(t, math.MaxInt, a.GetQuorum())

	quorumUnavailable = false
	assert.Equal(t, 3, a.GetQuorum())
}

// TestSetTrustedValidators_AtomicSwap pins the runtime UNL-reload
// primitive: every reader (GetTrustedValidators, IsTrusted, GetQuorum,
// and the master-key snapshot consumed by NegativeUNL voting) must
// observe the new set as a unit. Mirrors the writable surface of
// rippled's ValidatorList::updateTrusted (ValidatorList.cpp:2061-2087).
func TestSetTrustedValidators_AtomicSwap(t *testing.T) {
	svc := newTestLedgerService(t)
	initial := []consensus.NodeID{{0x01}, {0x02}, {0x03}}
	a := New(Config{
		LedgerService: svc,
		Validators:    initial,
	})
	require.Equal(t, 3, a.GetQuorum(), "initial quorum: ceil(0.8*3) = 3")
	require.True(t, a.IsTrusted(consensus.NodeID{0x01}))
	require.False(t, a.IsTrusted(consensus.NodeID{0x04}))

	next := []consensus.NodeID{{0x01}, {0x04}, {0x05}, {0x06}, {0x07}}
	masterKeys := [][33]byte{
		{0x02, 0xAA}, {0x02, 0xBB}, {0x02, 0xCC}, {0x02, 0xDD}, {0x02, 0xEE},
	}
	a.SetTrustedValidators(next, masterKeys)

	got, quorum := a.GetTrustedValidatorsAndQuorum()
	assert.ElementsMatch(t, next, got, "GetTrustedValidators reflects new set")
	gotMasters := a.GetTrustedMasterKeys()
	assert.Equal(t, masterKeys, gotMasters, "GetTrustedMasterKeys reflects new set")
	gotMasters[0] = [33]byte{0xFF}
	assert.Equal(t, masterKeys, a.GetTrustedMasterKeys(), "GetTrustedMasterKeys returns a copy")
	assert.True(t, a.IsTrusted(consensus.NodeID{0x04}), "newly added is trusted")
	assert.False(t, a.IsTrusted(consensus.NodeID{0x02}), "removed is no longer trusted")
	assert.Equal(t, 4, quorum, "quorum recomputes in the same snapshot: ceil(0.8*5) = 4")

	// Master keys must be visible to the NegativeUNL voting path. Read
	// under the lock the same way GenerateNegativeUNLPseudoTx does.
	a.trustUpdateMu.Lock()
	a.mu.Lock()
	mkLen := len(a.trustedMasterKeys)
	a.mu.Unlock()
	a.trustUpdateMu.Unlock()
	assert.Equal(t, len(masterKeys), mkLen, "trustedMasterKeys swapped atomically")

	// Empty swap clears the set (standalone-mode transition).
	a.SetTrustedValidators(nil, nil)
	got, quorum = a.GetTrustedValidatorsAndQuorum()
	assert.Empty(t, got)
	assert.Equal(t, 0, quorum, "empty trusted set → quorum 0 (no gate)")
}

func TestNewRetainsTrustedMasterKeysWithoutLocalIdentity(t *testing.T) {
	validators := []consensus.NodeID{{0x01}, {0x02}}
	masterKeys := [][33]byte{{0x02, 0xAA}, {0x02, 0xBB}}
	a := New(Config{
		Validators:          validators,
		ValidatorMasterKeys: masterKeys,
	})

	assert.Equal(t, masterKeys, a.GetTrustedMasterKeys())
}

func TestTxSetCreateAndLookup(t *testing.T) {
	a := newTestAdaptor(t)

	// Blobs must be >= 12 bytes (SHAMap transaction leaf minimum)
	blobs := [][]byte{
		{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C},
		{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1A, 0x1B, 0x1C},
	}

	ts, err := a.BuildTxSet(blobs)
	require.NoError(t, err)
	assert.Equal(t, 2, ts.Size())
	assert.NotEqual(t, consensus.TxSetID{}, ts.ID())

	// Should be retrievable from cache
	retrieved, err := a.GetTxSet(ts.ID())
	require.NoError(t, err)
	assert.Equal(t, ts.ID(), retrieved.ID())

	// Unknown ID should error
	_, err = a.GetTxSet(consensus.TxSetID{0xFF})
	assert.Error(t, err)
}

func TestTxSetContains(t *testing.T) {
	blob1 := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C}
	blob2 := []byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1A, 0x1B, 0x1C}
	blob3 := []byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x29, 0x2A, 0x2B, 0x2C}

	ts, err := newTxSet([][]byte{blob1, blob2})
	require.NoError(t, err)

	id1 := computeTxID(blob1)
	id2 := computeTxID(blob2)
	id3 := computeTxID(blob3)

	assert.True(t, ts.Contains(id1))
	assert.True(t, ts.Contains(id2))
	assert.False(t, ts.Contains(id3))
}

func TestProposalSignVerify(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)

	proposal := &consensus.Proposal{
		Round: consensus.RoundID{
			Seq:        3,
			ParentHash: [32]byte{0x01},
		},
		NodeID:         identity.NodeID,
		Position:       0,
		TxSet:          consensus.TxSetID{0x02},
		CloseTime:      time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		PreviousLedger: consensus.LedgerID{0x03},
		Timestamp:      time.Now(),
	}

	// Sign
	err = identity.SignProposal(proposal)
	require.NoError(t, err)
	assert.NotEmpty(t, proposal.Signature)

	err = verifyProposal(proposal)
	assert.NoError(t, err)

	// Tamper and verify fails
	proposal.Position = 99
	err = verifyProposal(proposal)
	assert.Error(t, err)
}

func TestValidationSignVerify(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)

	validation := &consensus.Validation{
		LedgerID:  consensus.LedgerID{0x01},
		LedgerSeq: 5,
		NodeID:    identity.NodeID,
		SignTime:  time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		Full:      true,
		Cookie:    12345,
		LoadFee:   256,
	}

	// Sign
	err = identity.SignValidation(validation)
	require.NoError(t, err)
	assert.NotEmpty(t, validation.Signature)

	err = verifyValidation(validation)
	assert.NoError(t, err)

	// Tamper and verify fails
	validation.LedgerSeq = 99
	err = verifyValidation(validation)
	assert.Error(t, err)
}

func TestValidatorIdentityFromSeed(t *testing.T) {
	// Nil seed should return nil identity
	identity, err := NewValidatorIdentity("")
	assert.NoError(t, err)
	assert.Nil(t, identity)

	// Valid seed should produce an identity
	identity, err = NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	assert.NoError(t, err)
	assert.NotNil(t, identity)
	// Seed-only identity: master == signing == NodeID, no manifest.
	assert.Equal(t, identity.MasterKey, identity.SigningKey)
	assert.NotEqual(t, consensus.NodeID{}, identity.NodeID)
	assert.Nil(t, identity.Manifest)
	assert.Nil(t, identity.SerializedMfst)
}

func TestLedgerWrapper(t *testing.T) {
	svc := newTestLedgerService(t)

	l := svc.GetClosedLedger()
	require.NotNil(t, l)

	wrapper := WrapLedger(l)
	assert.Equal(t, uint32(2), wrapper.Seq())
	assert.NotEqual(t, consensus.LedgerID{}, wrapper.ID())
	assert.NotNil(t, wrapper.Bytes())
	assert.Equal(t, l, wrapper.Unwrap())
	assert.False(t, wrapper.CloseTime().IsZero())
}

func TestLedgerWrapperTxSetID(t *testing.T) {
	empty := makeClosedLedgerWithTxs(t, nil)
	assert.Equal(t, consensus.TxSetID{}, WrapLedger(empty).TxSetID())

	withTx := makeClosedLedgerWithTxs(t, []struct {
		key  [32]byte
		blob []byte
	}{{fixedKey32(0x05), []byte("some-tx-blob-padded")}})
	assert.NotEqual(t, consensus.TxSetID{}, WrapLedger(withTx).TxSetID())
}

func TestAdaptorNetworkNoopDefault(t *testing.T) {
	svc := newTestLedgerService(t)
	a := New(Config{
		LedgerService: svc,
	})

	// Network operations should not panic with noop sender
	assert.NoError(t, a.BroadcastProposal(&consensus.Proposal{}))
	assert.NoError(t, a.BroadcastValidation(&consensus.Validation{}))
	assert.NoError(t, a.RelayProposal(&consensus.Proposal{}, 0))
	assert.NoError(t, a.RelayValidation(&consensus.Validation{}, 0))
	assert.NoError(t, a.RequestTxSet(consensus.TxSetID{}))
	assert.NoError(t, a.RequestLedger(consensus.LedgerID{}))
}

// TestAdaptor_OnLedgerFullyValidated_FlipsValidatedLedger covers the
// quorum-gate end-to-end at the adaptor layer:
// the consensus engine's ValidationTracker fires
// adaptor.OnLedgerFullyValidated(hash, seq) when trusted-validation
// quorum is met, and the adaptor then advances the ledger service's
// validatedLedger pointer iff the local ledger at that seq matches
// the quorum-validated hash.
func TestAdaptor_OnLedgerFullyValidated_FlipsValidatedLedger(t *testing.T) {
	a := newTestAdaptor(t)

	// Drive a closed ledger so we have something in history beyond
	// genesis. AcceptLedger advances closed and (in standalone mode)
	// validated to the same ledger.
	svc := a.ledgerService
	closedSeq, err := svc.AcceptLedger(context.TODO())
	require.NoError(t, err)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	require.Equal(t, closedSeq, closed.Sequence())

	// Re-stage so validatedLedger is genesis (the standalone-init
	// auto-validate path is independent of our quorum gate). For the
	// purposes of this test we want to verify that calling
	// OnLedgerFullyValidated explicitly flips validatedLedger.
	// The ledger is already in history, so the fork-guarded
	// SetValidatedLedger inside OnLedgerFullyValidated should accept
	// it as a match for closedSeq + closedHash.
	a.OnLedgerFullyValidated(consensus.LedgerID(closed.Hash()), closedSeq)

	got := svc.GetValidatedLedger()
	require.NotNil(t, got)
	assert.Equal(t, closedSeq, got.Sequence(),
		"OnLedgerFullyValidated should advance validated_ledger to the quorum-validated seq")
	assert.Equal(t, closed.Hash(), got.Hash(),
		"OnLedgerFullyValidated should advance to the matching hash")
}

// TestAdaptor_OnLedgerFullyValidated_HashMismatchIsNoop verifies the
// fork guard: if the engine signals quorum on a hash that doesn't
// match what we have at that seq locally, we must NOT silently flip
// validated_ledger to the wrong-fork ledger we hold. Mirrors
// rippled's checkAccept which works off the ledger pointer (hash +
// seq), not seq alone.
func TestAdaptor_OnLedgerFullyValidated_HashMismatchIsNoop(t *testing.T) {
	a := newTestAdaptor(t)
	svc := a.ledgerService

	// Get to seq=2 via standalone close; capture the existing
	// validated state so we can prove it didn't move.
	closedSeq, err := svc.AcceptLedger(context.TODO())
	require.NoError(t, err)
	priorValidated := svc.GetValidatedLedger()
	require.NotNil(t, priorValidated)

	// Construct a deliberately-different hash at the same seq.
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	var foreignHash [32]byte
	closedHash := closed.Hash()
	copy(foreignHash[:], closedHash[:])
	foreignHash[0] ^= 0xFF

	a.OnLedgerFullyValidated(consensus.LedgerID(foreignHash), closedSeq)

	// validatedLedger must still be the previous one — we don't have
	// the foreign hash in history, so the fork guard must reject.
	after := svc.GetValidatedLedger()
	require.NotNil(t, after)
	assert.Equal(t, priorValidated.Hash(), after.Hash(),
		"validated_ledger must not flip to a hash we don't hold")
}

func TestValidatedSignTimeUsesSampleMedian(t *testing.T) {
	a := newTestAdaptor(t)
	a.SetTrustedValidators(
		[]consensus.NodeID{{0x01}, {0x02}},
		[][33]byte{{0x01}, {0x02}},
	)
	ledgerID := consensus.LedgerID{0x42}
	t0 := time.Unix(1_700_000_000, 0).UTC()
	t1 := t0.Add(10 * time.Second)
	a.SetValidationHistorian(&stubHistorian{byLedger: map[consensus.LedgerID][]*consensus.Validation{
		ledgerID: {
			{LedgerSeq: 7, Full: true, SignTime: t1.Add(900 * time.Millisecond)},
			{LedgerSeq: 7, Full: true, SignTime: t0.Add(500 * time.Millisecond)},
			{LedgerSeq: 7, SignTime: t0.Add(-time.Hour)},
			{LedgerSeq: 8, Full: true, SignTime: t0.Add(time.Hour)},
		},
	}})

	assert.Equal(t, t0.Add(5*time.Second), a.validatedSignTime(ledgerID, 7))

	a.SetTrustedValidators(nil, nil)
	a.SetValidationHistorian(&stubHistorian{})
	assert.True(t, a.validatedSignTime(ledgerID, 7).IsZero())
}

type recheckingHistorian struct {
	*stubHistorian
	validations []*consensus.Validation
	quorum      int
	accepted    bool
	calls       int
	gotLedgerID consensus.LedgerID
	gotSeq      uint32
}

func (h *recheckingHistorian) RecheckFullyValidated(
	ledgerID consensus.LedgerID,
	seq uint32,
) ([]*consensus.Validation, int, bool) {
	h.calls++
	h.gotLedgerID = ledgerID
	h.gotSeq = seq
	return h.validations, h.quorum, h.accepted
}

func TestCompletionRecheckUsesFreshValidationSnapshot(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0).UTC()
	historian := &recheckingHistorian{
		stubHistorian: &stubHistorian{},
		validations: []*consensus.Validation{
			{LedgerSeq: 7, Full: true, SignTime: t0.Add(500 * time.Millisecond)},
			{LedgerSeq: 7, Full: true, SignTime: t0.Add(10*time.Second + 900*time.Millisecond)},
		},
		quorum:   2,
		accepted: true,
	}

	a := newTestAdaptor(t)
	a.SetValidationHistorian(historian)
	signTime, result := a.recheckFullyValidated(7, [32]byte{0x42})
	assert.Equal(t, validationRecheckAccepted, result)
	assert.Equal(t, t0.Add(5*time.Second), signTime)
	assert.Equal(t, 1, historian.calls)
	assert.Equal(t, consensus.LedgerID{0x42}, historian.gotLedgerID)
	assert.Equal(t, uint32(7), historian.gotSeq)

	historian.accepted = false
	signTime, result = a.recheckFullyValidated(7, [32]byte{0x42})
	assert.Equal(t, validationRecheckBelowQuorum, result)
	assert.True(t, signTime.IsZero())
	assert.Equal(t, 2, historian.calls)
}

// TestGetParentLedgerForReplay_RejectsOpenLedger guards against the
// replay-delta live-lock that bit goxrpl-1 in the consensus enclave.
// When LCL is at seq N-1 and openLedger is at seq N, asking for the
// parent of seq N+1 must NOT return openLedger — openLedger has
// header.Hash == [32]byte{} until Close(), so callers using the
// returned ledger's hash as a chain anchor (the replay-delta
// verifier in particular) would receive 0x000...
func TestGetParentLedgerForReplay_RejectsOpenLedger(t *testing.T) {
	a := newTestAdaptor(t)
	svc := a.LedgerService()

	// LCL is at the genesis seq after Start. Accept once so closedLedger
	// is at seq 2 and openLedger advances to seq 3.
	_, err := svc.AcceptLedger(context.TODO())
	require.NoError(t, err)
	closedSeq := svc.GetClosedLedgerIndex()
	openSeq := svc.GetCurrentLedgerIndex()
	require.Equal(t, closedSeq+1, openSeq,
		"openLedger should be one above LCL")

	// Asking for parent of openSeq+1 → parent should be at openSeq,
	// which is the OPEN ledger. The fix returns nil instead of an
	// unclosed ledger whose Hash() is zero.
	parent := a.GetParentLedgerForReplay(openSeq + 1)
	if parent != nil {
		assert.NotEqual(t, [32]byte{}, parent.Hash(),
			"parent returned for replay must have a non-zero hash; "+
				"openLedger has zero Hash until Close() and is unsafe "+
				"to use as a chain anchor")
	}
}

// stubLedger is a minimal consensus.Ledger whose CloseTime, ID, and parent
// link are fully controllable by tests. CloseTime drives the FULL-promote
// recency window; ID lets us exercise the peer-LCL-disagrees gate; parentID
// backs the preferredLCL ancestor resolution.
type stubLedger struct {
	id        consensus.LedgerID
	seq       uint32
	parentID  consensus.LedgerID
	closeTime time.Time
}

func (s stubLedger) ID() consensus.LedgerID       { return s.id }
func (s stubLedger) Seq() uint32                  { return s.seq }
func (s stubLedger) ParentID() consensus.LedgerID { return s.parentID }
func (s stubLedger) CloseTime() time.Time         { return s.closeTime }
func (s stubLedger) TxSetID() consensus.TxSetID   { return consensus.TxSetID{} }
func (s stubLedger) Bytes() []byte                { return nil }

// TestOnConsensusReached_AutoPromote pins the rippled-faithful
// endConsensus auto-promote (NetworkOPs.cpp:2197-2213) that lets a
// fresh genesis bootstrap escape OpModeConnected. Without this, the
// only paths to OpModeTracking require a peer ahead of us — which is
// impossible on a clean network start where everyone is at genesis.
//
// Mirrors:
//
//	CONNECTED | SYNCING  → TRACKING
//	CONNECTED | TRACKING → FULL  (if now < closeTime + 2 * resolution)
func TestOnConsensusReached_AutoPromote(t *testing.T) {
	t.Run("connected_with_recent_close_promotes_to_full", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		l := stubLedger{seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
	})

	t.Run("syncing_with_stale_close_promotes_only_to_tracking", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeSyncing)
		// CloseTime far in the past — outside the 2*resolution window.
		l := stubLedger{seq: 3, closeTime: a.Now().Add(-10 * time.Minute)}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	})

	t.Run("tracking_with_recent_close_promotes_to_full", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeTracking)
		l := stubLedger{seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
	})

	t.Run("validated_network_ahead_promotes_only_to_tracking", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		a.networkValidatedSeq.Store(103)
		l := stubLedger{seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeTracking, a.GetOperatingMode())
	})

	t.Run("validated_network_one_ahead_allows_full", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		a.networkValidatedSeq.Store(4)
		l := stubLedger{seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode())
	})

	t.Run("disconnected_does_not_promote", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeDisconnected)
		l := stubLedger{seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeDisconnected, a.GetOperatingMode(),
			"Disconnected must stay Disconnected — no peers means no consensus, "+
				"and a stale lingering callback must not bypass the peer-count gate")
	})

	t.Run("full_stays_full", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeFull)
		l := stubLedger{seq: 3, closeTime: a.Now().Add(-10 * time.Minute)}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode(),
			"once Full, OnConsensusReached must not demote — demotions are "+
				"driven by wrongLedger/peer-disconnect paths, not by close-time freshness")
	})

	// peer_lcl_disagreement pins the rippled `!ledgerChange` gate
	// (NetworkOPs.cpp:2192, 2203): when peer-reported LCLs majority-
	// disagree with the just-built ledger, promotion is deferred so we
	// don't advertise FULL while seated on a contested chain.
	t.Run("peer_lcl_disagreement_defers_promote", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		ourLCL := consensus.LedgerID{0xAA}
		theirLCL := consensus.LedgerID{0xBB}
		a.UpdatePeerLCL(1, theirLCL)
		a.UpdatePeerLCL(2, theirLCL)
		a.UpdatePeerLCL(3, ourLCL)
		l := stubLedger{id: ourLCL, seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode(),
			"majority-disagreeing peer LCLs must defer promotion (proxy for rippled !ledgerChange)")
	})

	// no_peer_lcl_data falls through and promotes — the conservative
	// fall-through ensures fresh-bootstrap (no TMStatusChange messages
	// yet seen) still escapes OpModeConnected.
	t.Run("no_peer_lcl_data_still_promotes", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		l := stubLedger{id: consensus.LedgerID{0xAA}, seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode(),
			"with no peer LCL evidence, promotion proceeds — the genesis-bootstrap path")
	})

	// peer_lcl_majority_agrees promotes normally.
	t.Run("peer_lcl_majority_agrees_promotes", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		ourLCL := consensus.LedgerID{0xAA}
		theirLCL := consensus.LedgerID{0xBB}
		a.UpdatePeerLCL(1, ourLCL)
		a.UpdatePeerLCL(2, ourLCL)
		a.UpdatePeerLCL(3, theirLCL)
		l := stubLedger{id: ourLCL, seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode(),
			"peer LCL majority agreement permits promotion")
	})

	// trusted_preferred_overrides_peer_agreement is the core of #611:
	// trusted validations weighted through the ancestry trie take
	// priority over a raw peer-LCL majority (getPreferredLCL:941-946).
	// Even though every peer agrees with our ledger, a trusted preferred
	// LCL on a different chain must defer promotion.
	t.Run("trusted_preferred_overrides_peer_agreement", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		ourLCL := consensus.LedgerID{0xAA}
		theirLCL := consensus.LedgerID{0xBB}
		a.UpdatePeerLCL(1, ourLCL)
		a.UpdatePeerLCL(2, ourLCL)
		a.SetValidationHistorian(&stubHistorian{
			preferredID:  theirLCL,
			preferredSeq: 3,
			preferredOK:  true,
		})
		l := stubLedger{id: ourLCL, seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode(),
			"trusted-validation preferred LCL on a different chain must defer promotion despite peer agreement")
	})

	// trusted_preferred_overrides_peer_disagreement is the inverse: peers
	// majority-disagree, but the trusted preferred LCL is our own ledger,
	// so promotion proceeds — the trie's verdict supersedes peer counts.
	t.Run("trusted_preferred_overrides_peer_disagreement", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		ourLCL := consensus.LedgerID{0xAA}
		theirLCL := consensus.LedgerID{0xBB}
		a.UpdatePeerLCL(1, theirLCL)
		a.UpdatePeerLCL(2, theirLCL)
		a.UpdatePeerLCL(3, theirLCL)
		a.SetValidationHistorian(&stubHistorian{
			preferredID:  ourLCL,
			preferredSeq: 3,
			preferredOK:  true,
		})
		l := stubLedger{id: ourLCL, seq: 3, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode(),
			"trusted-validation preferred LCL matching ours permits promotion despite peer disagreement")
	})

	// trusted_ancestor_sticks_with_current mirrors rippled's
	// "Parent of preferred → stick with ledger" (Validations_test.cpp:840-845
	// / Validations.h:881-898): when the trie's preferred tip is behind our
	// just-closed ledger AND on our own chain (our parent — typical right
	// after close, before trusted validations for our seq land),
	// getPreferredLCL returns our own LCL, so promotion must proceed.
	t.Run("trusted_ancestor_sticks_with_current", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		ourLCL := consensus.LedgerID{0xAA}
		parentLCL := consensus.LedgerID{0x99}
		a.UpdatePeerLCL(1, ourLCL)
		a.UpdatePeerLCL(2, ourLCL)
		a.SetValidationHistorian(&stubHistorian{
			preferredID:  parentLCL,
			preferredSeq: 2,
			preferredOK:  true,
		})
		l := stubLedger{id: ourLCL, seq: 3, parentID: parentLCL, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeFull, a.GetOperatingMode(),
			"a preferred LCL that is our own parent is not a switch — promotion must proceed")
	})

	// trusted_lower_seq_fork_defers is the rippled counterpart
	// (Validations.h:892-895): a preferred tip at a LOWER seq on a chain we
	// cannot place in our ancestry IS a switch — the old seq>=ourSeq gate
	// wrongly promoted onto a minority fork here.
	t.Run("trusted_lower_seq_fork_defers", func(t *testing.T) {
		a := newTestAdaptor(t)
		a.SetOperatingMode(consensus.OpModeConnected)
		ourLCL := consensus.LedgerID{0xAA}
		forkLCL := consensus.LedgerID{0xBB}
		a.SetValidationHistorian(&stubHistorian{
			preferredID:  forkLCL,
			preferredSeq: 2,
			preferredOK:  true,
		})
		l := stubLedger{id: ourLCL, seq: 3, parentID: consensus.LedgerID{0x99}, closeTime: a.Now()}
		a.OnConsensusReached(l, nil, 0)
		assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode(),
			"a lower-seq preferred tip on a different chain is a switch — promotion must defer")
	})
}

func TestOnLedgerFullyValidated_DemotesFullWhenNetworkAhead(t *testing.T) {
	a := newTestAdaptor(t)
	a.SetOperatingMode(consensus.OpModeFull)
	closed := a.ledgerService.GetClosedLedger()
	require.NotNil(t, closed)

	seq := closed.Sequence() + 100
	a.OnLedgerFullyValidated(consensus.LedgerID{0xAB}, seq)

	assert.Equal(t, seq, a.networkValidatedSeq.Load())
	assert.Equal(t, consensus.OpModeConnected, a.GetOperatingMode())
}

// TestNew_SeedsRestartValidationFloor pins the boot-time seeding of the
// anti-double-sign floor (rippled setMaxDisallowedLedger,
// Application.cpp:2170): a validator whose relational DB already holds
// ledgers must record the max persisted seq at construction so the
// engine never re-signs a pre-restart sequence. Non-validators skip the
// read (rippled gates on validatorKeys_.keys).
func TestNew_SeedsRestartValidationFloor(t *testing.T) {
	ctx := context.Background()

	rm, err := sqlitedb.NewRepositoryManager(ctx, t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rm.Close()) })

	// Persist ledgers up to seq 742 as a prior run would have.
	for _, seq := range []relationaldb.LedgerIndex{740, 742, 741} {
		info := relationaldb.LedgerInfo{Sequence: seq}
		info.Hash[0] = byte(seq)
		require.NoError(t, rm.Ledger().SaveValidatedLedger(ctx, info))
	}

	cfg := service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()}
	cfg.Standalone = true
	cfg.GenesisConfig = genesis.DefaultConfig()
	cfg.RelationalDB = rm
	svc, err := service.New(cfg)
	require.NoError(t, err)

	require.Equal(t, uint32(742), svc.MaxPersistedLedgerSeq(ctx))

	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)

	a := New(Config{
		LedgerService: svc,
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
	})
	assert.Equal(t, uint32(742), a.GetMaxDisallowedLedgerSeq(),
		"validator must seed the restart floor from the persisted tip")

	observer := New(Config{LedgerService: svc})
	assert.Equal(t, uint32(0), observer.GetMaxDisallowedLedgerSeq(),
		"non-validators never emit, so the floor stays 0")
}

func TestAdaptorLedgerLookup(t *testing.T) {
	a := newTestAdaptor(t)
	lcl, err := a.GetLastClosedLedger()
	require.NoError(t, err)

	tests := []struct {
		name    string
		lookup  func() (consensus.Ledger, error)
		wantErr error
	}{
		{name: "by ID", lookup: func() (consensus.Ledger, error) { return a.GetLedger(lcl.ID()) }},
		{name: "unknown ID", lookup: func() (consensus.Ledger, error) { return a.GetLedger(consensus.LedgerID{0xDE, 0xAD}) }, wantErr: errLedgerNotFound},
		{name: "by sequence", lookup: func() (consensus.Ledger, error) { return a.GetLedgerBySeq(lcl.Seq()) }},
		{name: "unknown sequence", lookup: func() (consensus.Ledger, error) { return a.GetLedgerBySeq(99999) }, wantErr: errLedgerNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.lookup()
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, lcl.ID(), got.ID())
			assert.Equal(t, lcl.Seq(), got.Seq())
		})
	}
}

func TestAdaptorAccessors(t *testing.T) {
	tests := []struct {
		name           string
		newAdaptor     func(t *testing.T) *Adaptor
		feature        string
		wantValidated  bool
		wantPending    bool
		wantStandalone bool
	}{
		{
			name:       "without ledger service",
			newAdaptor: func(*testing.T) *Adaptor { return New(Config{}) },
			feature:    "HardenedValidations",
		},
		{
			name:           "started standalone",
			newAdaptor:     newTestAdaptor,
			feature:        "NonExistentFeatureXYZ",
			wantValidated:  true,
			wantPending:    true,
			wantStandalone: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.newAdaptor(t)
			assert.Equal(t, tc.wantValidated, a.GetValidatedLedgerHash() != consensus.LedgerID{})
			assert.Equal(t, tc.wantPending, a.GetPendingTxs() != nil)
			assert.Equal(t, tc.wantStandalone, a.IsStandalone())
			assert.True(t, a.IsFeatureEnabled(tc.feature), "unknown or unresolvable features default to enabled")
			assert.Nil(t, a.GetNegativeUNLMasters())
		})
	}
}

func TestAdaptorHasTxWithoutLedgerService(t *testing.T) {
	a := New(Config{})
	exists, err := a.HasTx(consensus.TxID{0x01})
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestAdaptorIsFeatureEnabledOnLedger(t *testing.T) {
	a := newTestAdaptor(t)
	lcl, err := a.GetLastClosedLedger()
	require.NoError(t, err)

	tests := []struct {
		name    string
		ledger  consensus.Ledger
		feature string
		want    bool
	}{
		{name: "nil ledger", feature: "HardenedValidations"},
		{name: "unwrapped ledger", ledger: stubLedger{}, feature: "HardenedValidations"},
		{name: "unknown feature", ledger: lcl, feature: "NonExistentFeatureXYZ"},
		{name: "enabled feature", ledger: lcl, feature: "NegativeUNL", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, a.IsFeatureEnabledOnLedger(tc.ledger, tc.feature))
		})
	}
}

func TestAdaptorBuildLedger(t *testing.T) {
	a := newTestAdaptor(t)

	lcl, err := a.GetLastClosedLedger()
	require.NoError(t, err)

	txSet, err := a.BuildTxSet(nil)
	require.NoError(t, err)

	built, err := a.BuildLedger(context.Background(), lcl, txSet, time.Now(), true, nil)
	require.NoError(t, err)
	require.NotNil(t, built)
	assert.Equal(t, lcl.Seq()+1, built.Seq())
}

func TestAdaptorBuildLedgerPropagatesCancellation(t *testing.T) {
	a := newTestAdaptor(t)
	lcl, err := a.GetLastClosedLedger()
	require.NoError(t, err)
	txSet, err := a.BuildTxSet(nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = a.BuildLedger(ctx, lcl, txSet, time.Now(), true, nil)
	require.ErrorIs(t, err, context.Canceled)
	closed := a.ledgerService.GetClosedLedger()
	require.NotNil(t, closed)
	assert.Equal(t, lcl.ID(), consensus.LedgerID(closed.Hash()))
}

func TestOnLedgerSwitchedMovesCanonicalFrontierBeforeBuild(t *testing.T) {
	a := newTestAdaptor(t)
	txSet, err := a.BuildTxSet(nil)
	require.NoError(t, err)
	preferred, err := a.GetLastClosedLedger()
	require.NoError(t, err)

	closeTime := time.Unix(1_700_000_000, 0)
	frontier := preferred
	for range 2 {
		closeTime = closeTime.Add(2 * time.Second)
		frontier, err = a.BuildLedger(context.Background(), frontier, txSet, closeTime, true, nil)
		require.NoError(t, err)
	}

	_, err = a.BuildLedger(context.Background(), preferred, txSet, closeTime.Add(2*time.Second), true, nil)
	require.ErrorIs(t, err, service.ErrConsensusParentMismatch)
	assert.Equal(t, frontier.ID(), consensus.LedgerID(a.ledgerService.GetClosedLedger().Hash()))

	a.OnLedgerSwitched(preferred)
	assert.Equal(t, preferred.ID(), consensus.LedgerID(a.ledgerService.GetClosedLedger().Hash()))
	assert.Equal(t, preferred.Seq()+1, a.ledgerService.GetCurrentLedgerIndex())
	built, err := a.BuildLedger(context.Background(), preferred, txSet, closeTime.Add(4*time.Second), true, nil)
	require.NoError(t, err)
	assert.Equal(t, preferred.Seq()+1, built.Seq())
	assert.Equal(t, preferred.ID(), built.ParentID())
}

func TestOnPreferredLedgerSwitchedDoesNotRepublishCanonicalFrontier(t *testing.T) {
	a := newTestAdaptor(t)
	closed := a.ledgerService.GetClosedLedger()
	require.NotNil(t, closed)
	historical, err := a.ledgerService.GetLedgerBySequence(closed.Sequence() - 1)
	require.NoError(t, err)
	require.NotNil(t, historical)

	require.NoError(t, a.OnPreferredLedgerSwitched(WrapLedger(historical)))
	assert.Equal(t, closed.Hash(), a.ledgerService.GetClosedLedger().Hash())
}

func TestPreparedPreferredSwitchRetainsPrepublicationHistoryFloor(t *testing.T) {
	svc := newTestLedgerService(t)
	t.Cleanup(svc.Stop)
	a, _ := newRecordingAdaptor(t, svc)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)

	_, child, _, _ := buildSuccessorAgainstParent(t, closed)
	_, selected, _, _ := buildSuccessorAgainstParent(t, child)
	for _, candidate := range []*ledger.Ledger{child, selected} {
		state, err := candidate.StateMapSnapshot()
		require.NoError(t, err)
		tx, err := candidate.TxMapSnapshot()
		require.NoError(t, err)
		header := candidate.Header()
		require.NoError(t, svc.StoreLedgerWithState(t.Context(), &header, state, tx))
	}

	var gotFloor uint32
	a.setOnLedgerSwitched(func(_ uint32, _, _ [32]byte, floor uint32) {
		gotFloor = floor
	})
	prepared, err := a.PreparePreferredLedger(t.Context(), WrapLedger(selected))
	require.NoError(t, err)
	require.NoError(t, prepared.Wait(t.Context()))
	published, err := prepared.TryPublish()
	require.NoError(t, err)
	require.True(t, published)
	prepared.Finish()
	prepared.Release()

	notifier, ok := prepared.(consensus.PreferredLedgerPreparationNotifier)
	require.True(t, ok)
	require.NoError(t, notifier.NotifyPreferredLedgerSwitched(WrapLedger(selected)))
	require.Equal(t, closed.Sequence(), gotFloor)
}

func TestAdaptorValidateAndStoreLedger(t *testing.T) {
	a := newTestAdaptor(t)

	lcl, err := a.GetLastClosedLedger()
	require.NoError(t, err)

	assert.NoError(t, a.ValidateLedger(lcl))
	assert.Error(t, a.ValidateLedger(stubLedger{id: consensus.LedgerID{0x01}}))
	assert.NoError(t, a.StoreLedger(lcl))
}

func TestAdaptorOnTxSetBuilt(t *testing.T) {
	var calls int
	var calledID consensus.TxSetID
	a := New(Config{
		OnTxSetBuilt: func(id consensus.TxSetID) {
			calls++
			calledID = id
		},
	})

	// The empty set (all-zero ID) is never announced — it recurs every
	// empty round and peers charge duplicate tsHAVE as useless data.
	_, err := a.BuildTxSet(nil)
	require.NoError(t, err)
	assert.Zero(t, calls, "empty set must not be announced")

	blob := []byte{0x12, 0x00, 0x34, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09}
	ts, err := a.BuildTxSet([][]byte{blob})
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "callback must fire for a fresh non-empty set")
	assert.Equal(t, ts.ID(), calledID)

	_, err = a.BuildTxSet([][]byte{blob})
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "same set hash must be announced at most once")
}

func TestAdaptorOnTxSetBuiltConcurrentUniqueSets(t *testing.T) {
	const setCount = 64

	announced := make(chan consensus.TxSetID, setCount)
	a := New(Config{
		OnTxSetBuilt: func(id consensus.TxSetID) {
			announced <- id
		},
	})

	var wg sync.WaitGroup
	errs := make(chan error, setCount)
	for i := range setCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			blob := []byte{
				0x12, 0x00, 0x34, 0x01, 0x02, 0x03,
				0x04, 0x05, 0x06, 0x07, byte(i >> 8), byte(i),
			}
			_, err := a.BuildTxSet([][]byte{blob})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	close(announced)

	for err := range errs {
		require.NoError(t, err)
	}
	ids := make(map[consensus.TxSetID]struct{}, setCount)
	for id := range announced {
		ids[id] = struct{}{}
	}
	assert.Len(t, ids, setCount)
}

func TestAdaptorGetValidatorSigningKey(t *testing.T) {
	a := newTestAdaptor(t)

	key, err := a.GetValidatorSigningKey()
	require.NoError(t, err)
	assert.NotEqual(t, [33]byte{}, key)

	svc := newTestLedgerService(t)
	noKey := New(Config{LedgerService: svc})
	_, err = noKey.GetValidatorSigningKey()
	assert.ErrorIs(t, err, errNoValidatorKey)
}

func TestAdaptorGetServerVersion(t *testing.T) {
	a := newTestAdaptor(t)
	v := a.GetServerVersion()
	assert.NotZero(t, v)
	assert.Equal(t, uint64(0x4000), v>>48)
	assert.Equal(t, version.EncodedServerVersion(), v)
}

func TestAdaptorGetFeeVote(t *testing.T) {
	a := newTestAdaptorWithConfig(t, FeeVoteStance{
		BaseFee:          42,
		ReserveBase:      1_000_000,
		ReserveIncrement: 500_000,
	}, nil)

	fv := a.GetFeeVote(nil)
	assert.Equal(t, uint64(42), fv.BaseFee)
	assert.Equal(t, uint64(1_000_000), fv.ReserveBase)
	assert.Equal(t, uint64(500_000), fv.ReserveIncrement)
	assert.True(t, fv.HasBaseFee())
	assert.True(t, fv.HasReserveBase())
	assert.True(t, fv.HasReserveIncrement())

	// Default zero config falls back to rippled defaults.
	a2 := newTestAdaptorWithConfig(t, FeeVoteStance{}, nil)
	fv2 := a2.GetFeeVote(nil)
	d := defaultFeeVote()
	assert.Equal(t, d.BaseFee, fv2.BaseFee)
	assert.Equal(t, uint64(d.ReserveBase), fv2.ReserveBase)
	assert.Equal(t, uint64(d.ReserveIncrement), fv2.ReserveIncrement)

	explicitZero := newTestAdaptorWithConfig(t, FeeVoteStance{
		BaseFeeSet:          true,
		ReserveBaseSet:      true,
		ReserveIncrementSet: true,
	}, nil).GetFeeVote(nil)
	assert.Zero(t, explicitZero.BaseFee)
	assert.Zero(t, explicitZero.ReserveBase)
	assert.Zero(t, explicitZero.ReserveIncrement)
	assert.True(t, explicitZero.HasBaseFee())
	assert.True(t, explicitZero.HasReserveBase())
	assert.True(t, explicitZero.HasReserveIncrement())

	current := a2.GetFeeVote(WrapLedger(a2.ledgerService.GetClosedLedger()))
	assert.False(t, current.HasBaseFee())
	assert.False(t, current.HasReserveBase())
	assert.False(t, current.HasReserveIncrement())
}

func TestAdaptorCloseOffset(t *testing.T) {
	a := newTestAdaptor(t)

	assert.Equal(t, time.Duration(0), a.CloseOffset())

	a.closeOffsetNs.Store(int64(5 * time.Second))
	assert.Equal(t, 5*time.Second, a.CloseOffset())
}

func TestAdaptorStateAccounting(t *testing.T) {
	a := newTestAdaptor(t)

	snap := a.StateAccounting()
	disc, ok := snap.Modes["disconnected"]
	assert.True(t, ok, "disconnected mode must appear in snapshot")
	assert.Equal(t, uint64(1), disc.Transitions)

	a.SetOperatingMode(consensus.OpModeConnected)
	snap2 := a.StateAccounting()
	conn, ok := snap2.Modes["connected"]
	assert.True(t, ok)
	assert.Equal(t, uint64(1), conn.Transitions)
}

func TestAdaptorOnPhaseChange(t *testing.T) {
	a := newTestAdaptor(t)

	// broadcastStatus reads the closed ledger.
	_, err := a.ledgerService.AcceptLedger(context.TODO())
	require.NoError(t, err)

	assert.NotPanics(t, func() {
		a.OnPhaseChange(consensus.PhaseOpen, consensus.PhaseEstablish)
		a.OnPhaseChange(consensus.PhaseEstablish, consensus.PhaseAccepted)
		a.OnPhaseChange(consensus.PhaseAccepted, consensus.PhaseOpen)
	})
}

// adg_newNonStandaloneService builds a consensus-mode service.
func adg_newNonStandaloneService(t *testing.T) *service.Service {
	t.Helper()
	cfg := service.Config{
		Standalone:    false,
		GenesisConfig: genesis.DefaultConfig(),
	}
	svc, err := service.New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	return svc
}

func TestAdaptorSetOnTxSetRequested(t *testing.T) {
	a := newTestAdaptor(t)

	var called bool
	var capturedID consensus.TxSetID
	a.SetOnTxSetRequested(func(id consensus.TxSetID) {
		called = true
		capturedID = id
	})

	want := consensus.TxSetID{0xAB, 0xCD}
	_ = a.RequestTxSet(want)

	assert.True(t, called)
	assert.Equal(t, want, capturedID)
}

type relaySlotCall struct {
	validatorKey []byte
	originPeer   uint64
	seenPeers    []uint64
}

type relaySlotRecorder struct {
	noopSender
	calls []relaySlotCall
}

func (r *relaySlotRecorder) UpdateRelaySlot(validatorKey []byte, originPeer uint64, seenPeers []uint64) {
	r.calls = append(r.calls, relaySlotCall{validatorKey: validatorKey, originPeer: originPeer, seenPeers: seenPeers})
}

func TestAdaptorUpdateRelaySlot(t *testing.T) {
	rec := &relaySlotRecorder{}
	a := New(Config{LedgerService: newTestLedgerService(t), Sender: rec})
	a.UpdateRelaySlot([]byte{0x02, 0x01, 0x02, 0x03}, 7, []uint64{1, 2, 3})
	require.Len(t, rec.calls, 1)
	assert.Equal(t, []byte{0x02, 0x01, 0x02, 0x03}, rec.calls[0].validatorKey)
	assert.Equal(t, uint64(7), rec.calls[0].originPeer)
	assert.ElementsMatch(t, []uint64{1, 2, 3}, rec.calls[0].seenPeers)
}
