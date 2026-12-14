package adaptor

import (
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// standardReplayPhaseRecorder checks every phase transition made while the
// package tests run. Any illegal transition fails the package from TestMain.
type standardReplayPhaseRecorder struct {
	mu          sync.Mutex
	transitions map[[2]syncPhase]int
	violations  []string
	// expected holds coordinators that deliberately exercise illegal edges.
	expected map[*replayPipeline][][2]syncPhase
}

var standardReplayPhases = &standardReplayPhaseRecorder{
	transitions: make(map[[2]syncPhase]int),
	expected:    make(map[*replayPipeline][][2]syncPhase),
}

func (r *standardReplayPhaseRecorder) observe(c *replayPipeline, from, to syncPhase, allowed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if illegal, ok := r.expected[c]; ok {
		if !allowed {
			r.expected[c] = append(illegal, [2]syncPhase{from, to})
		}
		return
	}
	r.transitions[[2]syncPhase{from, to}]++
	if !allowed {
		r.violations = append(r.violations, fmt.Sprintf("illegal phase transition %s -> %s\n%s", from, to, debug.Stack()))
	}
}

func (r *standardReplayPhaseRecorder) expectIllegal(t *testing.T, c *replayPipeline) func() [][2]syncPhase {
	r.mu.Lock()
	r.expected[c] = nil
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		delete(r.expected, c)
		r.mu.Unlock()
	})
	return func() [][2]syncPhase {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Clone(r.expected[c])
	}
}

// An empty path skips the count file. Violations always go to stderr.
func (r *standardReplayPhaseRecorder) report(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, violation := range r.violations {
		fmt.Fprintln(os.Stderr, "standard replay phase violation:", violation)
	}
	if path != "" {
		lines := make([]string, 0, len(r.transitions))
		for edge, count := range r.transitions {
			lines = append(lines, fmt.Sprintf("%s -> %s %d\n", edge[0], edge[1], count))
		}
		slices.Sort(lines)
		if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "writing standard replay phase transitions:", err)
			return 1
		}
	}
	if len(r.violations) != 0 {
		return 1
	}
	return 0
}

func TestMain(m *testing.M) {
	syncPhaseHook = standardReplayPhases.observe
	code := m.Run()
	reportCode := standardReplayPhases.report(os.Getenv("STANDARD_REPLAY_PHASE_TRANSITIONS"))
	os.Exit(max(code, reportCode))
}

func TestStandardReplayPhaseReportWriteFailure(t *testing.T) {
	var recorder standardReplayPhaseRecorder
	assert.Equal(t, 1, recorder.report(t.TempDir()))
}

// Each phase corresponds to exactly one combination of the former
// active/pivotReady/applying flags; the remaining two combinations
// (applying without a verified pivot) are not representable.
func TestStandardReplayPhasePredicates(t *testing.T) {
	cases := []struct {
		phase                        syncPhase
		active, pivotReady, applying bool
	}{
		{syncIdle, false, false, false},
		{syncAcquiringPivot, true, false, false},
		{syncPivotReady, true, true, false},
		{syncDraining, true, true, true},
		{syncComplete, false, true, false},
		{syncCompleteDraining, false, true, true},
	}
	is := assert.New(t)
	is.Len(cases, int(syncPhaseCount))
	for _, tc := range cases {
		p := tc.phase
		is.Equal(tc.active && tc.pivotReady, p.canReplay(), "%s can replay", tc.phase)
		is.Equal(tc.active, p.isActive(), "%s active", tc.phase)
		is.Equal(tc.pivotReady, p.isPivotReady(), "%s pivotReady", tc.phase)
		is.Equal(tc.applying, p.isApplying(), "%s applying", tc.phase)

		deactivated := tc.phase.deactivated()
		is.False(deactivated.isActive(), "%s deactivated", tc.phase)
		is.Equal(tc.pivotReady, deactivated.isPivotReady(), "%s deactivated pivotReady", tc.phase)
		is.Equal(tc.applying, deactivated.isApplying(), "%s deactivated applying", tc.phase)

		released := tc.phase.withoutDrain()
		is.Equal(tc.active, released.isActive(), "%s released active", tc.phase)
		is.Equal(tc.pivotReady, released.isPivotReady(), "%s released pivotReady", tc.phase)
		is.False(released.isApplying(), "%s released", tc.phase)
	}
}

func TestStandardReplayTransitionTable(t *testing.T) {
	for from := syncIdle; from < syncPhaseCount; from++ {
		assert.True(t, syncTransitionAllowed(from, from), "%s self", from)
		assert.True(t, syncTransitionAllowed(from, syncIdle), "%s cancel", from)
		assert.True(t, syncTransitionAllowed(from, from.withoutDrain()), "%s release drain", from)
		assert.False(t, syncTransitionAllowed(from, syncPhaseCount), "%s unknown", from)
		seen := make(map[syncPhase]bool)
		for _, to := range syncTransitions[from] {
			assert.NotEqual(t, from, to, "%s lists itself", from)
			assert.Less(t, to, syncPhaseCount, "%s lists unknown", from)
			assert.False(t, seen[to], "%s lists %s twice", from, to)
			seen[to] = true
		}
	}
	assert.True(t, syncTransitionAllowed(syncPivotReady, syncPivotReady.deactivated()))
	assert.True(t, syncTransitionAllowed(syncDraining, syncDraining.deactivated()))
	assert.True(t, syncTransitionAllowed(syncAcquiringPivot, syncAcquiringPivot.deactivated()))
	assert.False(t, syncTransitionAllowed(syncIdle, syncDraining))
	assert.False(t, syncTransitionAllowed(syncAcquiringPivot, syncDraining))
	assert.False(t, syncTransitionAllowed(syncPivotReady, syncCompleteDraining))
	assert.False(t, syncTransitionAllowed(syncComplete, syncDraining))
	assert.False(t, syncTransitionAllowed(syncPhaseCount, syncIdle))
}

func TestIllegalStandardReplayTransitionStillApplies(t *testing.T) {
	f := newRouterFixture(t, withReplaySupport())
	c := f.router.catchupReplay
	illegal := standardReplayPhases.expectIllegal(t, &c.replay)

	c.acquisitionMu.Lock()
	c.replay.setPhaseLocked(syncDraining)
	phase := c.replay.phase
	c.acquisitionMu.Unlock()

	assert.Equal(t, syncDraining, phase)
	assert.Equal(t, [][2]syncPhase{{syncIdle, syncDraining}}, illegal())
}

func TestReplayIdentityIgnoresDrainReservationOnly(t *testing.T) {
	p := replayPipeline{replaySession: replaySession{generation: 1, phase: syncPivotReady}}
	before := p.identityLocked()
	p.setPhaseLocked(syncDraining)
	assert.True(t, p.matchesLocked(before))
	p.setPhaseLocked(syncComplete)
	assert.False(t, p.matchesLocked(before))
}
