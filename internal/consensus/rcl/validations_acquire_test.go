package rcl

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrie"
	"github.com/LeJamon/go-xrpl/internal/consensus/ledgertrietest"
)

type lockProbeAncestryProvider struct {
	ledger ledgertrie.Ledger
	probe  func()
}

func (p *lockProbeAncestryProvider) LedgerByID(id consensus.LedgerID) (ledgertrie.Ledger, bool) {
	if p.ledger == nil || p.ledger.ID() != id {
		return nil, false
	}
	if p.probe != nil {
		p.probe()
	}
	return p.ledger, true
}

// A trusted validation for an unresolvable ledger parks instead of
// dropping: the node's previous tip keeps steering the trie, and once
// the ledger is acquired the next GetPreferred poll replays the parked
// validations and the trie flips — no new validation needed.
func TestValidationTracker_UnresolvableValidationParksThenReplays(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abc := b.Build("abc")
	abcd := b.Build("abcd")

	provider := newMapAncestryProvider()
	provider.add(abc)

	n1 := consensus.NodeID{1}
	n2 := consensus.NodeID{2}
	vt.setTrusted([]consensus.NodeID{n1, n2})
	vt.setLedgerAncestryProvider(provider)

	if !vt.Add(makeTrustedValidation(n1, abc.ID(), abc.Seq(), now)) {
		t.Fatal("Add(n1->abc) should succeed")
	}
	if !vt.Add(makeTrustedValidation(n2, abc.ID(), abc.Seq(), now)) {
		t.Fatal("Add(n2->abc) should succeed")
	}

	// Both advance to abcd, which is not locally resolvable yet.
	if !vt.Add(makeTrustedValidation(n1, abcd.ID(), abcd.Seq(), now)) {
		t.Fatal("Add(n1->abcd) should succeed")
	}
	if !vt.Add(makeTrustedValidation(n2, abcd.ID(), abcd.Seq(), now)) {
		t.Fatal("Add(n2->abcd) should succeed")
	}

	id, seq, ok := vt.GetPreferred(0)
	if !ok {
		t.Fatal("GetPreferred must stay conclusive while validations are parked")
	}
	if id != abc.ID() || seq != abc.Seq() {
		t.Fatalf("GetPreferred while parked: got seq %d, want prior tip abc@%d", seq, abc.Seq())
	}

	// Acquisition lands; the next poll replays the parked validations.
	provider.add(abcd)
	id, seq, ok = vt.GetPreferred(0)
	if !ok {
		t.Fatal("GetPreferred after acquisition: no result")
	}
	if id != abcd.ID() || seq != abcd.Seq() {
		t.Fatalf("GetPreferred after acquisition: got seq %d, want replayed abcd@%d", seq, abcd.Seq())
	}
}

func TestValidationTracker_AncestryLookupDoesNotHoldTrackerLock(t *testing.T) {
	vt := NewValidationTracker(1)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	ledger := ledgertrietest.NewTestLedgerBuilder().Build("abc")
	node := consensus.NodeID{1}
	provider := &lockProbeAncestryProvider{}
	vt.setTrusted([]consensus.NodeID{node})
	vt.setLedgerAncestryProvider(provider)
	if !vt.Add(makeTrustedValidation(node, ledger.ID(), ledger.Seq(), now)) {
		t.Fatal("Add should accept the validation")
	}

	lookupHeldTrackerLock := false
	provider.ledger = ledger
	provider.probe = func() {
		done := make(chan struct{})
		go func() {
			vt.RecheckFullyValidated(ledger.ID(), ledger.Seq())
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(progressTimeout):
			lookupHeldTrackerLock = true
		}
	}

	id, seq, ok := vt.GetPreferred(0)
	if lookupHeldTrackerLock {
		t.Fatal("ancestry lookup ran while the validation tracker lock was held")
	}
	if !ok || id != ledger.ID() || seq != ledger.Seq() {
		t.Fatalf("GetPreferred got (%x, %d, %t), want (%x, %d, true)", id, seq, ok, ledger.ID(), ledger.Seq())
	}
}

// The consensus-island shape: the trie decides even when the majority is
// parked, and flips to the majority branch once its ledger is acquired.
func TestValidationTracker_TrieDecidesWithMajorityParked(t *testing.T) {
	vt := NewValidationTracker(3)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abc := b.Build("abc")   // island tip, locally held
	abde := b.Build("abde") // majority tip, not held yet

	provider := newMapAncestryProvider()
	provider.add(abc)

	island := []consensus.NodeID{{1}, {2}}
	majority := []consensus.NodeID{{3}, {4}, {5}}
	vt.setTrusted(append(append([]consensus.NodeID{}, island...), majority...))
	vt.setLedgerAncestryProvider(provider)

	for _, n := range island {
		vt.Add(makeTrustedValidation(n, abc.ID(), abc.Seq(), now))
	}
	for _, n := range majority {
		vt.Add(makeTrustedValidation(n, abde.ID(), abde.Seq(), now))
	}

	// 3 trusted validations parked vs 2 placed: the trie must decide
	// with what it holds.
	id, _, ok := vt.GetPreferred(0)
	if !ok {
		t.Fatal("GetPreferred must not go inconclusive while the majority is parked")
	}
	if id != abc.ID() {
		t.Fatalf("GetPreferred while majority parked: want the placed island tip abc")
	}

	// Majority ledger acquired: replay flips the trie, 3 beats 2.
	provider.add(abde)
	id, seq, ok := vt.GetPreferred(0)
	if !ok {
		t.Fatal("GetPreferred after majority acquisition: no result")
	}
	if id != abde.ID() || seq != abde.Seq() {
		t.Fatalf("GetPreferred after majority acquisition: got seq %d, want abde@%d (3v2)", seq, abde.Seq())
	}
}

// Trie reads poll checkAcquired like rippled's withTrie (Validations.h:
// 483-491): a parked validation whose ledger has been acquired is
// replayed by the read itself — no intervening Add or GetPreferred
// (rippled testAcquireValidatedLedger, Validations_test.cpp:958-961).
func TestValidationTracker_ReadPollReplaysParked(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abc := b.Build("abc")
	abcd := b.Build("abcd")

	provider := newMapAncestryProvider()
	provider.add(abc)

	n1 := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{n1})
	vt.setLedgerAncestryProvider(provider)

	vt.Add(makeTrustedValidation(n1, abc.ID(), abc.Seq(), now))
	// Advance to abcd, not held: parks, tip stays abc.
	vt.Add(makeTrustedValidation(n1, abcd.ID(), abcd.Seq(), now))

	prev := &mockLedger{id: abc.ID(), seq: abc.Seq()}
	if got := vt.proposersFinished(prev); got != 0 {
		t.Fatalf("ProposersFinished while parked: got %d, want 0", got)
	}

	provider.add(abcd)
	if got := vt.proposersFinished(prev); got != 1 {
		t.Fatalf("ProposersFinished must replay parked validations: got %d, want 1", got)
	}
}

// GetTrustedSupport's read also polls: an acquired-but-unreplayed parked
// validation counts toward branch support with no intervening call.
func TestValidationTracker_GetTrustedSupportPollReplaysParked(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcd := b.Build("abcd")

	provider := newMapAncestryProvider()

	n1 := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{n1})
	vt.setLedgerAncestryProvider(provider)

	vt.Add(makeTrustedValidation(n1, abcd.ID(), abcd.Seq(), now))

	provider.add(abcd)
	if got := vt.trustedSupport(abcd.ID()); got != 1 {
		t.Fatalf("GetTrustedSupport must replay parked validations: got %d, want 1", got)
	}
}

// With nothing placed at all, GetPreferred falls back to the majority
// over still-acquiring ledgers: most parked validators first, ties to
// the greater ledger ID.
func TestValidationTracker_GetPreferred_AcquiringMajorityFallback(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcx := b.Build("abcx")
	abcy := b.Build("abcy")

	vt.setTrusted([]consensus.NodeID{{1}, {2}, {3}})
	vt.setLedgerAncestryProvider(newMapAncestryProvider())

	vt.Add(makeTrustedValidation(consensus.NodeID{1}, abcx.ID(), abcx.Seq(), now))
	vt.Add(makeTrustedValidation(consensus.NodeID{2}, abcx.ID(), abcx.Seq(), now))
	vt.Add(makeTrustedValidation(consensus.NodeID{3}, abcy.ID(), abcy.Seq(), now))

	id, seq, ok := vt.GetPreferred(0)
	if !ok {
		t.Fatal("acquiring-majority fallback: no result")
	}
	if id != abcx.ID() || seq != abcx.Seq() {
		t.Fatalf("acquiring-majority fallback: want abcx (2 parked beats 1)")
	}
}

func TestValidationTracker_GetPreferred_AcquiringTieBreaksOnGreaterID(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcx := b.Build("abcx")
	abcy := b.Build("abcy") // same seq, greater ID than abcx

	vt.setTrusted([]consensus.NodeID{{1}, {2}})
	vt.setLedgerAncestryProvider(newMapAncestryProvider())

	vt.Add(makeTrustedValidation(consensus.NodeID{1}, abcx.ID(), abcx.Seq(), now))
	vt.Add(makeTrustedValidation(consensus.NodeID{2}, abcy.ID(), abcy.Seq(), now))

	id, _, ok := vt.GetPreferred(0)
	if !ok {
		t.Fatal("acquiring-majority tie: no result")
	}
	if id != abcy.ID() {
		t.Fatalf("acquiring-majority tie: want the greater ledger ID abcy")
	}
}

// A superseding validation removes the node from its prior parked entry,
// so abandoned acquiring entries don't linger.
func TestValidationTracker_SupersededValidationUnparks(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcz := b.Build("abcz")   // greater ID: would win the tie-break if it lingered
	abcwv := b.Build("abcwv") // higher seq, lesser ID at the fork byte

	n1 := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{n1})
	vt.setLedgerAncestryProvider(newMapAncestryProvider())

	vt.Add(makeTrustedValidation(n1, abcz.ID(), abcz.Seq(), now))
	vt.Add(makeTrustedValidation(n1, abcwv.ID(), abcwv.Seq(), now))

	id, seq, ok := vt.GetPreferred(0)
	if !ok {
		t.Fatal("fallback after supersede: no result")
	}
	if id != abcwv.ID() || seq != abcwv.Seq() {
		t.Fatalf("fallback after supersede: got seq %d, want only the latest parked ledger abcwv@%d", seq, abcwv.Seq())
	}
}

// ExpireOld drops parked entries with the validations that reference
// them — acquiring_ never outlives its validations.
func TestValidationTracker_ExpireOldUnparks(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcd := b.Build("abcd")

	n1 := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{n1})
	vt.setLedgerAncestryProvider(newMapAncestryProvider())

	vt.Add(makeTrustedValidation(n1, abcd.ID(), abcd.Seq(), now))
	now = now.Add(validationSetExpires + time.Second)
	vt.ExpireOld(abcd.Seq() + 1)

	if _, _, ok := vt.GetPreferred(0); ok {
		t.Fatal("expired parked validation must not feed the acquiring fallback")
	}
}

// FlushStale drops parked entries with the flushed validation, mirroring
// rippled's stale sweep (removeTrie erases acquiring_, Validations.h:
// 363-372): a validator that goes silent while parked must stop feeding
// the acquiring fallback, and must not be resurrected into the trie as a
// phantom tip once its ledger is finally acquired.
func TestValidationTracker_FlushStaleUnparks(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcd := b.Build("abcd")

	provider := newMapAncestryProvider()

	n1 := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{n1})
	vt.setLedgerAncestryProvider(provider)

	if !vt.Add(makeTrustedValidation(n1, abcd.ID(), abcd.Seq(), now)) {
		t.Fatal("Add(n1->abcd) should succeed")
	}

	now = now.Add(validationCurrentEarly + time.Second)
	vt.flushStale()

	if _, _, ok := vt.GetPreferred(0); ok {
		t.Fatal("flushed-stale parked validation must not feed the acquiring fallback")
	}

	// The parked ledger is acquired after the flush: the dead node's
	// validation must not replay.
	provider.add(abcd)
	if _, _, ok := vt.GetPreferred(0); ok {
		t.Fatal("flushed-stale parked validation must not replay into the trie")
	}
	if got := vt.trustedSupport(abcd.ID()); got != 0 {
		t.Fatalf("phantom trie tip after flush+acquire: support %d, want 0", got)
	}
}

// A validation parked while trusted must not replay once the node is
// de-trusted, even after its ledger is acquired (rippled
// Validations_test.cpp:1098-1124, "Trusted but not acquired ->
// untrusted").
func TestValidationTracker_DetrustedParkedValidationNotReplayed(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcd := b.Build("abcd")

	provider := newMapAncestryProvider()

	n1 := consensus.NodeID{1}
	vt.setTrusted([]consensus.NodeID{n1})
	vt.setLedgerAncestryProvider(provider)

	if !vt.Add(makeTrustedValidation(n1, abcd.ID(), abcd.Seq(), now)) {
		t.Fatal("Add(n1->abcd) should succeed")
	}

	vt.setTrusted([]consensus.NodeID{})
	provider.add(abcd)

	if _, _, ok := vt.GetPreferred(0); ok {
		t.Fatal("de-trusted parked validation must not replay after acquisition")
	}
	if got := vt.trustedSupport(abcd.ID()); got != 0 {
		t.Fatalf("de-trusted parked validation counted as support: got %d, want 0", got)
	}
}

// Trust rotation rebuilds the parked set from byNode: a de-trusted
// node's parked entry drops, and re-trusting re-parks its latest
// validation.
func TestValidationTracker_TrustChangeReparksFromByNode(t *testing.T) {
	vt := NewValidationTracker(2)
	now := time.Now()
	vt.SetNow(func() time.Time { return now })

	b := ledgertrietest.NewTestLedgerBuilder()
	abcd := b.Build("abcd")

	n1 := consensus.NodeID{1}
	n2 := consensus.NodeID{2}
	vt.setTrusted([]consensus.NodeID{n1, n2})
	vt.setLedgerAncestryProvider(newMapAncestryProvider())

	vt.Add(makeTrustedValidation(n1, abcd.ID(), abcd.Seq(), now))

	vt.setTrusted([]consensus.NodeID{n2})
	if _, _, ok := vt.GetPreferred(0); ok {
		t.Fatal("de-trusted node's parked validation must not feed the acquiring fallback")
	}

	vt.setTrusted([]consensus.NodeID{n1, n2})
	id, _, ok := vt.GetPreferred(0)
	if !ok {
		t.Fatal("re-trusting must re-park the node's latest validation")
	}
	if id != abcd.ID() {
		t.Fatalf("re-parked fallback: want abcd")
	}
}

func TestValidationTracker_TrustChangeKeepsPriorHeldTips(t *testing.T) {
	n1, n2, n3 := consensus.NodeID{1}, consensus.NodeID{2}, consensus.NodeID{3}
	for _, tt := range []struct {
		name           string
		refreshes      [][]consensus.NodeID
		pendingSupport int
		sideSupport    int
	}{
		{"unchanged", [][]consensus.NodeID{{n2, n1}}, 2, 0},
		{"added", [][]consensus.NodeID{{n1, n2, n3}}, 2, 1},
		{"added then removed", [][]consensus.NodeID{{n1, n2, n3}, {n1, n2}}, 2, 0},
		{"removed", [][]consensus.NodeID{{n1}}, 1, 0},
		{"replaced", [][]consensus.NodeID{{n1, n3}}, 1, 1},
		{"removed then added back", [][]consensus.NodeID{{n1}, {n1, n2}}, 2, 0},
		{"all removed", [][]consensus.NodeID{nil}, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			vt := NewValidationTracker(3)
			vt.SetNow(func() time.Time { return now })

			b := ledgertrietest.NewTestLedgerBuilder()
			held, side, missing := b.Build("abc"), b.Build("abx"), b.Build("abcde")
			provider := newMapAncestryProvider()
			provider.add(held)
			provider.add(side)
			vt.SetTrustedAndQuorum([]consensus.NodeID{n1, n2}, 3)
			vt.setLedgerAncestryProvider(provider)

			for _, node := range []consensus.NodeID{n1, n2} {
				if !vt.Add(makeTrustedValidation(node, held.ID(), held.Seq(), now)) ||
					!vt.Add(makeTrustedValidation(node, missing.ID(), missing.Seq(), now)) {
					t.Fatalf("validation from node %x was rejected", node[:1])
				}
			}
			if !vt.Add(makeTrustedValidation(n3, side.ID(), side.Seq(), now)) {
				t.Fatal("untrusted validation was rejected")
			}

			for _, nodes := range tt.refreshes {
				vt.SetTrustedAndQuorum(nodes, 3)
			}

			if got := vt.trustedSupport(held.ID()); got != 2 {
				t.Errorf("held branch support = %d, want 2", got)
			}
			if got := vt.trustedSupport(side.ID()); got != tt.sideSupport {
				t.Errorf("side branch support = %d, want %d", got, tt.sideSupport)
			}
			if id, seq, ok := vt.GetPreferred(0); !ok || id != held.ID() || seq != held.Seq() {
				t.Errorf("preferred = %x at %d (%t), want the prior held tip", id[:5], seq, ok)
			}
			if got := len(vt.GetTrustedFullValidations(held.ID(), held.Seq())); got != tt.pendingSupport {
				t.Errorf("trusted votes for held ledger = %d, want %d", got, tt.pendingSupport)
			}
			vt.mu.RLock()
			parked := len(vt.acquiring[acquiringKey{seq: missing.Seq(), id: missing.ID()}])
			vt.mu.RUnlock()
			if parked != tt.pendingSupport {
				t.Errorf("parked validators = %d, want %d", parked, tt.pendingSupport)
			}

			provider.add(missing)
			if got := vt.trustedSupport(missing.ID()); got != tt.pendingSupport {
				t.Errorf("acquired ledger support = %d, want %d", got, tt.pendingSupport)
			}
			vt.mu.RLock()
			remaining := vt.trie.TipSupport(held)
			vt.mu.RUnlock()
			if want := 2 - tt.pendingSupport; int(remaining) != want {
				t.Errorf("prior tip support after acquisition = %d, want %d", remaining, want)
			}
		})
	}
}

func TestValidationTracker_ExpiringParkedValidationKeepsPriorTip(t *testing.T) {
	b := ledgertrietest.NewTestLedgerBuilder()
	held, missing := b.Build("abc"), b.Build("abcde")
	for _, tt := range []struct {
		name   string
		expire func(*ValidationTracker)
	}{
		{"heartbeat", (*ValidationTracker).flushStale},
		{"history expiry", func(vt *ValidationTracker) { vt.ExpireOld(missing.Seq() + 1) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			vt := NewValidationTracker(1)
			vt.SetNow(func() time.Time { return now })
			node := consensus.NodeID{1}
			vt.SetTrustedAndQuorum([]consensus.NodeID{node}, 1)
			provider := newMapAncestryProvider()
			provider.add(held)
			vt.setLedgerAncestryProvider(provider)
			if !vt.Add(makeTrustedValidation(node, held.ID(), held.Seq(), now)) ||
				!vt.Add(makeTrustedValidation(node, missing.ID(), missing.Seq(), now)) {
				t.Fatal("validation was rejected")
			}

			now = now.Add(validationSetExpires + time.Second)
			tt.expire(vt)
			if vt.latestValidation(node) != nil {
				t.Fatal("expired validation is still current")
			}
			provider.add(missing)
			if id, _, ok := vt.GetPreferred(0); !ok || id != held.ID() {
				t.Fatal("expiring the parked validation changed the prior held tip")
			}
		})
	}
}
