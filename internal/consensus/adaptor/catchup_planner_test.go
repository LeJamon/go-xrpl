package adaptor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlanCatchup(t *testing.T) {
	peer := catchupTarget{seq: 105}
	quorum := catchupTarget{seq: 105, source: catchupSourceQuorum}
	validated := catchupTarget{seq: 105, source: catchupSourceValidation}
	base := [32]byte{1}
	child := ledgerHashEntry{hash: [32]byte{2}, parentHash: base, haveParent: true}
	unlinked := ledgerHashEntry{hash: child.hash}
	fork := ledgerHashEntry{hash: child.hash, parentHash: [32]byte{3}, haveParent: true}
	for _, tc := range []struct {
		name  string
		state catchupState
		want  catchupAction
	}{
		{"hash only uses reserved slot", catchupState{exact: true, inFlight: maxConcurrentSpeculativeCatchup}, catchupAcquireTarget},
		{"consensus follows proven child", catchupState{exact: true, linked: true}, catchupAcquireChild},
		{"consensus cap", catchupState{exact: true, linked: true, inFlight: maxConcurrentCatchup}, catchupIdle},
		{"no target", catchupState{}, catchupIdle},
		{"headers before active pivot", catchupState{target: quorum, missingHeaders: true, phase: syncAcquiringPivot}, catchupDiscoverHeaders},
		{"pivot before replay", catchupState{target: quorum, phase: syncAcquiringPivot, linked: true}, catchupContinuePivot},
		{"quorum at close", catchupState{target: quorum, base: 105}, catchupAcquireTarget},
		{"quorum behind local fork", catchupState{target: quorum, base: 106}, catchupAcquireTarget},
		{"held quorum", catchupState{target: quorum, base: 105, held: true}, catchupIdle},
		{"no speculative slot", catchupState{target: quorum, base: 105, inFlight: maxConcurrentSpeculativeCatchup}, catchupIdle},
		{"single validation at close", catchupState{target: validated, base: 105}, catchupIdle},
		{"peer one ahead", catchupState{target: peer, base: 104, linked: true}, catchupIdle},
		{"startup one ahead", catchupState{target: peer, base: 104, initial: true, linked: true}, catchupReplayChain},
		{"pipeline before speculative cap", catchupState{target: peer, linked: true, inFlight: maxConcurrentSpeculativeCatchup}, catchupReplayChain},
		{"delta respects cap", catchupState{target: peer, linked: true, replayPeer: true, inFlight: maxConcurrentSpeculativeCatchup}, catchupIdle},
		{"prefer delta", catchupState{target: peer, linked: true, replayPeer: true, next: child}, catchupAcquireChild},
		{"explicit parent", catchupState{target: peer, next: child, peerEvidence: true}, catchupAcquireChild},
		{"recorded close", catchupState{target: peer, next: unlinked, recordedHash: base}, catchupAcquireChild},
		{"conflicting parent", catchupState{target: peer, next: fork, recordedHash: base, recoveryMiss: true}, catchupFreezePivot},
		{"unknown child", catchupState{target: peer, recoveryMiss: true}, catchupFreezePivot},
		{"held child", catchupState{target: peer, next: child, childHeld: true}, catchupFollowRecovery},
		{"peer evidence before recovery", catchupState{target: peer, peerEvidence: true}, catchupWaitForLinkage},
		{"expired evidence", catchupState{target: peer, peerEvidence: true, linkageAge: catchupLinkageGracePeriod}, catchupFollowRecovery},
		{"trusted recovery", catchupState{target: validated, next: child}, catchupFollowRecovery},
		{"provisional direct", catchupState{target: validated, provisional: true, next: child}, catchupAcquireChild},
		{"provisional missing parent", catchupState{target: peer, provisional: true, next: unlinked}, catchupAcquireChild},
		{"provisional fork", catchupState{target: peer, provisional: true, next: fork, recoveryMiss: true}, catchupFreezePivot},
		{"provisional recovery before grace", catchupState{target: validated, provisional: true}, catchupFollowRecovery},
		{"provisional waits", catchupState{target: validated, provisional: true, linkageAge: catchupLinkageGracePeriod - 1, recoveryMiss: true}, catchupWaitForLinkage},
		{"provisional deadline", catchupState{target: validated, provisional: true, linkageAge: catchupLinkageGracePeriod, recoveryMiss: true}, catchupFreezePivot},
		{"tip already linked", catchupState{target: peer, provisional: true, tipHasParent: true, recoveryMiss: true}, catchupFreezePivot},
		{"last forward step", catchupState{target: catchupTarget{seq: 100 + maxForwardDeltaGap}, next: child}, catchupAcquireChild},
		{"far tip", catchupState{target: catchupTarget{seq: 101 + maxForwardDeltaGap}, next: child, linked: true, recoveryMiss: true}, catchupFreezePivot},
		{"far provisional tip", catchupState{target: catchupTarget{seq: 101 + maxForwardDeltaGap}, provisional: true, next: child, recoveryMiss: true}, catchupFreezePivot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.state
			s.baseHash = base
			if s.base == 0 {
				s.base = 100
			}
			require.Equal(t, tc.want, planCatchup(s))
		})
	}
}
