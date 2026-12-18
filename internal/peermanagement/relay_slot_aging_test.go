package peermanagement

import (
	"testing"
	"time"
)

func newSelectedRelaySlot(t *testing.T, validator []byte, n int, mock *mockSquelchCallback) (*Relay, *ValidatorSlot, []PeerID) {
	t.Helper()
	relay := NewRelay(&Config{EnableVPReduceRelay: true, Clock: time.Now}, mock.callback, nil)
	relay.startTime = time.Now().Add(-WaitOnBootup - time.Minute)

	for id := 1; id <= n; id++ {
		relay.OnMessage(validator, PeerID(id))
	}
	for range MaxMessageThreshold + 1 {
		for id := 1; id <= n; id++ {
			relay.OnMessage(validator, PeerID(id))
		}
	}

	relay.mu.RLock()
	slot := relay.slots[string(validator)]
	relay.mu.RUnlock()
	if slot == nil {
		t.Fatal("no slot created")
	}

	slot.mu.RLock()
	defer slot.mu.RUnlock()
	if slot.state != RelaySlotSelected {
		t.Fatalf("slot state = %v, want selected", slot.state)
	}
	var squelched []PeerID
	for id, p := range slot.peers {
		if p.State == RelayPeerSquelched {
			squelched = append(squelched, id)
		}
	}
	if len(squelched) != n-MaxSelectedPeers {
		t.Fatalf("squelched %d peers, want %d", len(squelched), n-MaxSelectedPeers)
	}
	return relay, slot, squelched
}

func TestRelay_DeleteIdlePeers_ErasesSlotAfterLastSelectionAges(t *testing.T) {
	validator := []byte("validator-slot-aging")
	mock := newMockSquelchCallback()
	relay, slot, _ := newSelectedRelaySlot(t, validator, MaxSelectedPeers+1, mock)

	slot.mu.Lock()
	slot.lastSelected = time.Now().Add(-2*MaxUnsquelchExpireDefault - time.Second)
	var selected PeerID
	for id, p := range slot.peers {
		if p.State == RelayPeerSelected {
			selected = id
			break
		}
	}
	slot.mu.Unlock()

	relay.RemovePeer(selected)
	relay.deleteIdlePeers(time.Now())

	relay.mu.RLock()
	_, kept := relay.slots[string(validator)]
	relay.mu.RUnlock()
	if kept {
		t.Fatal("slot whose last selection is older than MaxUnsquelchExpireDefault was kept")
	}

	mock.mu.Lock()
	mock.squelched = make(map[PeerID]time.Duration)
	mock.mu.Unlock()
	peers := []PeerID{}
	for id := 1; id <= MaxSelectedPeers+2; id++ {
		if PeerID(id) != selected {
			peers = append(peers, PeerID(id))
		}
	}
	for _, id := range peers {
		relay.OnMessage(validator, id)
	}
	for range MaxMessageThreshold + 1 {
		for _, id := range peers {
			relay.OnMessage(validator, id)
		}
	}
	mock.mu.Lock()
	got := len(mock.squelched)
	mock.mu.Unlock()
	if got != len(peers)-MaxSelectedPeers {
		t.Fatalf("new selection squelched %d peers, want %d", got, len(peers)-MaxSelectedPeers)
	}
}

func TestRelay_DeleteIdlePeers_KeepsIdleSquelchedPeerForUnsquelch(t *testing.T) {
	validator := []byte("validator-idle-squelched")
	mock := newMockSquelchCallback()
	relay, slot, squelched := newSelectedRelaySlot(t, validator, MaxSelectedPeers+1, mock)
	quiet := squelched[0]

	sweep := time.Now().Add(Idled + time.Second)
	slot.mu.Lock()
	var selected PeerID
	for id, p := range slot.peers {
		if p.State == RelayPeerSelected {
			p.LastMessage = sweep
			selected = id
		}
	}
	slot.mu.Unlock()

	relay.deleteIdlePeers(sweep)

	slot.mu.RLock()
	p, ok := slot.peers[quiet]
	slot.mu.RUnlock()
	if !ok {
		t.Fatal("idle squelched peer was erased from the slot")
	}
	if p.State != RelayPeerSquelched {
		t.Fatalf("idle squelched peer state = %v, want squelched", p.State)
	}

	relay.RemovePeer(selected)

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.unsquelched) != 1 || mock.unsquelched[0] != quiet {
		t.Fatalf("unsquelched %v, want [%v]", mock.unsquelched, quiet)
	}
}

func TestRelay_DeleteIdlePeers_IdleSelectedPeerUnsquelches(t *testing.T) {
	mock := newMockSquelchCallback()
	relay, slot, squelched := newSelectedRelaySlot(t, []byte("validator-idle-selected"), MaxSelectedPeers+1, mock)

	relay.deleteIdlePeers(time.Now().Add(Idled + time.Second))

	slot.mu.RLock()
	state := slot.state
	slot.mu.RUnlock()
	if state != RelaySlotCounting {
		t.Fatalf("slot state = %v, want counting", state)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.unsquelched) != 1 || mock.unsquelched[0] != squelched[0] {
		t.Fatalf("unsquelched %v, want [%v]", mock.unsquelched, squelched[0])
	}
}
