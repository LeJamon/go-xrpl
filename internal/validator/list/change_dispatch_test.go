package list

import (
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/stretchr/testify/require"
)

func TestChangeDispatcherReentryPanicAndOrder(t *testing.T) {
	var d changeDispatcher
	var mu sync.Mutex
	var order []int
	var agg Aggregator
	agg.logger = slog.Default()
	for i := 1; i <= 3; i++ {
		d.enqueue(changeEvent{callback: func(_ []consensus.NodeID, _ [][33]byte) {
			if i == 1 {
				_ = agg.PublisherCount()
				panic("test panic")
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
		}})
	}
	d.drain(agg.logger)
	if got, want := order, []int{2, 3}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("callback order after panic: got %v want %v", got, want)
	}
}

func TestChangeDispatcherSlowCallbackDoesNotBlockAggregator(t *testing.T) {
	agg := &Aggregator{}
	entered := make(chan struct{})
	release := make(chan struct{})
	agg.changes.enqueue(changeEvent{callback: func(_ []consensus.NodeID, _ [][33]byte) {
		close(entered)
		<-release
	}})
	done := make(chan struct{})
	go func() {
		agg.dispatchChanges()
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("callback did not start")
	}
	snapshotDone := make(chan struct{})
	go func() {
		_ = agg.PublisherCount()
		close(snapshotDone)
	}()
	select {
	case <-snapshotDone:
	case <-time.After(time.Second):
		t.Fatal("aggregator method blocked behind callback")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("dispatcher did not finish")
	}
}

func TestPublisherListingsFollowQueuedTrustChanges(t *testing.T) {
	first, second := PublisherKey{0xed, 1}, PublisherKey{0xed, 2}
	agg, err := New(Config{PublisherKeys: []PublisherKey{first, second}, Threshold: 2})
	require.NoError(t, err)
	old, current, extra := [33]byte{0xed, 3}, [33]byte{0xed, 4}, [33]byte{0xed, 5}
	type membership struct{ trusted, listed [][33]byte }
	var snapshots []membership
	entered, release := make(chan struct{}), make(chan struct{})
	agg.OnMembershipChange(func(_ []consensus.NodeID, trusted, listed [][33]byte) func() {
		if len(snapshots) == 0 {
			close(entered)
			<-release
		}
		snapshots = append(snapshots, membership{trusted, listed})
		return nil
	})
	update := func(key [33]byte, others ...[33]byte) {
		agg.mu.Lock()
		defer agg.mu.Unlock()
		agg.state[first].Status, agg.state[second].Status = StatusAvailable, StatusAvailable
		agg.state[first].Validators = append([][33]byte{key}, others...)
		agg.state[second].Validators = [][33]byte{key}
		agg.recomputeAndEmitLocked()
	}
	update(old)
	agg.dispatchChangesAsync()
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("initial membership callback did not start")
	}
	update(current)
	update(current, extra)
	close(release)
	agg.dispatchChangesAndWait()

	require.Len(t, snapshots, 3)
	require.Equal(t, membership{[][33]byte{old}, [][33]byte{old}}, snapshots[0])
	require.Equal(t, membership{[][33]byte{current}, [][33]byte{current}}, snapshots[1])
	require.Equal(t, [][33]byte{current}, snapshots[2].trusted)
	require.ElementsMatch(t, [][33]byte{current, extra}, snapshots[2].listed)
}

func TestChangeDispatcherDrainAndWaitIncludesActiveDrainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agg := &Aggregator{}
		release := make(chan struct{})
		agg.changes.enqueue(changeEvent{callback: func(_ []consensus.NodeID, _ [][33]byte) {
			<-release
		}})
		agg.dispatchChangesAsync()
		synctest.Wait()

		delivered := false
		agg.changes.enqueue(changeEvent{callback: func(_ []consensus.NodeID, _ [][33]byte) {
			delivered = true
		}})
		done := make(chan struct{})
		go func() {
			agg.dispatchChangesAndWait()
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("refresh returned while the previous callback was blocked")
		default:
		}
		close(release)
		<-done
		if !delivered {
			t.Fatal("refresh returned before the queued callback ran")
		}
	})
}

func TestChangeDispatcherRetainsPayloadAndClonesDelivery(t *testing.T) {
	var d changeDispatcher
	got := make(chan [33]byte, 1)
	var key [33]byte
	key[0] = 1
	validators := []consensus.NodeID{{1}}
	masters := [][33]byte{key}
	d.enqueue(changeEvent{callback: func(v []consensus.NodeID, m [][33]byte) {
		v[0][0] = 9
		got <- m[0]
	}, validators: validators, masterKeys: masters})
	validators[0][0] = 8
	masters[0][0] = 7
	d.drain(nil)
	if gotKey := <-got; gotKey[0] != 1 {
		t.Fatalf("callback did not receive retained event payload: got %d", gotKey[0])
	}
	if validators[0][0] != 8 || masters[0][0] != 7 {
		t.Fatal("delivery mutation escaped event ownership")
	}
}
