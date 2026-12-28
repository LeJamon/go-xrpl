package adaptor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
)

func (v *networkView) setPeer(id peermanagement.PeerID, state peerLedgerState) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.peerStates[id] = state
}

func (v *networkView) peer(id peermanagement.PeerID) (peerLedgerState, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	state, ok := v.peerStates[id]
	return state, ok
}

func (v *networkView) clearPeers() {
	v.mu.Lock()
	defer v.mu.Unlock()
	clear(v.peerStates)
}

func (v *networkView) candidate(id peermanagement.PeerID) (peerStatus, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	status, ok := v.peerStatusCandidates[id]
	return status, ok
}

func (v *networkView) candidateCount() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.peerStatusCandidates)
}

func (v *networkView) setTarget(target catchupTarget) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.catchup = target
}

func (v *networkView) availabilityMisses() []uint64 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	ids := make([]uint64, 0, len(v.peerAvailabilityMisses))
	for id := range v.peerAvailabilityMisses {
		ids = append(ids, id)
	}
	return ids
}

func (v *networkView) linkageSince() time.Time {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.linkageWait.since
}

func (v *networkView) setLinkageSince(since time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.linkageWait.since = since
}

func (v *networkView) seqHashSize() (anchor uint32, size int) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.seqHashAnchor, len(v.seqHash)
}

func (v *networkView) forgetSeqHash(seq uint32) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.seqHash, seq)
}

func status(id peermanagement.PeerID, seq uint32, hash [32]byte) peerStatus {
	return peerStatus{peerLedgerState: peerLedgerState{LedgerSeq: seq, LedgerHash: hash}, peerID: id}
}

func TestNetworkViewAdmitStatus(t *testing.T) {
	const anchor = uint32(10_000)
	hash := [32]byte{0xa1}
	tests := []struct {
		name     string
		target   catchupTarget
		prior    []peerStatus
		status   peerStatus
		admitted []peermanagement.PeerID
		staged   []peermanagement.PeerID
	}{
		{name: "window floor", status: status(1, anchor-maxForwardDeltaGap, hash), admitted: []peermanagement.PeerID{1}},
		{name: "window ceiling", status: status(1, anchor+maxForwardDeltaGap, hash), admitted: []peermanagement.PeerID{1}},
		{name: "below window", status: status(1, anchor-maxForwardDeltaGap-1, hash), staged: []peermanagement.PeerID{1}},
		{name: "above window", status: status(1, anchor+maxForwardDeltaGap+1, hash), staged: []peermanagement.PeerID{1}},
		{
			name:     "trusted target outside window",
			target:   catchupTarget{seq: anchor + 1_000, hash: hash, source: catchupSourceQuorum},
			status:   status(1, anchor+1_000, hash),
			admitted: []peermanagement.PeerID{1},
		},
		{
			name:   "peer target outside window",
			target: catchupTarget{seq: anchor + 1_000, hash: hash},
			status: status(1, anchor+1_000, hash),
			staged: []peermanagement.PeerID{1},
		},
		{
			name:     "corroborated outside window",
			prior:    []peerStatus{status(1, anchor+1_000, hash), status(2, anchor+1_000, [32]byte{0xb2})},
			status:   status(3, anchor+1_000, hash),
			admitted: []peermanagement.PeerID{1, 3},
			staged:   []peermanagement.PeerID{2},
		},
	}
	for _, tc := range tests {
		for _, validated := range []bool{false, true} {
			name := tc.name + "/local anchor"
			if validated {
				name = tc.name + "/validated anchor"
			}
			t.Run(name, func(t *testing.T) {
				v := newNetworkView()
				v.setTarget(tc.target)
				localAnchor := anchor
				if validated {
					v.RecordSeqHash(anchor, [32]byte{0xa4}, [32]byte{}, false, seqHashSourceValidation, 0)
					localAnchor = 0
				}
				for _, prior := range tc.prior {
					require.Empty(t, v.AdmitStatus(prior, localAnchor))
				}
				var admitted []peermanagement.PeerID
				for _, s := range v.AdmitStatus(tc.status, localAnchor) {
					admitted = append(admitted, s.peerID)
				}
				assert.ElementsMatch(t, tc.admitted, admitted)
				for _, id := range tc.admitted {
					state, ok := v.peer(id)
					assert.True(t, ok)
					assert.Equal(t, tc.status.LedgerHash, state.LedgerHash)
					_, staged := v.candidate(id)
					assert.False(t, staged)
				}
				for _, id := range tc.staged {
					_, ok := v.peer(id)
					assert.False(t, ok)
					_, staged := v.candidate(id)
					assert.True(t, staged)
				}
				assert.Equal(t, len(tc.staged), v.candidateCount())
			})
		}
	}
}

func TestNetworkViewRecordSeqHash(t *testing.T) {
	t.Run("retention window", func(t *testing.T) {
		v := newNetworkView()
		top := uint32(seqHashRetain + 10)
		for seq := uint32(1); seq <= top; seq++ {
			v.RecordSeqHash(seq, [32]byte{0x01}, [32]byte{}, false, seqHashSourceQuorum, 0)
		}
		_, lowKept := v.SeqHash(1)
		assert.False(t, lowKept, "an entry older than the retention window must be pruned")
		_, highKept := v.SeqHash(top)
		assert.True(t, highKept)
		_, size := v.seqHashSize()
		assert.LessOrEqual(t, size, seqHashRetain+1)
	})
	t.Run("peer cannot overwrite trusted hash", func(t *testing.T) {
		v := newNetworkView()
		const seq = uint32(100)
		trusted, parent := [32]byte{0xa1}, [32]byte{0xc1}
		v.RecordSeqHash(seq, trusted, [32]byte{}, false, seqHashSourceValidation, seq-1)
		v.RecordSeqHash(seq, [32]byte{0xb2}, [32]byte{0xc3}, true, seqHashSourcePeer, seq-1)
		v.RecordSeqHash(seq, trusted, parent, true, seqHashSourcePeer, seq-1)
		entry, ok := v.SeqHash(seq)
		require.True(t, ok)
		assert.Equal(t, ledgerHashEntry{
			hash: trusted, parentHash: parent, haveParent: true,
			source: seqHashSourceValidation, parentFrom: seqHashSourcePeer,
		}, entry)
	})
}

func TestNetworkViewSeqFor(t *testing.T) {
	const seq = uint32(100)
	hash := [32]byte{0xa1}
	status := func(v *networkView, seq uint32) {
		v.Reconcile(peerSeqHashVote{seq: seq, hash: hash, peerID: 7, preferred: true}, 99)
		v.RecordTarget(seq, hash, 7, catchupSourcePeer)
	}
	header := func(v *networkView, seq uint32) {
		v.RecordSeqHash(seq, hash, [32]byte{}, true, seqHashSourceAcquired, 99)
	}
	for _, tc := range []struct {
		name   string
		record func(*networkView)
		want   uint32
		target uint32
	}{
		{"unknown", func(*networkView) {}, 0, 0},
		{"status", func(v *networkView) { status(v, seq) }, 0, seq},
		{"header", func(v *networkView) { header(v, seq) }, seq, 0},
		{"trusted target", func(v *networkView) { v.RecordTarget(seq, hash, 7, catchupSourceValidation) }, seq, seq},
		{"conflicting headers", func(v *networkView) { header(v, seq-1); header(v, seq) }, 0, 0},
		{"header after status", func(v *networkView) { status(v, seq+1); header(v, seq) }, seq, seq},
		{"status after header", func(v *networkView) {
			v.RecordTarget(seq, hash, 7, catchupSourcePeer)
			header(v, seq)
			status(v, seq+1)
		}, seq, seq},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newNetworkView()
			tc.record(v)
			got, known := v.SeqFor(hash)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != 0, known)
			assert.Equal(t, tc.target, v.Target().seq)
			_, stale := v.SeqHash(seq + 1)
			assert.False(t, stale)
		})
	}
}

func TestNetworkViewForgetPeer(t *testing.T) {
	hash := [32]byte{0xa1}
	tests := []struct {
		name   string
		target catchupTarget
		others []peerStatus
		status bool
		want   catchupTarget
	}{
		{
			name:   "trusted target keeps ledger",
			target: catchupTarget{seq: 10, hash: hash, peerID: 1, source: catchupSourceQuorum},
			want:   catchupTarget{seq: 10, hash: hash, source: catchupSourceQuorum},
		},
		{
			name:   "peer target moves to another advertiser",
			target: catchupTarget{seq: 10, hash: hash, peerID: 1},
			others: []peerStatus{status(2, 10, [32]byte{0xb2}), status(3, 10, hash)},
			want:   catchupTarget{seq: 10, hash: hash, peerID: 3},
		},
		{
			name:   "peer target without advertiser is dropped",
			target: catchupTarget{seq: 10, hash: hash, peerID: 1},
			others: []peerStatus{status(2, 11, hash)},
		},
		{
			name:   "other peer's target is untouched",
			target: catchupTarget{seq: 10, hash: hash, peerID: 2},
			want:   catchupTarget{seq: 10, hash: hash, peerID: 2},
		},
		{
			name:   "status withdrawal keeps availability misses",
			target: catchupTarget{seq: 10, hash: hash, peerID: 2},
			status: true,
			want:   catchupTarget{seq: 10, hash: hash, peerID: 2},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := newNetworkView()
			v.setTarget(tc.target)
			v.setPeer(1, peerLedgerState{LedgerSeq: 10, LedgerHash: hash})
			for _, other := range tc.others {
				v.setPeer(other.peerID, other.peerLedgerState)
			}
			require.Empty(t, v.AdmitStatus(status(1, 50_000, hash), 1))
			v.RecordAvailabilityMiss(1, 10, hash, 0, time.Now(), false, 0)
			if tc.status {
				v.ForgetStatus(1)
			} else {
				v.ForgetPeer(1)
			}
			assert.Equal(t, tc.want, v.Target())
			_, admitted := v.peer(1)
			_, staged := v.candidate(1)
			assert.False(t, admitted)
			assert.False(t, staged)
			assert.Equal(t, tc.status, len(v.availabilityMisses()) == 1)
		})
	}
}

func TestNetworkViewReconcile(t *testing.T) {
	const seq = uint32(100)
	hash, parent, other := [32]byte{0xa1}, [32]byte{0xb1}, [32]byte{0xc1}
	tests := []struct {
		name       string
		setup      func(v *networkView)
		vote       peerSeqHashVote
		entry      ledgerHashEntry
		parent     ledgerHashEntry
		haveParent bool
		target     catchupTarget
	}{
		{
			name:       "agreed parent links both sequences",
			vote:       peerSeqHashVote{seq: seq, hash: hash, peerID: 2, parentHash: parent, haveParent: true},
			entry:      ledgerHashEntry{hash: hash, parentHash: parent, haveParent: true},
			parent:     ledgerHashEntry{hash: parent},
			haveParent: true,
		},
		{
			name: "no agreed parent withdraws peer linkage",
			setup: func(v *networkView) {
				v.RecordSeqHash(seq, hash, parent, true, seqHashSourcePeer, seq)
			},
			vote:       peerSeqHashVote{seq: seq, hash: hash, peerID: 2},
			entry:      ledgerHashEntry{hash: hash},
			parent:     ledgerHashEntry{hash: parent},
			haveParent: true,
		},
		{
			name: "split parent drops peer-seeded parent",
			setup: func(v *networkView) {
				v.RecordSeqHash(seq, hash, parent, true, seqHashSourcePeer, seq)
			},
			vote:  peerSeqHashVote{seq: seq, hash: hash, peerID: 2, splitParent: true},
			entry: ledgerHashEntry{hash: hash},
		},
		{
			name: "split parent keeps validated parent",
			setup: func(v *networkView) {
				v.RecordSeqHash(seq-1, parent, [32]byte{}, false, seqHashSourceValidation, 0)
			},
			vote:       peerSeqHashVote{seq: seq, hash: hash, peerID: 2, splitParent: true},
			entry:      ledgerHashEntry{hash: hash},
			parent:     ledgerHashEntry{hash: parent, source: seqHashSourceValidation},
			haveParent: true,
		},
		{
			name: "acquired parent link survives",
			setup: func(v *networkView) {
				v.RecordSeqHash(seq, hash, parent, true, seqHashSourceAcquired, seq)
			},
			vote:       peerSeqHashVote{seq: seq, hash: hash, peerID: 2},
			entry:      ledgerHashEntry{hash: hash, parentHash: parent, haveParent: true, source: seqHashSourceAcquired, parentFrom: seqHashSourceAcquired},
			parent:     ledgerHashEntry{hash: parent, source: seqHashSourceAcquired},
			haveParent: true,
		},
		{
			name:   "preferred vote moves peer target",
			setup:  func(v *networkView) { v.setTarget(catchupTarget{seq: seq, hash: other, peerID: 9}) },
			vote:   peerSeqHashVote{seq: seq, hash: hash, peerID: 2, preferred: true},
			entry:  ledgerHashEntry{hash: hash},
			target: catchupTarget{seq: seq, hash: hash, peerID: 2},
		},
		{
			name: "vote for a ledger acquired at another sequence is ignored",
			setup: func(v *networkView) {
				v.RecordSeqHash(seq-2, hash, [32]byte{}, false, seqHashSourceAcquired, seq)
				v.RecordSeqHash(seq, other, [32]byte{}, false, seqHashSourcePeer, seq)
				v.setTarget(catchupTarget{seq: seq, hash: other, peerID: 9})
			},
			vote:   peerSeqHashVote{seq: seq, hash: hash, peerID: 2, preferred: true},
			entry:  ledgerHashEntry{hash: other},
			target: catchupTarget{seq: seq, hash: other, peerID: 9},
		},
		{
			name:   "unpreferred vote keeps peer target",
			setup:  func(v *networkView) { v.setTarget(catchupTarget{seq: seq, hash: other, peerID: 9}) },
			vote:   peerSeqHashVote{seq: seq, hash: hash, peerID: 2},
			entry:  ledgerHashEntry{hash: hash},
			target: catchupTarget{seq: seq, hash: other, peerID: 9},
		},
		{
			name: "preferred vote keeps trusted target",
			setup: func(v *networkView) {
				v.setTarget(catchupTarget{seq: seq, hash: other, peerID: 9, source: catchupSourceQuorum})
			},
			vote:   peerSeqHashVote{seq: seq, hash: hash, peerID: 2, preferred: true},
			entry:  ledgerHashEntry{hash: hash},
			target: catchupTarget{seq: seq, hash: other, peerID: 9, source: catchupSourceQuorum},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := newNetworkView()
			if tc.setup != nil {
				tc.setup(v)
			}
			v.Reconcile(tc.vote, seq)
			entry, ok := v.SeqHash(seq)
			require.True(t, ok)
			assert.Equal(t, tc.entry, entry)
			parentEntry, ok := v.SeqHash(seq - 1)
			assert.Equal(t, tc.haveParent, ok)
			assert.Equal(t, tc.parent, parentEntry)
			assert.Equal(t, tc.target, v.Target())
		})
	}
}

func TestNetworkViewCommitHeaderChain(t *testing.T) {
	const base = uint32(100)
	hashes := [][32]byte{{0xa0}, {0xa1}, {0xa2}, {0xa3}}
	chain := make([]header.LedgerHeader, 0, 3)
	for i := 1; i < len(hashes); i++ {
		chain = append(chain, header.LedgerHeader{LedgerIndex: base + uint32(i), Hash: hashes[i], ParentHash: hashes[i-1]})
	}
	tip := base + uint32(len(chain))
	want := catchupTarget{seq: tip, hash: hashes[len(chain)], source: catchupSourceQuorum}
	tests := []struct {
		name      string
		target    catchupTarget
		want      catchupTarget
		evidence  func(v *networkView)
		anchor    uint32
		trusted   bool
		committed bool
	}{
		{name: "trusted target", target: want, want: want, trusted: true, committed: true},
		{
			name:    "target advanced",
			target:  catchupTarget{seq: tip + 5, hash: [32]byte{0xee}, source: catchupSourceQuorum},
			want:    want,
			trusted: true, committed: true,
		},
		{name: "target withdrawn", want: want},
		{name: "peer target", target: catchupTarget{seq: tip, hash: want.hash}, want: want},
		{
			name:   "same sequence other hash",
			target: catchupTarget{seq: tip, hash: [32]byte{0xee}, source: catchupSourceQuorum},
			want:   want,
		},
		{name: "target regressed", target: catchupTarget{seq: tip - 1, hash: hashes[2], source: catchupSourceQuorum}, want: want},
		{name: "validation walk", target: want, want: catchupTarget{seq: tip, hash: want.hash, source: catchupSourceValidation}},
		{
			name:   "validated hash conflict",
			target: want, want: want, trusted: true,
			evidence: func(v *networkView) {
				v.RecordSeqHash(tip, [32]byte{0xee}, [32]byte{}, false, seqHashSourceValidation, 0)
			},
		},
		{
			name:   "validated parent conflict",
			target: want, want: want, trusted: true,
			evidence: func(v *networkView) {
				v.RecordSeqHash(base+2, hashes[2], [32]byte{0xee}, true, seqHashSourceValidation, 0)
				v.RecordSeqHash(base+1, hashes[1], [32]byte{}, false, seqHashSourceQuorum, 0)
			},
		},
		{
			name:   "validated base conflict",
			target: want, want: want, trusted: true,
			evidence: func(v *networkView) {
				v.RecordSeqHash(base, [32]byte{0xee}, [32]byte{}, false, seqHashSourceValidation, 0)
			},
		},
		{name: "outside anchor window", target: want, want: want, anchor: tip + maxForwardDeltaGap + seqHashRetain, trusted: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := newNetworkView()
			v.setTarget(tc.target)
			if tc.evidence != nil {
				tc.evidence(v)
			}
			anchor := tc.anchor
			if anchor == 0 {
				anchor = base
			}
			_, before := v.seqHashSize()
			trusted, committed := v.CommitHeaderChain(tc.want, chain, anchor)
			assert.Equal(t, tc.trusted, trusted)
			assert.Equal(t, tc.committed, committed)
			if !committed {
				_, after := v.seqHashSize()
				assert.Equal(t, before, after, "a rejected chain must publish nothing")
				return
			}
			baseEntry, ok := v.SeqHash(base)
			require.True(t, ok)
			assert.Equal(t, ledgerHashEntry{hash: hashes[0], source: seqHashSourceAcquired}, baseEntry)
			for _, h := range chain {
				entry, ok := v.SeqHash(h.LedgerIndex)
				require.True(t, ok)
				assert.Equal(t, ledgerHashEntry{
					hash: h.Hash, parentHash: h.ParentHash, haveParent: true,
					source: seqHashSourceAcquired, parentFrom: seqHashSourceAcquired,
				}, entry)
			}
			assert.True(t, v.Reaches(base, hashes[0], want.hash))
			assert.True(t, v.AcquiredChainReaches(base+1, hashes[1], tip, want.hash) == (tc.target == want))
		})
	}
}

func TestNetworkViewRecordTarget(t *testing.T) {
	hash, next := [32]byte{0xa1}, [32]byte{0xb1}
	peer := catchupTarget{seq: 10, hash: hash, peerID: 1}
	validated := catchupTarget{seq: 10, hash: hash, peerID: 1, source: catchupSourceValidation}
	quorum := catchupTarget{seq: 10, hash: hash, peerID: 1, source: catchupSourceQuorum}
	tests := []struct {
		name       string
		current    catchupTarget
		seq        uint32
		hash       [32]byte
		peerID     uint64
		source     catchupTargetSource
		want       catchupTarget
		superseded bool
	}{
		{name: "peer raises peer", current: peer, seq: 11, hash: next, peerID: 2, want: catchupTarget{seq: 11, hash: next, peerID: 2}},
		{name: "peer replaces same sequence", current: peer, seq: 10, hash: next, peerID: 2, want: catchupTarget{seq: 10, hash: next, peerID: 2}},
		{name: "peer cannot lower", current: peer, seq: 9, hash: next, peerID: 2, want: peer},
		{
			name: "peer refreshes trusted peer", current: quorum, seq: 10, hash: hash, peerID: 2,
			want: catchupTarget{seq: 10, hash: hash, peerID: 2, source: catchupSourceQuorum},
		},
		{name: "peer cannot move trusted", current: validated, seq: 11, hash: next, peerID: 2, want: validated},
		{
			name: "validation replaces lower peer", current: catchupTarget{seq: 20, hash: next, peerID: 2},
			seq: 10, hash: hash, source: catchupSourceValidation,
			want: catchupTarget{seq: 10, hash: hash, source: catchupSourceValidation},
		},
		{name: "validation cannot lower trusted", current: quorum, seq: 9, hash: next, source: catchupSourceValidation, want: quorum},
		{name: "validation cannot swap same sequence", current: quorum, seq: 10, hash: next, source: catchupSourceValidation, want: quorum},
		{
			name: "quorum swaps same sequence", current: quorum, seq: 10, hash: next, peerID: 3, source: catchupSourceQuorum,
			want: catchupTarget{seq: 10, hash: next, peerID: 3, source: catchupSourceQuorum}, superseded: true,
		},
		{name: "quorum upgrade keeps known peer", current: validated, seq: 10, hash: hash, source: catchupSourceQuorum, want: quorum},
		{
			name: "higher validation supersedes", current: quorum, seq: 11, hash: next, source: catchupSourceValidation,
			want: catchupTarget{seq: 11, hash: next, source: catchupSourceValidation}, superseded: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := newNetworkView()
			v.setTarget(tc.current)
			v.NotePeerStatusEvidence(0, tc.current.seq, tc.current.hash, time.Now())
			target, superseded := v.RecordTarget(tc.seq, tc.hash, tc.peerID, tc.source)
			assert.Equal(t, tc.want, target)
			assert.Equal(t, tc.want, v.Target())
			assert.Equal(t, tc.superseded, superseded)
			moved := tc.want.seq != tc.current.seq || tc.want.hash != tc.current.hash
			assert.Equal(t, tc.source == catchupSourcePeer || !moved, v.peerStatusEvidence,
				"a trusted target move must restart the status grace window")
		})
	}
}
