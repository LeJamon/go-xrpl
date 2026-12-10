package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRelayValidationsPolicy(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want RelayValidationsPolicy
	}{
		{"", RelayValidationsAll},
		{"all", RelayValidationsAll},
		{"ALL", RelayValidationsAll},
		{"trusted", RelayValidationsTrusted},
		{"Trusted", RelayValidationsTrusted},
		{"drop_untrusted", RelayValidationsDropUntrusted},
		{"Drop_Untrusted", RelayValidationsDropUntrusted},
		// Unknown values are rejected upstream by config validation;
		// the parser itself falls back to the rippled default.
		{"garbage", RelayValidationsAll},
	} {
		if got := parseRelayValidationsPolicy(tc.in); got != tc.want {
			t.Errorf("ParseRelayValidationsPolicy(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestParseRelayProposalsPolicy(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want RelayProposalsPolicy
	}{
		{"", RelayProposalsTrusted},
		{"trusted", RelayProposalsTrusted},
		{"all", RelayProposalsAll},
		{"ALL", RelayProposalsAll},
		{"drop_untrusted", RelayProposalsDropUntrusted},
		{"Drop_Untrusted", RelayProposalsDropUntrusted},
		{"garbage", RelayProposalsTrusted},
	} {
		if got := parseRelayProposalsPolicy(tc.in); got != tc.want {
			t.Errorf("parseRelayProposalsPolicy(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestAdaptor_RelayValidationsPolicyAccessors pins the policy → accessor
// mapping the engine (relay gate) and router (pre-verify drop) read.
func TestAdaptor_RelayValidationsPolicyAccessors(t *testing.T) {
	for _, tc := range []struct {
		policy    RelayValidationsPolicy
		wantRelay bool
		wantDrop  bool
	}{
		{RelayValidationsAll, true, false},
		{RelayValidationsTrusted, false, false},
		{RelayValidationsDropUntrusted, false, true},
	} {
		a := New(Config{RelayValidations: tc.policy})
		assert.Equal(t, tc.wantRelay, a.RelayUntrustedValidations(), "policy %v relay", tc.policy)
		assert.Equal(t, tc.wantDrop, a.DropUntrustedValidations(), "policy %v drop", tc.policy)
	}
}

func TestAdaptor_RelayProposalsPolicyAccessors(t *testing.T) {
	for _, tc := range []struct {
		policy    RelayProposalsPolicy
		wantRelay bool
		wantDrop  bool
	}{
		{RelayProposalsTrusted, false, false},
		{RelayProposalsAll, true, false},
		{RelayProposalsDropUntrusted, false, true},
	} {
		a := New(Config{RelayProposals: tc.policy})
		assert.Equal(t, tc.wantRelay, a.RelayUntrustedProposals(), "policy %v relay", tc.policy)
		assert.Equal(t, tc.wantDrop, a.DropUntrustedProposals(), "policy %v drop", tc.policy)
	}
}

func TestAdaptor_IsListed(t *testing.T) {
	listed := consensus.NodeID{0x11}

	assert.False(t, New(Config{}).IsListed(listed), "no lookup wired")

	a := New(Config{Listed: func(n consensus.NodeID) bool { return n == listed }})
	assert.True(t, a.IsListed(listed))
	assert.False(t, a.IsListed(consensus.NodeID{0x22}))
}

// TestAdaptor_SetTrustedValidatorsFiresTrustChange: every UNL swap invokes
// the registered trust-change callback with the new trusted/quorum pair while
// the transition gate remains closed.
func TestAdaptor_SetTrustedValidatorsFiresTrustChange(t *testing.T) {
	a := New(Config{})
	n := consensus.NodeID{0x33}

	var sawTransitionGate bool
	var callbackTrusted []consensus.NodeID
	var callbackQuorum int
	var sawSettledGate bool
	fired := 0
	settledFired := 0
	a.OnTrustChanged(func(trusted []consensus.NodeID, quorum int) {
		fired++
		sawTransitionGate = a.IsQuorumUnavailable()
		callbackTrusted = trusted
		callbackQuorum = quorum
	})
	a.OnTrustSettled(func() {
		settledFired++
		sawSettledGate = a.IsQuorumUnavailable()
	})
	fired = 0
	settledFired = 0
	sawTransitionGate = false

	a.SetTrustedValidators([]consensus.NodeID{n}, [][33]byte{{1}})
	require.Equal(t, 1, fired, "callback must fire once per swap")
	require.Equal(t, 1, settledFired, "settled callback must fire once per swap")
	assert.True(t, sawTransitionGate, "finality gate must remain closed through callback installation")
	assert.Equal(t, []consensus.NodeID{n}, callbackTrusted)
	assert.Equal(t, 1, callbackQuorum)
	assert.False(t, a.IsQuorumUnavailable(), "transition gate must reopen after snapshot installation")
	assert.False(t, sawSettledGate, "settled callback must observe the reopened transition gate")
	assert.True(t, a.IsTrusted(n), "trusted readers must observe the installed snapshot")

	a.SetTrustedValidators(nil, nil)
	assert.Equal(t, 2, fired)
	assert.Equal(t, 2, settledFired)
}

// TestRouter_DropUntrustedValidations: under [relay_validations] =
// drop_untrusted the router sheds validations signed outside the UNL before
// the engine (and its signature verification) ever sees them — rippled's
// PeerImp pre-verify drop under RELAY_UNTRUSTED_VALIDATIONS == -1.
// TestRouterDispatchesValidation covers the default-policy positive path
// for the same untrusted payload.
func TestRouter_DropUntrustedValidations(t *testing.T) {
	engine := &mockEngine{}
	f := newRouterFixture(t, withEngine(engine), withAdaptorConfig(func(c *Config) {
		c.RelayValidations = RelayValidationsDropUntrusted
	}))
	router, a := f.router, f.adaptor

	build := func(node consensus.NodeID, signingKey [33]byte) *peermanagement.InboundMessage {
		v := &consensus.Validation{
			Full:      true,
			LedgerSeq: 42,
			NodeID:    node,
			SignTime:  time.Now(),
		}
		v.LedgerID = consensus.LedgerID{1}
		v.SigningPubKey = signingKey
		v.Signature = make([]byte, 70)
		return &peermanagement.InboundMessage{
			PeerID:  2,
			Type:    message.TypeValidation,
			Payload: encodePayload(t, &message.Validation{Validation: serializeSTValidation(v)}),
		}
	}

	// Untrusted signer → dropped pre-engine.
	untrustedKey := [33]byte{0x02, 0x99}
	router.handleValidation(build(consensus.CalcNodeID(untrustedKey), untrustedKey))
	assert.Empty(t, engine.getValidations(), "untrusted validation must be shed before the engine")

	// Trusted signer (the adaptor's own identity) still passes through.
	identityKey := [33]byte(a.identity.SigningPubKey())
	router.handleValidation(build(a.identity.NodeID, identityKey))
	require.Len(t, engine.getValidations(), 1, "trusted validation must reach the engine")
}

func TestRouter_DropUntrustedProposals(t *testing.T) {
	engine := &mockEngine{}
	router := newRouterFixture(t, withEngine(engine), withAdaptorConfig(func(c *Config) {
		c.RelayProposals = RelayProposalsDropUntrusted
	})).router

	proposal := makeValidProposeSet()
	proposal.NodePubKey = make([]byte, 33)
	proposal.NodePubKey[0] = 0x02
	router.handleProposal(&peermanagement.InboundMessage{
		PeerID:  2,
		Type:    message.TypeProposeLedger,
		Payload: encodePayload(t, proposal),
	})
	assert.Empty(t, engine.getProposals(), "untrusted proposal must be shed before the engine")
}
