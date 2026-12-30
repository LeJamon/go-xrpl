package adaptor

import (
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/amendmentvote"
	"github.com/LeJamon/go-xrpl/internal/consensus/feevote"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestAdaptorWithConfig is newTestAdaptor with FeeVote and
// AmendmentVote config knobs exposed.
func newTestAdaptorWithConfig(t *testing.T, fee FeeVoteStance, amendmentVote []string) *Adaptor {
	t.Helper()
	svc := newTestService(t)
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	return New(Config{
		LedgerService: svc,
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
		FeeVote:       fee,
		AmendmentVote: amendmentVote,
	})
}

// TestGenerateFlagLedgerPseudoTxs_BelowQuorumNoBlobs pins the
// quorum gate at RCLConsensus.cpp:361: with the trusted set
// non-empty (quorum >= 1) and zero validations passed in, the
// producer falls through to nil before any fee or amendment work.
func TestGenerateFlagLedgerPseudoTxs_BelowQuorumNoBlobs(t *testing.T) {
	a := newTestAdaptor(t)
	prev := a.ledgerService.GetClosedLedger()
	require.NotNil(t, prev)
	wrapped := WrapLedger(prev)

	require.Equal(t, 1, a.GetQuorum(), "single-validator UNL must yield quorum=1")

	blobs := a.GenerateFlagLedgerPseudoTxs(wrapped, nil)
	assert.Nil(t, blobs,
		"len(filtered)=0 < quorum=1 → no pseudo-txs (RCLConsensus.cpp:361)")
}

// TestGenerateFlagLedgerPseudoTxs_FeeVoteSeedsSetFee pins the
// fee-vote wiring: with a configured FeeVote target that differs
// from the parent ledger's FeeSettings, the constructor seed for
// target wins and a SetFee pseudo-tx is emitted.
//
// Genesis FeeSettings carries the standalone defaults; a target
// 10× the base fee is well outside that, so the algorithm picks
// target. We pass a self-validation of the parent so the post-
// quorum-gate code runs (RCLConsensus.cpp:361 requires
// validations.size() >= quorum, which is 1 in this single-validator
// fixture).
func TestGenerateFlagLedgerPseudoTxs_FeeVoteSeedsSetFee(t *testing.T) {
	a := newTestAdaptorWithConfig(t, FeeVoteStance{
		BaseFee:          100, // genesis is 10
		ReserveBase:      50_000_000,
		ReserveIncrement: 5_000_000,
	}, nil)
	prev := a.ledgerService.GetClosedLedger()
	require.NotNil(t, prev)
	wrapped := WrapLedger(prev)

	// Self-validation that votes for the target fees. Both legacy
	// and post-XRPFees field sets are populated so the test is
	// agnostic to whichever wire format the parent ledger's
	// amendment state selects.
	val := &consensus.Validation{
		LedgerID:              wrapped.ParentID(),
		LedgerSeq:             wrapped.Seq() - 1,
		NodeID:                a.identity.NodeID,
		SignTime:              time.Now(),
		Full:                  true,
		BaseFee:               100,
		ReserveBase:           50_000_000,
		ReserveIncrement:      5_000_000,
		BaseFeeDrops:          100,
		ReserveBaseDrops:      50_000_000,
		ReserveIncrementDrops: 5_000_000,
	}

	blobs := a.GenerateFlagLedgerPseudoTxs(wrapped, []*consensus.Validation{val})
	require.Len(t, blobs, 1, "fee target differs from current → one SetFee blob")

	stx := decodeTx(t, blobs[0])
	assert.Equal(t, "SetFee", stx["TransactionType"],
		"emitted blob must be a SetFee pseudo-tx")
	assert.EqualValues(t, prev.Sequence()+1, asUint(stx["LedgerSequence"]),
		"LedgerSequence carries upcoming seq = parent + 1")
}

func TestGenerateFlagLedgerPseudoTxs_ExcludesPartialAndWrongSequence(t *testing.T) {
	a := newTestAdaptorWithConfig(t, FeeVoteStance{BaseFee: 100}, nil)
	prev := a.ledgerService.GetClosedLedger()
	require.NotNil(t, prev)
	wrapped := WrapLedger(prev)
	parentSeq := wrapped.Seq() - 1
	parentID := wrapped.ParentID()
	vote := func(node consensus.NodeID, seq uint32, full bool) *consensus.Validation {
		return &consensus.Validation{
			LedgerID: parentID, LedgerSeq: seq, NodeID: node, SignTime: time.Now(), Full: full,
			BaseFee: 100, ReserveBase: 50_000_000, ReserveIncrement: 5_000_000,
			BaseFeeDrops: 100, ReserveBaseDrops: 50_000_000, ReserveIncrementDrops: 5_000_000,
		}
	}

	vals := []*consensus.Validation{
		vote(a.identity.NodeID, parentSeq, false),
		vote(a.identity.NodeID, parentSeq+1, true),
		vote(consensus.NodeID{3}, parentSeq, true),
	}
	if blobs := a.GenerateFlagLedgerPseudoTxs(wrapped, vals); len(blobs) != 0 {
		t.Fatalf("partial/wrong-sequence validations influenced flag-ledger votes: %d blobs", len(blobs))
	}
}

func TestExtractFeeVote_NonNativeAndAbsentUseCurrent(t *testing.T) {
	absent, err := parseSTValidation(serializeSTValidation(buildTestValidation()))
	require.NoError(t, err)
	nonNative := parseValidationWithBaseFeeDropsIOU(t)

	current := feevote.Stance{BaseFee: 10}
	target := feevote.Stance{BaseFee: 20}
	for _, test := range []struct {
		name       string
		validation *consensus.Validation
		wantHas    bool
	}{
		{name: "absent", validation: absent},
		{name: "non-native", validation: nonNative, wantHas: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.wantHas, test.validation.HasBaseFeeDrops())
			vote := extractFeeVote(test.validation, true)
			assert.Nil(t, vote.BaseFee)

			blob, err := feevote.DoVoting(256, current, target, []feevote.Vote{vote}, true)
			require.NoError(t, err)
			assert.Nil(t, blob)
		})
	}
}

func TestFeeVote_ModernNegativeWireRoundTrip(t *testing.T) {
	validation := buildTestValidation()
	validation.SetBaseFeeDrops(-15)

	parsed, err := parseSTValidation(serializeSTValidation(validation))
	require.NoError(t, err)
	vote := extractFeeVote(parsed, true)
	require.NotNil(t, vote.BaseFee)
	assert.Equal(t, drops.XRPAmount(-15), *vote.BaseFee)

	blob, err := feevote.DoVoting(
		256,
		feevote.Stance{BaseFee: 10},
		feevote.Stance{BaseFee: 20},
		[]feevote.Vote{vote},
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, blob)
	assert.Equal(t, "20", decodeTx(t, blob)["BaseFeeDrops"])
}

func TestFeeVote_ExplicitZeroSurvivesVotingPipeline(t *testing.T) {
	tests := []struct {
		name      string
		modern    bool
		set       func(*consensus.Validation)
		target    func(*feevote.Stance)
		extracted func(feevote.Vote) *drops.XRPAmount
	}{
		{
			name:      "legacy base fee",
			set:       func(v *consensus.Validation) { v.SetBaseFee(0) },
			target:    func(s *feevote.Stance) { s.BaseFee = 20 },
			extracted: func(v feevote.Vote) *drops.XRPAmount { return v.BaseFee },
		},
		{
			name:      "legacy reserve base",
			set:       func(v *consensus.Validation) { v.SetReserveBase(0) },
			target:    func(s *feevote.Stance) { s.ReserveBase = 20 },
			extracted: func(v feevote.Vote) *drops.XRPAmount { return v.ReserveBase },
		},
		{
			name:      "legacy reserve increment",
			set:       func(v *consensus.Validation) { v.SetReserveIncrement(0) },
			target:    func(s *feevote.Stance) { s.ReserveIncrement = 20 },
			extracted: func(v feevote.Vote) *drops.XRPAmount { return v.ReserveIncrement },
		},
		{
			name:      "modern base fee",
			modern:    true,
			set:       func(v *consensus.Validation) { v.SetBaseFeeDrops(0) },
			target:    func(s *feevote.Stance) { s.BaseFee = 20 },
			extracted: func(v feevote.Vote) *drops.XRPAmount { return v.BaseFee },
		},
		{
			name:      "modern reserve base",
			modern:    true,
			set:       func(v *consensus.Validation) { v.SetReserveBaseDrops(0) },
			target:    func(s *feevote.Stance) { s.ReserveBase = 20 },
			extracted: func(v feevote.Vote) *drops.XRPAmount { return v.ReserveBase },
		},
		{
			name:      "modern reserve increment",
			modern:    true,
			set:       func(v *consensus.Validation) { v.SetReserveIncrementDrops(0) },
			target:    func(s *feevote.Stance) { s.ReserveIncrement = 20 },
			extracted: func(v feevote.Vote) *drops.XRPAmount { return v.ReserveIncrement },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			validation := buildTestValidation()
			test.set(validation)
			parsed, err := parseSTValidation(serializeSTValidation(validation))
			require.NoError(t, err)

			vote := extractFeeVote(parsed, test.modern)
			value := test.extracted(vote)
			require.NotNil(t, value)
			assert.Zero(t, *value)

			current := feevote.Stance{BaseFee: 10, ReserveBase: 10, ReserveIncrement: 10}
			target := current
			test.target(&target)

			blob, err := feevote.DoVoting(256, current, target, []feevote.Vote{vote}, test.modern)
			require.NoError(t, err)
			require.NotNil(t, blob)
			assert.Equal(t, "SetFee", decodeTx(t, blob)["TransactionType"])

			absent, err := parseSTValidation(serializeSTValidation(buildTestValidation()))
			require.NoError(t, err)
			blob, err = feevote.DoVoting(
				256,
				current,
				target,
				[]feevote.Vote{extractFeeVote(absent, test.modern)},
				test.modern,
			)
			require.NoError(t, err)
			assert.Nil(t, blob)
		})
	}
}

// Validations signed by validators on the negative UNL are dropped before the
// quorum count and vote tally; an empty negative UNL passes input through.
func TestExcludeNegativeUNL(t *testing.T) {
	good, banned, keep := consensus.NodeID{0x01}, consensus.NodeID{0x02}, consensus.NodeID{0x03}
	tests := []struct {
		name   string
		signed []consensus.NodeID
		negUNL []consensus.NodeID
		want   []consensus.NodeID
	}{
		{name: "drops banned validators", signed: []consensus.NodeID{good, banned, keep}, negUNL: []consensus.NodeID{banned}, want: []consensus.NodeID{good, keep}},
		{name: "empty negative UNL passes through", signed: []consensus.NodeID{good}, want: []consensus.NodeID{good}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vals := make([]*consensus.Validation, len(tc.signed))
			for i, id := range tc.signed {
				vals[i] = &consensus.Validation{NodeID: id}
			}
			var got []consensus.NodeID
			for _, v := range excludeNegativeUNL(vals, tc.negUNL) {
				got = append(got, v.NodeID)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestGenerateFlagLedgerPseudoTxs_AmendmentVoteSeedsGotMajority
// pins the amendment-vote wiring: with a configured AmendmentVote
// stance and one trusted validator (ourselves) voting for it, the
// algorithm emits an EnableAmendment with tfGotMajority.
//
// Genesis enables every SupportedYes/VoteDefaultYes amendment in
// the registry, so any real amendment name is already in the
// Enabled set and the producer correctly skips it. To exercise
// the not-yet-enabled branch we synthesize a pretend amendment
// hash that the ledger has never seen and inject it into the
// local stance directly.
func TestGenerateFlagLedgerPseudoTxs_AmendmentVoteSeedsGotMajority(t *testing.T) {
	a := newTestAdaptorWithConfig(t, FeeVoteStance{}, nil)

	prev := a.ledgerService.GetClosedLedger()
	require.NotNil(t, prev)
	wrapped := WrapLedger(prev)

	enabled, majorities, ok := a.readAmendmentsSLE(prev)
	require.True(t, ok)
	var target [32]byte
	found := false
	for _, f := range amendment.SupportedFeatures() {
		if enabled[f.ID] {
			continue
		}
		if _, inMaj := majorities[f.ID]; inMaj {
			continue
		}
		target = f.ID
		found = true
		break
	}
	require.True(t, found, "need a supported amendment not yet enabled on the test ledger")
	a.amendmentStances = map[[32]byte]amendmentvote.Stance{target: amendmentvote.VoteUp}

	val := &consensus.Validation{
		LedgerID:   wrapped.ParentID(),
		LedgerSeq:  wrapped.Seq() - 1,
		NodeID:     a.identity.NodeID,
		SignTime:   time.Now(),
		Full:       true,
		Amendments: [][32]byte{target},
	}

	blobs := a.GenerateFlagLedgerPseudoTxs(wrapped, []*consensus.Validation{val})

	var gotMajority bool
	for _, blob := range blobs {
		stx := decodeTx(t, blob)
		if stx["TransactionType"] != "EnableAmendment" {
			continue
		}
		if stringFold(stx["Amendment"]) != hex.EncodeToString(target[:]) {
			continue
		}
		if asUint(stx["Flags"]) == 0x00010000 {
			gotMajority = true
			break
		}
	}
	assert.True(t, gotMajority,
		"expected EnableAmendment(known target, GotMajority) when our single trusted validator votes for it")
}

func TestGenerateFlagLedgerPseudoTxs_UnsupportedAmendmentWithoutStance(t *testing.T) {
	const day = 24 * time.Hour
	all := amendment.AllFeatures()
	i := slices.IndexFunc(all, func(f *amendment.Feature) bool {
		return f.Supported != amendment.SupportedYes && f.Vote != amendment.VoteObsolete
	})
	require.GreaterOrEqual(t, i, 0)
	targets := []struct {
		name string
		id   [32]byte
	}{
		{name: "registered", id: all[i].ID},
		{name: "unknown", id: [32]byte{0xAB, 0xCD}},
	}

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			t.Run("majority lost", func(t *testing.T) {
				blobs := runAmendmentVoteScenario(t, nil, target.id, day, false)
				require.Equal(t, []uint32{amendmentvote.TfLostMajority}, amendmentVoteFlags(t, blobs, target.id))
			})
			t.Run("majority reached", func(t *testing.T) {
				blobs := runAmendmentVoteScenario(t, nil, target.id, 0, true)
				assert.Empty(t, amendmentVoteFlags(t, blobs, target.id))
			})
			t.Run("majority held past timeout", func(t *testing.T) {
				blobs := runAmendmentVoteScenario(t, nil, target.id, 15*day, true)
				assert.Empty(t, amendmentVoteFlags(t, blobs, target.id))
			})
		})
	}
}

func TestGenerateFlagLedgerPseudoTxs_ExplicitUpvoteSupportsUnsupportedAmendments(t *testing.T) {
	const day = 24 * time.Hour
	all := amendment.AllFeatures()
	i := slices.IndexFunc(all, func(f *amendment.Feature) bool {
		return f.Supported != amendment.SupportedYes && f.Vote != amendment.VoteObsolete
	})
	require.GreaterOrEqual(t, i, 0)
	targets := []struct {
		name string
		id   [32]byte
	}{
		{name: "registered", id: all[i].ID},
		{name: "unknown", id: [32]byte{0xAB, 0xCD}},
	}

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			newTable := func() *amendment.Table {
				table := amendment.NewTable()
				table.UpVote(target.id)
				return table
			}
			t.Run("got majority", func(t *testing.T) {
				blobs := runAmendmentVoteScenario(t, newTable(), target.id, 0, true)
				require.Equal(t, []uint32{amendmentvote.TfGotMajority}, amendmentVoteFlags(t, blobs, target.id))
			})
			t.Run("lost majority", func(t *testing.T) {
				blobs := runAmendmentVoteScenario(t, newTable(), target.id, day, false)
				require.Equal(t, []uint32{amendmentvote.TfLostMajority}, amendmentVoteFlags(t, blobs, target.id))
			})
			t.Run("enable", func(t *testing.T) {
				blobs := runAmendmentVoteScenario(t, newTable(), target.id, 15*day, true)
				flags := amendmentVoteFlags(t, blobs, target.id)
				require.Equal(t, []uint32{0}, flags)
				for _, blob := range blobs {
					stx := decodeTx(t, blob)
					if stx["TransactionType"] == "EnableAmendment" && stringFold(stx["Amendment"]) == hex.EncodeToString(target.id[:]) {
						assert.NotContains(t, stx, "Flags", "enable pseudo-tx must omit zero Flags")
					}
				}
			})
		})
	}
}

func runAmendmentVoteScenario(t *testing.T, table *amendment.Table, target [32]byte, majorityAge time.Duration, validatorVoted bool) [][]byte {
	t.Helper()
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	a := New(Config{
		LedgerService: newTestService(t),
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
		Table:         table,
	})
	closed := ledgerWithMajority(t, a.ledgerService.GetClosedLedger(), target, majorityAge)
	require.NoError(t, a.ledgerService.SwitchToPreferredLedger(closed))
	prev := WrapLedger(closed)
	val := &consensus.Validation{
		LedgerID:  prev.ParentID(),
		LedgerSeq: prev.Seq() - 1,
		NodeID:    identity.NodeID,
		SignTime:  time.Now(),
		Full:      true,
	}
	if validatorVoted {
		val.Amendments = [][32]byte{target}
	}
	return a.GenerateFlagLedgerPseudoTxs(prev, []*consensus.Validation{val})
}

func amendmentVoteFlags(t *testing.T, blobs [][]byte, target [32]byte) []uint32 {
	t.Helper()
	var flags []uint32
	for _, blob := range blobs {
		stx := decodeTx(t, blob)
		if stx["TransactionType"] == "EnableAmendment" && stringFold(stx["Amendment"]) == hex.EncodeToString(target[:]) {
			flags = append(flags, uint32(asUint(stx["Flags"])))
		}
	}
	return flags
}

func ledgerWithMajority(t *testing.T, genesis *ledger.Ledger, target [32]byte, age time.Duration) *ledger.Ledger {
	t.Helper()
	parentClose := genesis.CloseTime().Add(30 * 24 * time.Hour)
	parent, err := ledger.NewOpen(genesis, parentClose)
	require.NoError(t, err)
	require.NoError(t, parent.Close(parentClose, 0))
	next, err := ledger.NewOpen(parent, parentClose.Add(10*time.Second))
	require.NoError(t, err)
	if age > 0 {
		data, err := pseudo.SerializeAmendmentsSLE(&pseudo.AmendmentsSLE{Majorities: []pseudo.MajorityEntry{{
			Amendment: target,
			CloseTime: protocol.ToRippleTime(parentClose.Add(-age)),
		}}})
		require.NoError(t, err)
		require.NoError(t, next.Insert(keylet.Amendments(), data))
	}
	require.NoError(t, next.Close(parentClose.Add(10*time.Second), 0))
	return next
}

// TestAmendmentStances_SeededFromRegistry verifies the constructor
// walks amendment.AllFeatures() and seeds the stance map from each
// feature's registered VoteBehavior, mirroring rippled's
// Table.cpp:556-580 — DefaultYes amendments default to
// VoteUp, Obsolete amendments default to VoteObsolete, DefaultNo
// amendments are absent from the map (lookup returns VoteAbstain).
// Without this, an unconfigured Go validator silently abstains on
// every amendment a rippled validator would auto-upvote.
func TestAmendmentStances_SeededFromRegistry(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	a := New(Config{
		LedgerService: newTestService(t),
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
	})

	upvoted, obsolete, defaultNoSeen := 0, 0, 0
	for _, f := range amendment.AllFeatures() {
		stance, present := a.amendmentStances[f.ID]
		switch {
		case f.Vote == amendment.VoteObsolete:
			require.True(t, present, "obsolete amendment %q must seed VoteObsolete", f.Name)
			assert.Equal(t, amendmentvote.VoteObsolete, stance,
				"obsolete amendment %q must be VoteObsolete", f.Name)
			obsolete++
		case f.Supported == amendment.SupportedYes && f.Vote == amendment.VoteDefaultYes && !f.Retired:
			require.True(t, present, "default-yes amendment %q must seed VoteUp", f.Name)
			assert.Equal(t, amendmentvote.VoteUp, stance,
				"default-yes supported non-retired amendment %q must be VoteUp", f.Name)
			upvoted++
		case f.Vote == amendment.VoteDefaultNo:
			assert.False(t, present,
				"default-no amendment %q must NOT be in stances (lookup returns VoteAbstain)", f.Name)
			defaultNoSeen++
		}
	}
	assert.Greater(t, upvoted, 0, "registry must contain at least one default-yes amendment")
	assert.Greater(t, obsolete, 0, "registry must contain at least one obsolete amendment")
	assert.Greater(t, defaultNoSeen, 0, "registry must contain at least one default-no amendment")
}

// TestAmendmentStances_ConfigOverridesUpvote verifies an operator
// can promote a default-no amendment to VoteUp via
// Config.AmendmentVote — the same role rippled's [amendments]
// stanza plays at Table.cpp:584-598.
func TestAmendmentStances_ConfigOverridesUpvote(t *testing.T) {
	// Pick a default-no, supported, non-retired feature from the
	// registry. fixDirectoryLimit fits this profile in the current
	// registry; if that ever flips we'll fail loudly here rather
	// than silently testing the wrong branch.
	target := amendment.FeatureByName("fixDirectoryLimit")
	require.NotNil(t, target)
	require.Equal(t, amendment.VoteDefaultNo, target.Vote,
		"test premise: target must be VoteDefaultNo (registry changed?)")

	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	a := New(Config{
		LedgerService: newTestService(t),
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
		AmendmentVote: []string{target.Name},
	})

	stance, present := a.amendmentStances[target.ID]
	require.True(t, present, "operator-listed amendment must enter stances")
	assert.Equal(t, amendmentvote.VoteUp, stance,
		"Config.AmendmentVote must override default-no to VoteUp")
}

func TestAmendmentStances_ConfigCanUpvoteRegisteredUnsupported(t *testing.T) {
	all := amendment.AllFeatures()
	i := slices.IndexFunc(all, func(f *amendment.Feature) bool {
		return f.Supported != amendment.SupportedYes && f.Vote != amendment.VoteObsolete
	})
	require.GreaterOrEqual(t, i, 0)
	target := all[i]

	a := newTestAdaptorWithConfig(t, FeeVoteStance{}, []string{target.Name})
	stance, present := a.amendmentStances[target.ID]
	require.True(t, present, "operator-listed unsupported amendment must enter stances")
	assert.Equal(t, amendmentvote.VoteUp, stance)
	assert.NotContains(t, a.GetAmendmentVote(nil), target.ID,
		"unsupported amendment must not be announced in validations")
}

func TestGetAmendmentVote_FiltersUnknownAndObsoleteEntries(t *testing.T) {
	all := amendment.AllFeatures()
	unsupportedIndex := slices.IndexFunc(all, func(f *amendment.Feature) bool {
		return f.Supported != amendment.SupportedYes && f.Vote != amendment.VoteObsolete
	})
	obsoleteIndex := slices.IndexFunc(all, func(f *amendment.Feature) bool {
		return f.Vote == amendment.VoteObsolete
	})
	vetoedIndex := slices.IndexFunc(all, func(f *amendment.Feature) bool {
		return f.Supported == amendment.SupportedYes && f.Vote == amendment.VoteDefaultYes && !f.Retired
	})
	require.GreaterOrEqual(t, unsupportedIndex, 0)
	require.GreaterOrEqual(t, obsoleteIndex, 0)
	require.GreaterOrEqual(t, vetoedIndex, 0)
	unknown := [32]byte{0xAB, 0xCD}
	table := amendment.NewTable()
	table.UpVote(all[unsupportedIndex].ID)
	table.UpVote(unknown)
	table.UpVote(all[obsoleteIndex].ID)
	table.Veto(all[vetoedIndex].ID)

	a := New(Config{Table: table})
	votes := a.GetAmendmentVote(nil)
	assert.NotContains(t, votes, all[unsupportedIndex].ID)
	assert.NotContains(t, votes, unknown)
	assert.NotContains(t, votes, all[obsoleteIndex].ID)
	assert.NotContains(t, votes, all[vetoedIndex].ID)
}

func TestGetAmendmentVote_NoVoteOmitsAmendmentsField(t *testing.T) {
	table := amendment.NewTable()
	for _, feature := range amendment.AllFeatures() {
		table.Veto(feature.ID)
	}
	a := New(Config{Table: table})
	require.NotEmpty(t, a.currentAmendmentStances())

	validation := buildTestValidation()
	validation.Amendments = a.GetAmendmentVote(nil)
	parsed, err := parseSTValidation(serializeSTValidation(validation))
	require.NoError(t, err)
	assert.Nil(t, parsed.Amendments)
}

// TestAmendmentStances_ConfigCannotOverrideObsolete pins rippled's
// Table.cpp:728-733 contract: persistVote refuses to flip
// an obsolete amendment's vote. Listing such an amendment in
// Config.AmendmentVote must NOT promote it to VoteUp.
func TestAmendmentStances_ConfigCannotOverrideObsolete(t *testing.T) {
	target := amendment.FeatureByName("MultiSign")
	require.NotNil(t, target)
	require.Equal(t, amendment.VoteObsolete, target.Vote,
		"test premise: target must be VoteObsolete (registry changed?)")

	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	a := New(Config{
		LedgerService: newTestService(t),
		Identity:      identity,
		Validators:    []consensus.NodeID{identity.NodeID},
		AmendmentVote: []string{target.Name},
	})

	stance, present := a.amendmentStances[target.ID]
	require.True(t, present, "obsolete amendment seeded by registry walk")
	assert.Equal(t, amendmentvote.VoteObsolete, stance,
		"Config.AmendmentVote must NOT promote obsolete amendments to VoteUp")
}

// TestFeeVote_ConfigDefaultsToRippledFeeSetup pins Item 1: adaptor.New()
// seeds each unset FeeVote field from rippled's FeeSetup defaults
// (Config.h:65-78), so an unconfigured validator votes toward those
// defaults rather than no-change, while explicit fields are kept.
func TestFeeVote_ConfigDefaultsToRippledFeeSetup(t *testing.T) {
	tests := []struct {
		name        string
		config      FeeVoteStance
		wantBaseFee uint64
	}{
		{name: "empty config uses reference_fee", wantBaseFee: 10},
		{name: "explicit base fee is kept", config: FeeVoteStance{BaseFee: 25}, wantBaseFee: 25},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAdaptorWithConfig(t, tc.config, nil)
			assert.EqualValues(t, tc.wantBaseFee, a.feeVote.BaseFee)
			assert.EqualValues(t, 10_000_000, a.feeVote.ReserveBase, "rippled 3.2.0 default account_reserve=10 XRP")
			assert.EqualValues(t, 2_000_000, a.feeVote.ReserveIncrement, "rippled 3.2.0 default owner_reserve=2 XRP")
		})
	}
}

// TestParseAmendmentsSLEBytes_FailsClosedOnGarbage pins Item 2:
// the bytes-half of readAmendmentsSLE returns ok=false on parse
// error so GenerateFlagLedgerPseudoTxs can suppress the round.
// Mirrors rippled's RCLConsensus::onClose, which has no try/catch
// around amendmentTable.doVoting — a malformed Amendments SLE
// propagates the exception and prevents pseudo-tx emission. The
// alternative ("no amendments enabled") would let GotMajority /
// Enable fire spuriously on every tracked amendment.
func TestParseAmendmentsSLEBytes_FailsClosedOnGarbage(t *testing.T) {
	corrupt := []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	enabled, majorities, ok := parseAmendmentsSLEBytes(corrupt)
	assert.False(t, ok, "garbage SLE bytes must return ok=false")
	assert.Nil(t, enabled, "ok=false must zero enabled to prevent partial-state misuse")
	assert.Nil(t, majorities, "ok=false must zero majorities to prevent partial-state misuse")
}

// TestParseAmendmentsSLEBytes_EmptyIsBootstrap pins the
// genesis-bootstrap path: an empty SLE (no entry installed) is a
// successful read of empty state, NOT corruption — returns
// ok=true with empty maps so producers can run normally.
func TestParseAmendmentsSLEBytes_EmptyIsBootstrap(t *testing.T) {
	enabled, majorities, ok := parseAmendmentsSLEBytes(nil)
	assert.True(t, ok, "empty SLE is bootstrap state, not corruption")
	assert.Empty(t, enabled)
	assert.Empty(t, majorities)
}

// TestRunAmendmentVote_UsesParentCloseTime pins the rippled-parity
// time choice at Table.h:157: doVoting is invoked with
// lastClosedLedger->parentCloseTime() — the close time of the
// ledger whose validations are being tallied — not the close time
// of the flag ledger itself. Pairing the parent-validations with
// prev's own close time would drift the 24h trusted-vote cache
// expiry and the majority-window enable check by one round.
//
// Build a synthetic prev with ParentCloseTime far enough below
// CloseTime that the cache timeout is unambiguous, run the
// producer, and verify the recorded timeout is parent-anchored.
func TestRunAmendmentVote_UsesParentCloseTime(t *testing.T) {
	a := newTestAdaptorWithConfig(t, FeeVoteStance{}, nil)

	stateMap := shamap.New(shamap.TypeState)
	txMap := shamap.New(shamap.TypeTransaction)

	parentClose := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	flagClose := parentClose.Add(time.Hour)
	prev, err := ledger.NewFromHeader(header.LedgerHeader{
		LedgerIndex:     256,
		ParentCloseTime: parentClose,
		CloseTime:       flagClose,
	}, stateMap, txMap, drops.Fees{})
	require.NoError(t, err)

	val := &consensus.Validation{
		NodeID:     a.identity.NodeID,
		Amendments: [][32]byte{{0xA1}},
	}
	a.runAmendmentVote(prev, prev.Sequence()+1, []*consensus.Validation{val}, nil, nil)

	entry, ok := a.trustedVotes.recordedVotes[a.identity.NodeID]
	require.True(t, ok, "self-validation must register in trusted-vote cache")
	require.True(t, entry.hasTimeout(),
		"recordVotes must seat the timeout for a fresh validation")

	want := parentClose.Add(trustedVotesTimeout)
	assert.True(t, entry.timeout.Equal(want),
		"timeout must be ParentCloseTime+24h (got %s, want %s); "+
			"if this drifts to flagClose+24h the producer regressed to "+
			"prev.CloseTime, breaking Table.h:157 parity",
		entry.timeout, want)
}

// TestGenerateFlagLedgerPseudoTxs_NoLedgerService is the defensive
// path: an adaptor with no ledger service returns nil rather than
// panicking.
func TestGenerateFlagLedgerPseudoTxs_NoLedgerService(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)
	a := New(Config{
		Identity:   identity,
		Validators: []consensus.NodeID{identity.NodeID},
	})
	prev := newTestService(t).GetClosedLedger()
	wrapped := WrapLedger(prev)
	blobs := a.GenerateFlagLedgerPseudoTxs(wrapped, nil)
	assert.Nil(t, blobs, "no ledger service → no pseudo-txs (no panic)")
}

func decodeTx(t *testing.T, blob []byte) map[string]any {
	t.Helper()
	out, err := binarycodec.Decode(hex.EncodeToString(blob))
	require.NoError(t, err, "pseudo-tx blob must round-trip through binarycodec.Decode")
	return out
}

func asUint(v any) uint64 {
	switch n := v.(type) {
	case uint8:
		return uint64(n)
	case uint16:
		return uint64(n)
	case uint32:
		return uint64(n)
	case uint64:
		return n
	case int:
		return uint64(n)
	case int64:
		return uint64(n)
	case float64:
		return uint64(n)
	case string:
		var x uint64
		for _, c := range n {
			x <<= 4
			switch {
			case c >= '0' && c <= '9':
				x |= uint64(c - '0')
			case c >= 'a' && c <= 'f':
				x |= uint64(c-'a') + 10
			case c >= 'A' && c <= 'F':
				x |= uint64(c-'A') + 10
			}
		}
		return x
	}
	return 0
}

func stringFold(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	out := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'F' {
			c = c - 'A' + 'a'
		}
		out[i] = c
	}
	return string(out)
}
