package peermanagement

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPeer_DispatchEvent_NonBlocking(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	events := make(chan Event, 1)
	var dropped atomic.Uint64
	peer := newPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, peerIntake{events: events, droppedEvents: &dropped})

	peer.dispatchEvent(Event{Type: EventMessageReceived, PeerID: 1})
	assert.Equal(t, uint64(0), dropped.Load())

	for i := range 5 {
		done := make(chan struct{})
		go func() {
			peer.dispatchEvent(Event{Type: EventMessageReceived, PeerID: 1})
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(progressTimeout):
			t.Fatalf("dispatchEvent blocked on full channel (iter %d)", i)
		}
	}
	assert.Equal(t, uint64(5), dropped.Load())
}

// Nil counter must still not block on a full channel.
func TestPeer_DispatchEvent_NilCounter(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	events := make(chan Event, 1)
	peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, events)
	peer.dispatchEvent(Event{Type: EventMessageReceived, PeerID: 1})

	done := make(chan struct{})
	go func() {
		peer.dispatchEvent(Event{Type: EventMessageReceived, PeerID: 1})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("dispatchEvent blocked with nil counter on full channel")
	}
}

// Nil events channel must silently discard rather than panic.
func TestPeer_DispatchEvent_NilChannel(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	peer := NewPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, nil)
	peer.dispatchEvent(Event{Type: EventMessageReceived, PeerID: 1})
}

func TestProposalOffsetAtDispatch(t *testing.T) {
	for _, initial := range []time.Duration{0, -3 * time.Second, time.Second} {
		offset := initial
		o := &Overlay{consensusEvents: make(chan Event, 1)}
		o.SetProposalOffset(func() time.Duration { return offset })
		p := newPeer(1, Endpoint{}, false, nil, o.peerIntake())
		require.True(t, p.dispatchEvent(Event{Type: EventMessageReceived, MessageType: message.TypeProposeLedger}))
		offset += time.Second
		event := <-o.consensusEvents
		require.False(t, event.ReceivedAt.IsZero())
		for _, msg := range []*InboundMessage{event.retainedInboundMessage(), event.inboundMessage()} {
			require.Equal(t, event.ReceivedAt, msg.ReceivedAt)
			require.Equal(t, event.ReceivedAt.Add(initial), msg.ProposalTime)
			require.NoError(t, msg.Close())
		}
	}
}

func TestPeer_DispatchEventCarriesIngressMetadata(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id, err := NewIdentity()
		require.NoError(t, err)

		events := make(chan Event, 1)
		acquisition := make(chan Event, 1)
		peer := newPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, peerIntake{events: events, acquisitionEvents: acquisition})

		require.True(t, peer.dispatchEvent(Event{
			Type:        EventMessageReceived,
			PeerID:      1,
			MessageType: message.TypeLedgerData,
			WireSize:    1,
		}))

		started := time.Now()
		done := make(chan bool, 1)
		go func() {
			done <- peer.dispatchEvent(Event{
				Type:        EventMessageReceived,
				PeerID:      1,
				MessageType: message.TypeLedgerData,
				Payload:     []byte{1, 2, 3},
				WireSize:    17,
			})
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("acquisition dispatch did not apply backpressure")
		default:
		}
		time.Sleep(time.Nanosecond)
		released := time.Now()
		<-acquisition
		synctest.Wait()
		require.True(t, <-done)
		event := <-acquisition
		require.False(t, event.ReceivedAt.IsZero())
		assert.False(t, event.ReceivedAt.Before(started))
		assert.True(t, event.ReceivedAt.Before(released))

		retained := event.retainedInboundMessage()
		assert.Equal(t, uint64(17), retained.WireSize)
		assert.Equal(t, event.ReceivedAt, retained.ReceivedAt)
		assert.Equal(t, []byte{1, 2, 3}, retained.Payload)
		assert.NoError(t, retained.Close())

		inbound := event.inboundMessage()
		assert.Equal(t, uint64(17), inbound.WireSize)
		assert.Equal(t, event.ReceivedAt, inbound.ReceivedAt)
		assert.Equal(t, []byte{1, 2, 3}, inbound.Payload)
		assert.NoError(t, inbound.Close())
	})
}

func TestPeer_DispatchEvent_BackpressuresAcquisitionSeparately(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	events := make(chan Event, 1)
	events <- Event{Type: EventMessageReceived, MessageType: message.TypeValidation}
	acquisition := make(chan Event, 1)
	peer := newPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, peerIntake{events: events, acquisitionEvents: acquisition})

	first := Event{Type: EventMessageReceived, MessageType: message.TypeLedgerData}
	require.True(t, peer.dispatchEvent(first))
	done := make(chan bool, 1)
	go func() { done <- peer.dispatchEvent(first) }()
	select {
	case <-done:
		t.Fatal("full acquisition lane did not apply backpressure")
	case <-time.After(20 * time.Millisecond):
	}
	<-acquisition
	select {
	case delivered := <-done:
		require.True(t, delivered)
	case <-time.After(progressTimeout):
		t.Fatal("acquisition dispatch did not resume")
	}
}

func TestPeer_DispatchEvent_BackpressuresConsensusSeparately(t *testing.T) {
	for _, msgType := range []message.MessageType{
		message.TypeProposeLedger,
		message.TypeValidation,
		message.TypeValidatorListCollection,
	} {
		t.Run(msgType.String(), func(t *testing.T) {
			id, err := NewIdentity()
			require.NoError(t, err)
			events := make(chan Event, 1)
			consensus := make(chan Event, 1)
			peer := newPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, peerIntake{events: events, consensusEvents: consensus})

			evt := Event{Type: EventMessageReceived, MessageType: msgType}
			require.True(t, peer.dispatchEvent(evt))
			done := make(chan bool, 1)
			go func() { done <- peer.dispatchEvent(evt) }()
			select {
			case <-done:
				t.Fatal("full consensus lane did not apply backpressure")
			case <-time.After(20 * time.Millisecond):
			}

			<-consensus
			select {
			case delivered := <-done:
				require.True(t, delivered)
			case <-time.After(progressTimeout):
				t.Fatal("consensus dispatch did not resume")
			}
			assert.Empty(t, events)
		})
	}
}

func TestPeer_DispatchEvent_BackpressuresConsensusControlSeparately(t *testing.T) {
	for _, msgType := range []message.MessageType{
		message.TypeStatusChange,
		message.TypeHaveSet,
	} {
		t.Run(msgType.String(), func(t *testing.T) {
			id, err := NewIdentity()
			require.NoError(t, err)
			events := make(chan Event, 1)
			control := make(chan Event, 1)
			peer := newPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, peerIntake{events: events, consensusControlEvents: control})

			evt := Event{Type: EventMessageReceived, MessageType: msgType}
			require.True(t, peer.dispatchEvent(evt))
			done := make(chan bool, 1)
			go func() { done <- peer.dispatchEvent(evt) }()
			select {
			case <-done:
				t.Fatal("full consensus control lane did not apply backpressure")
			case <-time.After(20 * time.Millisecond):
			}

			<-control
			select {
			case delivered := <-done:
				require.True(t, delivered)
			case <-time.After(progressTimeout):
				t.Fatal("consensus control dispatch did not resume")
			}
			assert.Empty(t, events)
		})
	}
}

func TestPeer_DispatchEvent_ConsensusBackpressureReleasesOnClose(t *testing.T) {
	tests := []struct {
		name    string
		msgType message.MessageType
		intake  func(chan<- Event) peerIntake
	}{
		{"priority", message.TypeValidation, func(lane chan<- Event) peerIntake { return peerIntake{consensusEvents: lane} }},
		{"control", message.TypeStatusChange, func(lane chan<- Event) peerIntake { return peerIntake{consensusControlEvents: lane} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, err := NewIdentity()
			require.NoError(t, err)
			lane := make(chan Event, 1)
			intake := tc.intake(lane)
			intake.events = make(chan Event, 1)
			peer := newPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, intake)
			evt := Event{Type: EventMessageReceived, MessageType: tc.msgType}
			require.True(t, peer.dispatchEvent(evt))

			done := make(chan bool, 1)
			go func() { done <- peer.dispatchEvent(evt) }()
			select {
			case <-done:
				t.Fatal("full consensus lane did not apply backpressure")
			case <-time.After(20 * time.Millisecond):
			}
			require.NoError(t, peer.Close())
			select {
			case delivered := <-done:
				assert.False(t, delivered)
			case <-time.After(progressTimeout):
				t.Fatal("consensus dispatch did not release when the peer closed")
			}
			assert.Len(t, lane, 1)
		})
	}
}

func TestConsensusMessageClassification(t *testing.T) {
	for _, msgType := range []message.MessageType{
		message.TypeProposeLedger,
		message.TypeValidation,
		message.TypeValidatorListCollection,
	} {
		assert.Equal(t, laneConsensus, describeMessage(msgType).lane, msgType.String())
		assert.Equal(t, routeConsensus, describeMessage(msgType).route, msgType.String())
	}
	for _, msgType := range []message.MessageType{
		message.TypeStatusChange,
		message.TypeHaveSet,
	} {
		assert.Equal(t, laneConsensusControl, describeMessage(msgType).lane, msgType.String())
		assert.Equal(t, routeConsensusControl, describeMessage(msgType).route, msgType.String())
	}
	for _, msgType := range []message.MessageType{
		message.TypeGetLedger,
		message.TypeTransaction,
		message.TypeLedgerData,
	} {
		assert.NotContains(t, []inboundLane{laneConsensus, laneConsensusControl}, describeMessage(msgType).lane, msgType.String())
		assert.NotContains(t, []overlayRoute{routeConsensus, routeConsensusControl}, describeMessage(msgType).route, msgType.String())
	}
}

func TestConsensusPriorityLanePreservesValidatorListValidationOrder(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	o := &Overlay{
		consensusEvents:   make(chan Event, 2),
		consensusMessages: make(chan *InboundMessage, 2),
		stopCh:            make(chan struct{}),
	}
	peer := newPeer(PeerID(1), Endpoint{Host: "127.0.0.1", Port: 1}, false, id, peerIntake{events: make(chan Event, 1), consensusEvents: o.consensusEvents})

	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan error, 1)
	go func() { loopDone <- o.consensusEventLoop(ctx) }()

	require.True(t, peer.dispatchEvent(Event{
		Type:        EventMessageReceived,
		PeerID:      PeerID(1),
		MessageType: message.TypeValidatorListCollection,
		Payload:     []byte{0x01},
	}))
	require.True(t, peer.dispatchEvent(Event{
		Type:        EventMessageReceived,
		PeerID:      PeerID(1),
		MessageType: message.TypeValidation,
		Payload:     []byte{0x02},
	}))

	first := <-o.consensusMessages
	second := <-o.consensusMessages
	assert.Equal(t, message.TypeValidatorListCollection, first.Type)
	assert.Equal(t, []byte{0x01}, first.Payload)
	assert.Equal(t, message.TypeValidation, second.Type)
	assert.Equal(t, []byte{0x02}, second.Payload)

	cancel()
	select {
	case <-loopDone:
	case <-time.After(progressTimeout):
		t.Fatal("consensus event loop did not stop")
	}
}

// Overlay-side dispatchLifecycle delivers lifecycle events on a dedicated
// channel with blocking sends (finding 4) so a message burst can never
// drop a disconnect. A buffered slot accepts a send without a consumer;
// closing stopCh releases a send blocked on a full channel during
// shutdown so a run-watcher goroutine can't wedge.
func TestOverlay_DispatchLifecycle(t *testing.T) {
	o := &Overlay{
		lifecycle: make(chan Event, 1),
		stopCh:    make(chan struct{}),
	}

	// The buffered slot accepts the first send without a consumer.
	o.dispatchLifecycle(Event{Type: EventPeerConnected, PeerID: 1})
	got := <-o.lifecycle
	assert.Equal(t, EventPeerConnected, got.Type)

	// Fill the buffer, then a further send blocks until stopCh is closed.
	o.dispatchLifecycle(Event{Type: EventPeerConnected, PeerID: 1})
	close(o.stopCh)
	done := make(chan struct{})
	go func() {
		o.dispatchLifecycle(Event{Type: EventPeerDisconnected, PeerID: 2})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("dispatchLifecycle did not release on stopCh close during shutdown")
	}
}
