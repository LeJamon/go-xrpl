package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type amendmentRoundAdaptor struct {
	*Adaptor
	clock *jtx.ManualClock
}

func (a *amendmentRoundAdaptor) Now() time.Time { return a.clock.Now() }

func TestAmendmentActivationRoundEligibility(t *testing.T) {
	all.RegisterAll()
	const smartHash = "2EDBC2261D4252A6F7A80BA31C56F3F59E2BA5B88F0E4F05B3642C3A2254E290"
	const batchHash = "D26D1F5A8A5425A46A3ACCAA5D053C91598973D54F176FF6ECACA85574FA7FDC"
	for _, tc := range []struct {
		name            string
		target          [32]byte
		hash            string
		immediate, loss bool
	}{
		{name: "unsupported before quorum", target: amendment.FeatureSmartEscrow, hash: smartHash},
		{name: "unsupported at quorum", target: amendment.FeatureSmartEscrow, hash: smartHash, immediate: true},
		{name: "supported before quorum", target: amendment.FeatureFixBatchV1_2, hash: batchHash},
		{name: "supported at quorum", target: amendment.FeatureFixBatchV1_2, hash: batchHash, immediate: true},
		{name: "majority loss", target: amendment.FeatureFixBatchV1_2, loss: true,
			hash: "791EF6EFD6D08169B28CA9E63D050410BA06967DBABC0DCCCD202F084EDEC52E"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := genesis.DefaultConfig()
			cfg.Amendments = [][32]byte{amendment.FeatureXRPFees}
			if !tc.loss {
				cfg.Amendments = append(cfg.Amendments, amendment.FeatureFixPreviousTxnID)
			}
			table := amendment.NewTable()
			table.UpVote(tc.target)
			svc, err := service.New(service.Config{GenesisConfig: cfg, Table: table})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			local, err := NewValidatorIdentity(testValidatorSeed)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, local.Close()) })
			peer, err := NewValidatorIdentity("shUwVw52ofnCUX5m7kPTKzJdr4HEH")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, peer.Close()) })
			net := &fakeNetwork{}
			a := New(Config{LedgerService: svc, Table: table, Identity: local, Validators: []consensus.NodeID{peer.NodeID}, Sender: net})
			a.SetOperatingMode(consensus.OpModeFull)
			parent := amendmentFlagParent(t, svc, cfg, a, peer, tc.target)
			require.False(t, a.IsAmendmentBlocked())
			require.False(t, table.IsEnabled(tc.target))
			require.Equal(t, uint32(512), svc.GetValidatedLedgerIndex())
			clock := jtx.NewManualClock()
			clock.Set(parent.CloseTime())
			config := rcl.DefaultConfig()
			config.ManualTick = true
			config.Clock = clock.Now
			engine := rcl.NewEngine(&amendmentRoundAdaptor{a, clock}, config)
			require.NoError(t, engine.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, engine.Stop()) })
			round := consensus.RoundID{Seq: 513, ParentHash: parent.Hash()}
			require.NoError(t, engine.StartRound(round, true))
			require.Equal(t, consensus.ModeProposing, engine.Mode())
			require.True(t, engine.IsValidating())
			vote := &consensus.Validation{LedgerID: parent.ParentHash(), LedgerSeq: 511,
				SignTime: parent.ParentCloseTime(), SeenTime: clock.Now(), Full: true}
			if !tc.loss {
				vote.Amendments = [][32]byte{tc.target}
			}
			require.NoError(t, peer.SignValidation(vote))
			require.NoError(t, engine.OnValidation(vote, 1))
			blobs := a.GenerateFlagLedgerPseudoTxs(WrapLedger(parent), []*consensus.Validation{vote})
			require.Len(t, blobs, 1)
			set, err := a.BuildTxSet(blobs)
			require.NoError(t, err)
			clock.Advance(10 * time.Second)
			if tc.target == amendment.FeatureSmartEscrow && !tc.immediate {
				var candidateHash string
				_, err := svc.AcceptConsensusResultWithPublicationGuard(t.Context(), parent, blobs, nil, clock.Now(), true, 0,
					func(candidate *ledger.Ledger) (func(), error) {
						candidateHash = protocol.Hash256Hex(candidate.Hash())
						return nil, service.ErrConsensusPublicationStale
					})
				require.ErrorIs(t, err, service.ErrConsensusPublicationStale)
				require.Equal(t, tc.hash, candidateHash)
				require.False(t, table.FeatureSnapshot().IsEnabled(tc.target))
				require.Equal(t, parent.Hash(), svc.GetClosedLedger().Hash())
				require.False(t, table.IsEnabled(tc.target))
				require.False(t, a.IsAmendmentBlocked())
			}
			proposal := &consensus.Proposal{Round: round, PreviousLedger: round.ParentHash, TxSet: set.ID(),
				CloseTime: clock.Now(), Timestamp: clock.Now()}
			require.NoError(t, peer.SignProposal(proposal))
			require.NoError(t, engine.OnProposal(proposal, 1))
			engine.TimerEntry()
			require.Equal(t, consensus.PhaseEstablish, engine.Phase())
			require.Equal(t, 1, net.count("BroadcastProposal"))
			wantHash, err := protocol.Hash256FromHex(tc.hash)
			require.NoError(t, err)
			quorum := &consensus.Validation{LedgerSeq: 513, LedgerID: wantHash, SignTime: clock.Now(), SeenTime: clock.Now(), Full: true}
			require.NoError(t, peer.SignValidation(quorum))
			if tc.immediate {
				a.SetValidationHistorian(&recheckingHistorian{stubHistorian: &stubHistorian{}, validations: []*consensus.Validation{quorum}, quorum: 1, accepted: true})
			}
			clock.Advance(4 * time.Second)
			engine.TimerEntry()
			require.Eventually(t, func() bool {
				return engine.Phase() == consensus.PhaseOpen && net.count("BroadcastValidation") == 1
			}, progressTimeout, time.Millisecond)
			closed := svc.GetClosedLedger()
			require.Equal(t, wantHash, closed.Hash())
			require.Equal(t, !tc.loss, closed.Rules().Enabled(tc.target))
			require.Equal(t, tc.immediate, closed.IsValidated())
			require.Equal(t, !tc.loss, table.FeatureSnapshot().IsEnabled(tc.target))
			require.Equal(t, tc.immediate && !tc.loss, table.IsEnabled(tc.target))
			require.Equal(t, !tc.immediate, table.NeedValidatedLedger(513))
			validation := broadcastValidations(net)[0]
			require.NoError(t, a.VerifyValidation(validation))
			require.Equal(t, consensus.LedgerID(wantHash), validation.LedgerID)
			require.True(t, validation.Full)

			blocked := tc.target == amendment.FeatureSmartEscrow
			checkRound := func() {
				t.Helper()
				next, ok := engine.CurrentRound()
				require.True(t, ok)
				require.Equal(t, consensus.RoundID{Seq: 514, ParentHash: wantHash}, next)
				require.Equal(t, blocked, a.IsAmendmentBlocked())
				require.Equal(t, !blocked, engine.IsValidating())
				require.Equal(t, !blocked, engine.Mode() == consensus.ModeProposing)
				before := net.count("BroadcastProposal")
				clock.Advance(22 * time.Second)
				engine.TimerEntry()
				calls := net.calls("BroadcastProposal")[before:]
				if blocked {
					require.Empty(t, calls)
				} else {
					require.Len(t, calls, 1)
					p := calls[0].value.(*consensus.Proposal)
					require.Equal(t, next, p.Round)
					require.Equal(t, consensus.LedgerID(next.ParentHash), p.PreviousLedger)
					require.NoError(t, a.VerifyProposal(p))
				}
				require.Equal(t, 1, net.count("BroadcastValidation"))
			}
			if !tc.immediate {
				require.False(t, svc.TransactionRules().Enabled(tc.target))
				require.Equal(t, uint32(512), svc.GetValidatedLedgerIndex())
				checkRound()
				require.NoError(t, engine.OnValidation(quorum, 1))
				require.False(t, svc.TransactionRules().Enabled(tc.target))
				require.NoError(t, engine.StartRound(consensus.RoundID{Seq: 514, ParentHash: wantHash}, true))
			}
			require.Equal(t, uint32(513), svc.GetValidatedLedgerIndex())
			require.False(t, table.NeedValidatedLedger(513))
			require.Equal(t, wantHash, svc.GetValidatedLedger().Hash())
			require.Equal(t, !tc.loss, svc.GetValidatedLedger().Rules().Enabled(tc.target))
			require.Equal(t, !tc.loss, table.IsEnabled(tc.target))
			require.Equal(t, !tc.loss, table.FeatureSnapshot().IsEnabled(tc.target))
			checkRound()
		})
	}
}

func amendmentFlagParent(t *testing.T, svc *service.Service, cfg genesis.Config, a *Adaptor, peer *ValidatorIdentity, target [32]byte) *ledger.Ledger {
	t.Helper()
	g, err := genesis.Create(cfg)
	require.NoError(t, err)
	tip, err := ledger.FromGenesis(g.Header, g.StateMap, g.TxMap, drops.DefaultFees())
	require.NoError(t, err)
	// Reach the two-week activation threshold exactly at voting ledger 511.
	for seq := uint32(2); seq <= 512; seq++ {
		at := protocol.FromRippleTime(850000000 - 14*86400 + seq*10 - 2560)
		if seq >= 511 {
			at = protocol.FromRippleTime(850000000 + (seq-511)*10)
		}
		if seq == 257 {
			vote := &consensus.Validation{LedgerSeq: 255, LedgerID: tip.ParentHash(), Full: true,
				SignTime: tip.ParentCloseTime(), Amendments: [][32]byte{target}}
			require.NoError(t, peer.SignValidation(vote))
			blobs := a.GenerateFlagLedgerPseudoTxs(WrapLedger(tip), []*consensus.Validation{vote})
			require.Len(t, blobs, 1)
			_, err = svc.AcceptConsensusResult(t.Context(), tip, blobs, nil, at, true)
			require.NoError(t, err)
			tip = svc.GetClosedLedger()
			require.False(t, a.IsAmendmentBlocked())
			svc.SetValidatedLedgerAt(seq, tip.Hash(), at)
			continue
		}
		tip, err = ledger.NewOpen(tip, at)
		require.NoError(t, err)
		require.NoError(t, tip.Close(at, 0))
		if seq == 256 || seq == 512 {
			require.NoError(t, svc.SwitchToPreferredLedger(tip))
			svc.SetValidatedLedgerAt(seq, tip.Hash(), at)
		}
	}
	return tip
}
