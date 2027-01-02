package adaptor

import (
	"crypto/ed25519"
	"encoding/hex"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type voteHistoryAdaptor struct {
	*Adaptor
	now       time.Time
	prev      consensus.Ledger
	finalized uint32
}

func (a *voteHistoryAdaptor) Now() time.Time { return a.now }

func (a *voteHistoryAdaptor) GetLastClosedLedger() (consensus.Ledger, error) {
	return a.prev, nil
}

func (a *voteHistoryAdaptor) OnLedgerFullyValidated(id consensus.LedgerID, seq uint32) {
	a.finalized = seq
	a.validationHistorian.GetTrustedFullValidations(id, seq)
	a.validationHistorian.GetTrustedFullValidations(a.prev.ParentID(), seq-1)
}

func TestCompletedLedgerVoteExpiry(t *testing.T) {
	svc := newTestService(t, nonStandaloneServiceConfig)
	parent := svc.GetClosedLedger()
	svc.SetValidatedLedgerAt(parent.Sequence(), parent.Hash(), parent.CloseTime())
	require.NotNil(t, svc.GetValidatedLedger())
	when := parent.CloseTime().Add(10 * time.Second)
	next, err := ledger.NewOpen(parent, when)
	require.NoError(t, err)
	require.NoError(t, next.Close(when, 0))

	for _, tc := range []struct {
		name      string
		candidate *ledger.Ledger
		delay     time.Duration
		completed bool
		wantVotes int
	}{
		{"below quorum", next, 20 * time.Second, true, 1},
		{"at time limit", next, 300*time.Second + 900*time.Millisecond, true, 1},
		{"too old", next, 301 * time.Second, true, 0},
		{"validated tip", parent, 20 * time.Second, true, 0},
		{"historical recheck", next, 20 * time.Second, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []consensus.NodeID{{2}, {3}, {4}}
			a := &voteHistoryAdaptor{
				Adaptor: New(Config{LedgerService: svc, Validators: nodes}),
				now:     parent.CloseTime(),
				prev:    WrapLedger(parent),
			}
			cfg := rcl.DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			engine := rcl.NewEngine(a, cfg)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			a.SetOperatingMode(consensus.OpModeDisconnected)
			tracker := a.validationHistorian.(*rcl.ValidationTracker)
			candidate := WrapLedger(tc.candidate)
			id, seq := candidate.ID(), candidate.Seq()
			require.True(t, tracker.Add(&consensus.Validation{
				NodeID: nodes[0], LedgerID: id, LedgerSeq: seq,
				SignTime: a.now, SeenTime: a.now, Full: true,
			}))
			a.now = a.now.Add(tc.delay)
			if tc.completed {
				a.readCompletedVotes(candidate, a.now)
			}
			_, result := a.recheckFullyValidated(seq, id)
			require.Equal(t, validationRecheckBelowQuorum, result)

			a.now = parent.CloseTime().Add(10 * time.Minute)
			engine.TimerEntry()
			require.Len(t, tracker.GetTrustedFullValidations(id, seq), tc.wantVotes)
			_, result = a.recheckFullyValidated(seq, id)
			require.Equal(t, validationRecheckBelowQuorum, result)
		})
	}
}

func TestNegativeUNLVoteHistory(t *testing.T) {
	zero := time.Unix(1_750_000_000, 0).UTC()
	at := func(seq uint32) time.Time { return zero.Add(time.Duration(int(seq)-1023) * 5 * time.Second) }
	chain := make(map[uint32]*ledger.Ledger)
	prev := newTestService(t).GetClosedLedger()
	for prev.Sequence() < 1279 {
		when := at(prev.Sequence() + 1)
		next, err := ledger.NewOpen(prev, when)
		require.NoError(t, err)
		require.NoError(t, next.Close(when, 0))
		prev = next
		if prev.Sequence() >= 767 {
			chain[prev.Sequence()] = prev
		}
	}

	identity, err := NewValidatorIdentity(testValidatorSeed)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, identity.Close()) })
	keys := make([][33]byte, 10)
	keys[0] = identity.MasterKey
	for i := 1; i < len(keys); i++ {
		seed := [32]byte{byte(i)}
		keys[i][0] = 0xed
		copy(keys[i][1:], ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey))
	}
	nodes := make([]consensus.NodeID, len(keys))
	for i, k := range keys {
		nodes[i] = consensus.CalcNodeID(k)
	}
	for _, tc := range []struct {
		name        string
		observe1024 bool
		partial     uint32
		local, peer uint32
		vote        bool
	}{
		{"observed flag ledger", true, 1, 123, 123, false},
		{"proposed flag ledger", false, 0, 256, 256, true},
		{"at threshold", false, 26, 230, 256, false},
		{"above threshold", false, 25, 231, 256, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &voteHistoryAdaptor{
				Adaptor: New(Config{Identity: identity, Validators: nodes, ValidatorMasterKeys: keys}),
				now:     zero.Add(-1308 * time.Second),
				prev:    WrapLedger(chain[767]),
			}
			require.False(t, a.IsStandalone())
			require.Equal(t, 8, a.GetQuorum())
			cfg := rcl.DefaultConfig()
			cfg.ManualTick, cfg.Clock = true, a.Now
			engine := rcl.NewEngine(a, cfg)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			tracker := a.validationHistorian.(*rcl.ValidationTracker)

			// Sweep at T+12+60k seconds. The last sweep is at T+1272.
			// The parent reads last touch 1156 at T+670 and 1157 at T+675.
			sweep := a.now.Add(time.Minute)
			for seq := uint32(767); seq <= 1279; seq++ {
				if sweep.Before(at(seq)) {
					a.now = sweep
					engine.TimerEntry()
					sweep = sweep.Add(time.Minute)
				}
				a.now, a.prev = at(seq), WrapLedger(chain[seq])
				for i, node := range nodes {
					if i == 9 && seq > 1023 {
						continue
					}
					require.True(t, tracker.Add(&consensus.Validation{
						NodeID: node, LedgerID: a.prev.ID(), LedgerSeq: seq,
						SignTime: a.now, SeenTime: a.now,
						Full: i != 0 || seq < 1024 || seq >= 1024+tc.partial,
					}))
				}
				require.Equal(t, seq, a.finalized)
				if seq == 767 || (seq == 1023 && !tc.observe1024) {
					a.now = a.now.Add(2 * time.Second)
					require.Empty(t, a.GenerateNegativeUNLPseudoTx(a.prev))
				}
			}
			a.now = a.now.Add(2 * time.Second)
			require.True(t, a.IsFeatureEnabledOnLedger(a.prev, "NegativeUNL"))
			blobs := a.GenerateNegativeUNLPseudoTx(a.prev)
			scores, ok := a.buildNegativeUNLScoreTable(chain[1279], tracker)
			require.True(t, ok)
			assert.Equal(t, tc.local, scores[nodes[0]])
			assert.EqualValues(t, 1, scores[nodes[9]])
			for _, node := range nodes[1:9] {
				assert.Equal(t, tc.peer, scores[node])
			}
			set, err := a.BuildTxSet(blobs)
			require.NoError(t, err)
			if !tc.vote {
				require.Empty(t, blobs)
				require.Zero(t, set.ID())
				return
			}
			require.Len(t, blobs, 1)
			id := set.ID()
			require.Equal(t, "b474f439f9e224c3dd2bf1d2fb31441e118df1f6c20519bc926487775bfbf55e", hex.EncodeToString(id[:]))
			tx := decodeTx(t, blobs[0])
			require.Equal(t, "UNLModify", tx["TransactionType"])
			require.EqualValues(t, 1280, asUint(tx["LedgerSequence"]))
			require.EqualValues(t, 1, asUint(tx["UNLModifyDisabling"]))
			require.Equal(t, hex.EncodeToString(keys[9][:]), stringFold(tx["UNLModifyValidator"]))
		})
	}
}
