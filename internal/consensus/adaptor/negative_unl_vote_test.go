package adaptor

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/negativeunlvote"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubLedgerReader satisfies the narrow interface negativeUNLState
// consumes (Read by keylet). Used to feed encoded NegativeUNL SLE
// bytes without standing up a full *ledger.Ledger fixture.
type stubLedgerReader struct {
	negativeUNLBytes []byte
}

func (s *stubLedgerReader) Read(k keylet.Keylet) ([]byte, error) {
	if k.Key == keylet.NegativeUNL().Key {
		return s.negativeUNLBytes, nil
	}
	return nil, nil
}

// stubSkipListProvider satisfies the narrow interface
// buildNegativeUNLScoreTable consumes.
type stubSkipListProvider struct {
	seq    uint32
	hashes [][32]byte
	err    error
}

func (s *stubSkipListProvider) Sequence() uint32 {
	return s.seq
}

func (s *stubSkipListProvider) SkipListHashes() ([][32]byte, error) {
	return s.hashes, s.err
}

// stubHistorian implements consensus.ValidationHistorian by returning
// per-ledger trusted validations from a pre-seeded map. The preferred*
// fields drive the preferred-LCL lookups; left zero they report "no
// trusted validations available" so the peer-LCL fallback is exercised.
type stubHistorian struct {
	byLedger     map[consensus.LedgerID][]*consensus.Validation
	preferredID  consensus.LedgerID
	preferredSeq uint32
	preferredOK  bool

	// keepLow/keepHigh record the last SetSeqToKeep call so tests can
	// assert the negative-UNL vote pins its scan window before reading.
	keepLow  uint32
	keepHigh uint32
}

func (s *stubHistorian) GetTrustedValidations(id consensus.LedgerID) []*consensus.Validation {
	return s.byLedger[id]
}

func (s *stubHistorian) GetTrustedFullValidations(id consensus.LedgerID, seq uint32) []*consensus.Validation {
	var out []*consensus.Validation
	for _, validation := range s.byLedger[id] {
		if validation != nil && validation.Full && validation.LedgerSeq == seq {
			out = append(out, validation)
		}
	}
	return out
}

func (s *stubHistorian) GetPreferred(largestIssued uint32) (consensus.PreferredLedger, bool) {
	return consensus.PreferredLedger{ID: s.preferredID, Seq: s.preferredSeq}, s.preferredOK
}

func (s *stubHistorian) PreferredFromValidations(minSeq uint32) (consensus.LedgerID, uint32, bool) {
	return s.preferredID, s.preferredSeq, s.preferredOK
}

func (s *stubHistorian) SetSeqToKeep(low, high uint32) {
	s.keepLow, s.keepHigh = low, high
}

func (s *stubHistorian) GetJSONTrie() map[string]any { return nil }

func TestAdaptor_GenerateNegativeUNLPseudoTx_EmitsNothing(t *testing.T) {
	closedLedger := func(a *Adaptor) consensus.Ledger { return WrapLedger(a.ledgerService.GetClosedLedger()) }
	tests := []struct {
		name  string
		setup func(t *testing.T) (*Adaptor, consensus.Ledger)
	}{
		{
			name: "no voter without master keys",
			setup: func(t *testing.T) (*Adaptor, consensus.Ledger) {
				a := newTestAdaptor(t)
				require.Nil(t, a.negUNLVoter)
				return a, closedLedger(a)
			},
		},
		{
			name: "no validation historian",
			setup: func(t *testing.T) (*Adaptor, consensus.Ledger) {
				a := newTestAdaptorWithMasters(t)
				require.NotNil(t, a.negUNLVoter)
				require.Nil(t, a.validationHistorian)
				return a, closedLedger(a)
			},
		},
		{
			name: "ledger not wrapped",
			setup: func(t *testing.T) (*Adaptor, consensus.Ledger) {
				a := newTestAdaptorWithMasters(t)
				a.SetValidationHistorian(&stubHistorian{})
				return a, notWrappedLedger{}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, prev := tc.setup(t)
			assert.Nil(t, a.GenerateNegativeUNLPseudoTx(prev))
		})
	}
}

func TestAdaptor_GenerateNegativeUNLPseudoTx_LeavesOutRevokedValidator(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	revocation := revokedManifest(t, 0x43)
	silent := revocation.MasterKey()
	masters := [][33]byte{identity.MasterKey, make33Byte(0x02), make33Byte(0x03), silent}
	nodes := make([]consensus.NodeID, len(masters))
	for i, master := range masters {
		nodes[i] = consensus.CalcNodeID(master)
	}

	svc := newTestService(t)
	prev := svc.GetClosedLedger()
	historian := &stubHistorian{byLedger: make(map[consensus.LedgerID][]*consensus.Validation)}
	for range protocol.FlagLedgerInterval {
		id := consensus.LedgerID(prev.Hash())
		for _, node := range nodes[:3] {
			historian.byLedger[id] = append(historian.byLedger[id], &consensus.Validation{
				NodeID: node, LedgerID: id, LedgerSeq: prev.Sequence(), Full: true,
			})
		}
		next, err := ledger.NewOpen(prev, prev.CloseTime().Add(10*time.Second))
		require.NoError(t, err)
		require.NoError(t, next.Close(next.CloseTime(), 0))
		prev = next
	}

	for _, revoked := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked=%t", revoked), func(t *testing.T) {
			cache := manifest.NewCache()
			if revoked {
				require.Equal(t, manifest.Accepted, cache.ApplyManifest(revocation, manifest.Uncapped))
			}
			a := New(Config{
				LedgerService:       svc,
				Identity:            identity,
				ValidatorManifests:  cache,
				Validators:          nodes,
				ValidatorMasterKeys: masters,
			})
			a.SetValidationHistorian(historian)

			blobs := a.GenerateNegativeUNLPseudoTx(WrapLedger(prev))
			if revoked {
				require.Empty(t, blobs)
				return
			}
			require.Len(t, blobs, 1)
			stx := decodeTx(t, blobs[0])
			require.Equal(t, hex.EncodeToString(silent[:]), stringFold(stx["UNLModifyValidator"]))
			require.EqualValues(t, 1, asUint(stx["UNLModifyDisabling"]))
		})
	}
}

func TestAdaptor_NegativeUNL_ExactThresholdLogsError(t *testing.T) {
	a := newTestAdaptor(t)
	var output bytes.Buffer
	a.logger = slog.New(slog.NewTextHandler(&output, nil))

	a.logNegativeUNLVoteError(1024, fmt.Errorf("wrapped: %w", negativeunlvote.ErrLocalCountAtThreshold))

	assert.Contains(t, output.String(), "level=ERROR")
	assert.Contains(t, output.String(), "equals strict voting threshold")
	assert.Contains(t, output.String(), "prev_seq=1024")
}

func TestNegativeUNLState(t *testing.T) {
	master1, master2, pending := make33Byte(0x01), make33Byte(0x02), make33Byte(0x03)
	populated, err := pseudo.SerializeNegativeUNLSLE(&pseudo.NegativeUNLSLE{
		DisabledValidators: []pseudo.DisabledValidator{
			{PublicKey: master1[:], FirstLedgerSequence: 256},
			{PublicKey: master2[:], FirstLedgerSequence: 512},
		},
		ValidatorToReEnable: pending[:],
	})
	require.NoError(t, err)

	tests := []struct {
		name         string
		sle          []byte
		wantDisabled [][33]byte
		wantReEnable *[33]byte
	}{
		{name: "absent entry"},
		{name: "disabled validators and pending re-enable", sle: populated, wantDisabled: [][33]byte{master1, master2}, wantReEnable: &pending},
	}
	a := newTestAdaptor(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state, err := a.negativeUNLState(&stubLedgerReader{negativeUNLBytes: tc.sle})
			require.NoError(t, err)
			if len(tc.wantDisabled) == 0 {
				assert.Empty(t, state.DisabledKeys)
			} else {
				assert.Equal(t, tc.wantDisabled, state.DisabledKeys)
			}
			assert.Nil(t, state.ToDisablePending)
			assert.Equal(t, tc.wantReEnable, state.ToReEnablePending)
		})
	}
}

// Scoring pins the historian's keep-range before reading so a concurrent
// ExpireOld cannot prune the window [prevSeq-interval, prevSeq+1+interval).
// The pin is set before the skip-list length check, as rippled calls
// setSeqToKeep before its ancestor-count gate, and its low end saturates at 0
// near the first flag ledger instead of wrapping.
func TestBuildScoreTable_IncompleteSkipList(t *testing.T) {
	tests := []struct {
		name     string
		prevSeq  uint32
		hashes   int
		wantHigh uint32
	}{
		{name: "short skip-list", hashes: 100, wantHigh: 1 + protocol.FlagLedgerInterval},
		{name: "first flag ledger", prevSeq: protocol.FlagLedgerInterval - 1, wantHigh: 2 * protocol.FlagLedgerInterval},
	}
	a := newTestAdaptor(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hist := &stubHistorian{}
			scoreTable, ok := a.buildNegativeUNLScoreTable(
				&stubSkipListProvider{seq: tc.prevSeq, hashes: make([][32]byte, tc.hashes)},
				hist,
			)
			require.False(t, ok, "an incomplete skip-list cannot build a table")
			assert.Nil(t, scoreTable)
			assert.Zero(t, hist.keepLow, "pin low saturates to 0, not a uint32 underflow")
			assert.Equal(t, tc.wantHigh, hist.keepHigh)
		})
	}
}

func TestBuildScoreTable_TalliesAcrossAncestors(t *testing.T) {
	local, other := consensus.NodeID{0x11}, consensus.NodeID{0x22}
	tests := []struct {
		name      string
		validated map[consensus.NodeID]uint32
	}{
		{
			name:      "local validator on every ancestor, other on the first 50",
			validated: map[consensus.NodeID]uint32{local: protocol.FlagLedgerInterval, other: 50},
		},
		{
			// Local participation does not gate building the table.
			name:      "local validator on half the ancestors",
			validated: map[consensus.NodeID]uint32{local: protocol.FlagLedgerInterval / 2, other: protocol.FlagLedgerInterval},
		},
	}
	const prevSeq = 2 * protocol.FlagLedgerInterval
	a := newTestAdaptor(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ancestors := make([][32]byte, protocol.FlagLedgerInterval)
			byLedger := make(map[consensus.LedgerID][]*consensus.Validation, len(ancestors))
			for i := range ancestors {
				ancestors[i] = [32]byte{byte(i >> 8), byte(i), 0xCD}
				id := consensus.LedgerID(ancestors[i])
				seq := prevSeq - protocol.FlagLedgerInterval + uint32(i)
				for node, count := range tc.validated {
					if uint32(i) < count {
						byLedger[id] = append(byLedger[id], &consensus.Validation{NodeID: node, LedgerID: id, LedgerSeq: seq, Full: true})
					}
				}
			}

			hist := &stubHistorian{byLedger: byLedger}
			scoreTable, ok := a.buildNegativeUNLScoreTable(&stubSkipListProvider{seq: prevSeq, hashes: ancestors}, hist)
			require.True(t, ok, "a full skip-list of FlagLedgerInterval ancestors builds the table")
			for node, count := range tc.validated {
				assert.Equal(t, count, scoreTable[node])
			}
			assert.Equal(t, prevSeq-protocol.FlagLedgerInterval, hist.keepLow, "keep-range low pins the oldest scanned ledger")
			assert.Equal(t, prevSeq+1+protocol.FlagLedgerInterval, hist.keepHigh, "keep-range high mirrors rippled's forward window")
		})
	}
}

// TestAdaptor_OnUNLChange_NoVoterIsNoOp covers the no-master-keys
// adaptor: OnUNLChange must be safe to call (a no-op) when the
// NegativeUNL voter was never constructed. Mirrors rippled's
// nUnlVote_ optional check at RCLConsensus.cpp:1040.
func TestAdaptor_OnUNLChange_NoVoterIsNoOp(t *testing.T) {
	a := newTestAdaptor(t)
	require.Nil(t, a.negUNLVoter, "fixture must produce a nil voter")
	a.OnUNLChange(256, []consensus.NodeID{{0x01}, {0x02}})
	a.OnUNLChange(0, nil)
}

type graceRoundAdaptor struct {
	*Adaptor
	parent consensus.Ledger
}

func (a *graceRoundAdaptor) GetLastClosedLedger() (consensus.Ledger, error) {
	return a.parent, nil
}

func TestNegativeUNLStartupVotes(t *testing.T) {
	silent, err := hex.DecodeString("0291A5C2DFD5825CDF2EF5ED8AA149962CB8E8BC100EF1167A89B891B20C91B233")
	require.NoError(t, err)
	const disableAt1024 = "5493C8B1409D6728B3428A63262D41A12FF74ACA3E96C760E1A4B12C4D453809"

	svc := newTestService(t)
	parent := svc.GetClosedLedger()
	parents := make(map[uint32]consensus.Ledger)
	for parent.Sequence() < 511 {
		next, err := ledger.NewOpen(parent, parent.CloseTime().Add(4*time.Second))
		require.NoError(t, err)
		require.NoError(t, next.Close(next.CloseTime(), 0))
		parent = next
		parents[parent.Sequence()+1] = WrapLedger(parent)
	}

	for _, tc := range []struct {
		name        string
		addedAt     uint32
		wantDisable bool
	}{
		{"initial roster", 257, true},
		{"next round", 258, true},
		{"age 513", 511, true},
		{"age 512", 512, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &graceRoundAdaptor{newTestAdaptorWithMasters(t), parents[257]}
			keys := [][33]byte{[33]byte(silent), makeRawMasterKey(2), makeRawMasterKey(3), makeRawMasterKey(4), a.identity.MasterKey}
			nodes := make([]consensus.NodeID, len(keys))
			for i, k := range keys {
				nodes[i] = consensus.CalcNodeID(k)
			}
			engine := rcl.NewEngine(a, rcl.DefaultConfig())
			if tc.addedAt > 257 {
				a.SetTrustedValidators(nodes[1:], keys[1:])
				require.NoError(t, engine.RestartRound(false))
			}
			a.parent = parents[tc.addedAt]
			a.SetTrustedValidators(nodes, keys)
			require.NoError(t, engine.RestartRound(false))

			scores := map[consensus.NodeID]uint32{nodes[1]: 256, nodes[2]: 256, nodes[3]: 256}
			for _, vote := range []struct{ seq, local uint32 }{{512, 230}, {512, 231}, {768, 256}, {1024, 256}} {
				scores[a.identity.NodeID] = vote.local
				blobs, err := a.negUNLVoter.DoVoting(vote.seq-1, [32]byte{}, keys, negativeunlvote.State{}, scores)
				if vote.local == 230 {
					require.ErrorIs(t, err, negativeunlvote.ErrLocalCountAtThreshold)
				} else {
					require.NoError(t, err)
				}
				set, err := newTxSet(blobs)
				require.NoError(t, err)
				if vote.seq == 1024 && tc.wantDisable {
					assert.Equal(t, disableAt1024, fmt.Sprintf("%X", set.ID()))
				} else {
					assert.Equal(t, consensus.TxSetID{}, set.ID(), "ledger %d, local score %d", vote.seq, vote.local)
				}
			}
		})
	}
}

func TestAdaptor_OnUNLChange_GracePeriodAndExpiry(t *testing.T) {
	a := newTestAdaptorWithMasters(t)
	require.NotNil(t, a.negUNLVoter, "fixture must construct a voter")
	voter := a.negUNLVoter
	myKey := a.identity.MasterKey

	stable1 := makeRawMasterKey(0xAA)
	stable2 := makeRawMasterKey(0xBB)
	fresh1 := makeRawMasterKey(0xCC)
	fresh2 := makeRawMasterKey(0xDD)
	unl := [][33]byte{myKey, stable1, stable2, fresh1, fresh2}

	fresh1NodeID := consensus.CalcNodeID(fresh1)
	fresh2NodeID := consensus.CalcNodeID(fresh2)

	scoreTable := map[consensus.NodeID]uint32{
		a.identity.NodeID:             protocol.FlagLedgerInterval,
		consensus.CalcNodeID(stable1): protocol.FlagLedgerInterval,
		consensus.CalcNodeID(stable2): protocol.FlagLedgerInterval,
		fresh1NodeID:                  0,
		fresh2NodeID:                  0,
	}

	const addedAtSeq uint32 = 256

	a.OnUNLChange(addedAtSeq, []consensus.NodeID{fresh1NodeID, fresh2NodeID})

	prevHash := [32]byte{0x42}
	blobs, err := voter.DoVoting(addedAtSeq, prevHash, unl, negativeunlvote.State{}, scoreTable)
	require.NoError(t, err)
	assert.Nil(t, blobs, "fresh validators within the grace window must not be ToDisable candidates")

	expiredPrevSeq := addedAtSeq + 2*protocol.FlagLedgerInterval
	blobs, err = voter.DoVoting(expiredPrevSeq, prevHash, unl, negativeunlvote.State{}, scoreTable)
	require.NoError(t, err)
	require.Len(t, blobs, 1, "after grace expiry, a bad-score new validator is eligible for a single ToDisable pseudo-tx")
}

func TestAdaptor_OnUNLChange_EmptyTrustedSetIsNoOp(t *testing.T) {
	a := newTestAdaptorWithMasters(t)
	require.NotNil(t, a.negUNLVoter)
	a.OnUNLChange(512, nil)
	a.OnUNLChange(512, []consensus.NodeID{})

	weak := makeRawMasterKey(0xEE)
	unl := [][33]byte{a.identity.MasterKey, makeRawMasterKey(0xAA), makeRawMasterKey(0xBB), weak}
	scores := map[consensus.NodeID]uint32{
		a.identity.NodeID:            protocol.FlagLedgerInterval,
		consensus.CalcNodeID(unl[1]): protocol.FlagLedgerInterval,
		consensus.CalcNodeID(unl[2]): protocol.FlagLedgerInterval,
		consensus.CalcNodeID(weak):   0,
	}
	blobs, err := a.negUNLVoter.DoVoting(512, [32]byte{0x42}, unl, negativeunlvote.State{}, scores)
	require.NoError(t, err)
	require.Len(t, blobs, 1)
}

// makeRawMasterKey builds a deterministic 33-byte master pubkey
// suitable for Voter inputs (the codec accepts any [33]byte blob; the
// first byte uses a valid secp256k1 prefix for readability).
func makeRawMasterKey(tag byte) [33]byte {
	var k [33]byte
	k[0] = 0x02
	for i := 1; i < 33; i++ {
		k[i] = tag
	}
	return k
}

// newTestAdaptorWithMasters builds an Adaptor with a master pubkey
// plumbed in (so negUNLVoter is non-nil), letting the negative-UNL
// path execute without the no-voter / no-master short-circuit.
func newTestAdaptorWithMasters(t *testing.T) *Adaptor {
	t.Helper()
	svc := newTestService(t)
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	return New(Config{
		LedgerService:       svc,
		Identity:            identity,
		Validators:          []consensus.NodeID{identity.NodeID},
		ValidatorMasterKeys: [][33]byte{identity.MasterKey},
	})
}

// make33Byte returns a deterministic 33-byte master pubkey filled
// with the supplied byte, suitable for SLE round-trip tests where
// only structural shape matters.
func make33Byte(b byte) [33]byte {
	var out [33]byte
	for i := range out {
		out[i] = b
	}
	return out
}

// notWrappedLedger is a minimal consensus.Ledger that is NOT a
// *LedgerWrapper — used to exercise the type-assertion guard in
// GenerateNegativeUNLPseudoTx.
type notWrappedLedger struct{}

func (notWrappedLedger) ID() consensus.LedgerID       { return consensus.LedgerID{} }
func (notWrappedLedger) Seq() uint32                  { return 0 }
func (notWrappedLedger) ParentID() consensus.LedgerID { return consensus.LedgerID{} }
func (notWrappedLedger) CloseTime() time.Time         { return time.Time{} }
func (notWrappedLedger) TxSetID() consensus.TxSetID   { return consensus.TxSetID{} }
func (notWrappedLedger) Bytes() []byte                { return nil }
