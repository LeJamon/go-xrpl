package rcl

import (
	"fmt"
	"strings"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/protocol"
)

// avalancheState is the close-time vote threshold escalation level.
type avalancheState int

const (
	avalancheInit  avalancheState = iota // 50% threshold
	avalancheMid                         // 65% threshold
	avalancheLate                        // 70% threshold
	avalancheStuck                       // 95% threshold
)

// closeTimeTracker owns a round's close-time consensus state (avalanche
// threshold level, whether consensus is reached). Not independently
// synchronized: every method runs under the Engine's e.mu.
type closeTimeTracker struct {
	// close-time consensus reached this round
	haveConsensus bool

	consensusCloseTime    time.Time
	consensusCloseTimeSet bool
	positionTime          time.Time
	positionTxSet         consensus.TxSetID

	// threshold level, escalated by neededWeight as converge percent rises
	avalancheState avalancheState
}

func newCloseTimeTracker() *closeTimeTracker {
	return &closeTimeTracker{}
}

func (c *closeTimeTracker) setPosition(closeTime, now time.Time, txSet consensus.TxSetID) {
	c.consensusCloseTime = closeTime
	c.consensusCloseTimeSet = true
	c.positionTime = now
	c.positionTxSet = txSet
}

func (c *closeTimeTracker) reset() {
	c.haveConsensus = false
	c.consensusCloseTime = time.Time{}
	c.consensusCloseTimeSet = false
	c.positionTime = time.Time{}
	c.positionTxSet = consensus.TxSetID{}
	c.avalancheState = avalancheInit
}

// neededWeight returns the vote percentage required for close-time consensus,
// advancing the avalanche level when convergePercent crosses the next cutoff.
// Round-dwell args are 0: close-time advancement is purely percent-based.
func (c *closeTimeTracker) neededWeight(convergePercent int, parms consensus.ConsensusParms) int {
	pct, newState := parms.NeededWeight(
		consensus.AvalancheState(c.avalancheState),
		convergePercent,
		0,
		0,
	)
	if newState != nil {
		c.avalancheState = avalancheState(*newState)
	}
	return pct
}

func (c *closeTimeTracker) stateName() string {
	switch c.avalancheState {
	case avalancheInit:
		return "init"
	case avalancheMid:
		return "mid"
	case avalancheLate:
		return "late"
	case avalancheStuck:
		return "stuck"
	}
	return "unknown"
}

// summarizeCloseTimeVotes renders the vote distribution as "ct=count" pairs
// (XRPL-epoch seconds), capped at 8 entries.
func summarizeCloseTimeVotes(votes map[time.Time]int) string {
	if len(votes) == 0 {
		return "(empty)"
	}
	type kv struct {
		ct    int64
		count int
	}
	all := make([]kv, 0, len(votes))
	for t, c := range votes {
		all = append(all, kv{ct: protocol.RippleSeconds(t), count: c})
	}
	limit := min(len(all), 8)
	var b strings.Builder
	for i := range limit {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%d=%d", all[i].ct, all[i].count)
	}
	if len(all) > limit {
		fmt.Fprintf(&b, " (+%d more)", len(all)-limit)
	}
	return b.String()
}

// participantsNeeded rounds to the nearest participant count and never returns 0.
func participantsNeeded(participants, percent int) int {
	result := (participants*percent + percent/2) / 100
	if result == 0 {
		return 1
	}
	return result
}

// A zero close time is a vote for disagreement, so it can win a tie.
func mostVotedCloseTime(votes map[time.Time]int, minCount int) (time.Time, int, bool) {
	var best time.Time
	var bestCount int
	found := false
	for candidate, count := range votes {
		if count < minCount {
			continue
		}
		if !found || count > bestCount || (count == bestCount && candidate.Before(best)) {
			best, bestCount, found = candidate, count, true
		}
	}
	return best, bestCount, found
}
