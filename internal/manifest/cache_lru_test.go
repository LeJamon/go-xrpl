package manifest

import (
	"slices"
	"testing"
	"time"
)

func syntheticCache(now time.Time, maxUntrusted int) *Cache {
	return &Cache{
		byMaster:          make(map[[33]byte]Manifest),
		untrustedMasters:  make(map[[33]byte]struct{}),
		untrustedStates:   make(map[[33]byte]untrustedState),
		recentValidators:  make(map[[33]byte]time.Time),
		signingToMaster:   make(map[[33]byte][33]byte),
		subscribers:       make(map[uint64]func(*Manifest)),
		maxUntrustedCount: maxUntrusted,
		clock:             func() time.Time { return now },
	}
}

func syntheticKey(value byte) [33]byte {
	var key [33]byte
	key[0] = value
	return key
}

func addSyntheticState(cache *Cache, master, signing [33]byte, state untrustedState) {
	cache.untrustedMasters[master] = struct{}{}
	cache.untrustedStates[master] = state
	cache.signingToMaster[signing] = master
}

func TestNoteKeyUseRefreshesProbationKeyBeforeDueSweep(t *testing.T) {
	now := time.Unix(1000, 0)
	cache := syntheticCache(now, 1)
	cache.lastSweep = now.Add(-time.Second)
	lastSweep := cache.lastSweep

	activeMaster := syntheticKey(1)
	activeSigning := syntheticKey(2)
	active := untrustedState{
		tier:       Probation,
		lastUse:    now.Add(-untrustedSweepMinInterval - time.Second),
		lastPlaced: now.Add(-untrustedSweepMinInterval - time.Second),
	}
	addSyntheticState(cache, activeMaster, activeSigning, active)
	cache.probationOrder = append(cache.probationOrder, activeMaster)
	cache.liveUntrusted = cache.maxUntrustedCount

	if got := cache.NoteKeyUse(activeSigning); got != nil {
		t.Fatalf("full live tier unexpectedly promoted probation key: %x", got)
	}
	state, ok := cache.untrustedStates[activeMaster]
	if !ok || state.tier != Probation {
		t.Fatalf("active key tier = %v/%v, want probation/present", state.tier, ok)
	}
	if !state.lastPlaced.Equal(now) {
		t.Fatalf("active key lastPlaced = %v, want %v", state.lastPlaced, now)
	}
	if !cache.lastSweep.Equal(lastSweep) {
		t.Fatalf("refresh swept cache: got %v want %v", cache.lastSweep, lastSweep)
	}
}

func TestNoteKeyUseProtectsProbationKeyDuringSweepTrim(t *testing.T) {
	now := time.Unix(2000, 0)
	cache := syntheticCache(now, 1)
	cache.lastSweep = now.Add(-untrustedSweepMinInterval)

	liveMaster := syntheticKey(1)
	liveSigning := syntheticKey(2)
	addSyntheticState(cache, liveMaster, liveSigning, untrustedState{
		tier:       Live,
		lastUse:    now.Add(-livenessWindow),
		lastPlaced: now.Add(-livenessWindow),
	})
	cache.liveUntrusted = 1

	activeMaster := syntheticKey(3)
	activeSigning := syntheticKey(4)
	addSyntheticState(cache, activeMaster, activeSigning, untrustedState{
		tier:       Probation,
		lastUse:    now.Add(-2 * untrustedSweepMinInterval),
		lastPlaced: now.Add(-2 * untrustedSweepMinInterval),
	})
	cache.probationOrder = append(cache.probationOrder, activeMaster)
	for i := byte(5); i <= 7; i++ {
		master := syntheticKey(i)
		signing := syntheticKey(i + 10)
		addSyntheticState(cache, master, signing, untrustedState{
			tier:       Probation,
			lastUse:    now.Add(-time.Second),
			lastPlaced: now.Add(-time.Second),
		})
		cache.probationOrder = append(cache.probationOrder, master)
	}

	cache.NoteKeyUse(activeSigning)
	state, ok := cache.untrustedStates[activeMaster]
	if !ok {
		t.Fatal("active probation key was evicted while its validation was processed")
	}
	if tier := state.tier; tier != Live {
		t.Fatalf("active key tier = %v, want live", tier)
	}
}

func TestNoteKeyUseDoesNotSweepLiveKey(t *testing.T) {
	now := time.Unix(3000, 0)
	cache := syntheticCache(now, 1)
	cache.lastSweep = now.Add(-untrustedSweepMinInterval)

	master := syntheticKey(1)
	signing := syntheticKey(2)
	addSyntheticState(cache, master, signing, untrustedState{
		tier:    Live,
		lastUse: now.Add(-livenessWindow),
	})
	cache.liveUntrusted = 1
	lastSweep := cache.lastSweep

	if got := cache.NoteKeyUse(signing); got != nil {
		t.Fatalf("live key unexpectedly released a relay image: %x", got)
	}
	if cache.untrustedStates[master].tier != Live {
		t.Fatal("live key was demoted during its validation")
	}
	if !cache.lastSweep.Equal(lastSweep) {
		t.Fatalf("live validation swept cache: got %v want %v", cache.lastSweep, lastSweep)
	}
}

func TestSweepMergesDemotionsByLastUse(t *testing.T) {
	now := time.Unix(5000, 0)
	cache := syntheticCache(now, 4)
	cutoff := now.Add(-livenessWindow)
	first, second, demoted := syntheticKey(3), syntheticKey(2), syntheticKey(1)
	cache.probationOrder = append(cache.probationOrder, first, second)
	cache.untrustedStates[first] = untrustedState{tier: Probation, lastPlaced: cutoff.Add(-time.Minute), lastUse: cutoff.Add(time.Second)}
	cache.untrustedStates[second] = untrustedState{tier: Probation, lastPlaced: cutoff, lastUse: cutoff}
	cache.untrustedStates[demoted] = untrustedState{tier: Live, lastUse: cutoff}
	cache.liveUntrusted = 1

	cache.sweepLiveLocked(now)
	if want := [][33]byte{demoted, first, second}; !slices.Equal(cache.probationOrder, want) {
		t.Fatalf("probation order = %v, want %v", cache.probationOrder, want)
	}
}
