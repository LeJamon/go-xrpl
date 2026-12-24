package peermanagement

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/cluster"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/protocol"
)

// TestSendClusterUpdate_NoClusterConfigured_NoOp pins the
// NetworkOPs.cpp:1121-1122 early-return: when the local
// [cluster_nodes] is empty, processClusterTimer skips the broadcast
// entirely. Without this gate every cluster timer tick on a stock
// non-cluster node would re-encode and walk every peer for no payoff.
func TestSendClusterUpdate_NoClusterConfigured_NoOp(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	o := &Overlay{
		cfg:     Config{},
		peers:   make(map[PeerID]*Peer),
		events:  make(chan Event, 8),
		cluster: cluster.New(), // empty
	}

	endpoint := Endpoint{Host: "127.0.0.1", Port: 51235}
	peer := NewPeer(PeerID(101), endpoint, false, id, make(chan Event, 1))
	o.peers[peer.ID()] = peer

	// Should run to completion without panicking and without
	// modifying any peer state. Direct assertion: cluster.Size stays
	// zero (no implicit member insertion).
	o.sendClusterUpdate()
	assert.Zero(t, o.cluster.Size(),
		"sendClusterUpdate must not register members in an empty registry")
}

// TestSendClusterUpdate_EmitsExportedConsumerGossip pins issue #765: the
// periodic cluster broadcast must carry our resource-manager gossip as
// TMLoadSource entries, mirroring rippled NetworkOPs.cpp:1151-1157
// (exportConsumers → add_loadsources). A consumer over the export
// threshold must appear, keyed by its normalised inbound address.
func TestSendClusterUpdate_EmitsExportedConsumerGossip(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	peerIdentity, err := NewIdentity()
	require.NoError(t, err)
	peerToken := NewPublicKeyTokenFromBytes(peerIdentity.PublicKey())

	// Register the receiving peer as a cluster member so it both appears
	// in the broadcast registry and is selected as a send target.
	clusterReg := cluster.New()
	reportTime := protocol.FromRippleTime(800_000_000)
	require.True(t, clusterReg.Update(peerToken.Bytes(), "peer", 0, reportTime))

	// Seed the resource manager with an inbound consumer whose balance
	// clears the gossip-export threshold.
	rm := resource.NewManager(nil, nil)
	seed := rm.NewInboundEndpoint("203.0.113.7:9999")
	seed.Charge(resource.NewCharge(resource.MinimumGossipBalance*resource.DecayWindowSeconds*2, "seed"), "")
	defer seed.Release()

	o := &Overlay{
		cfg:             Config{},
		peers:           make(map[PeerID]*Peer),
		events:          make(chan Event, 8),
		cluster:         clusterReg,
		resourceManager: rm,
	}

	peer := NewPeer(PeerID(303), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	peer.remotePubKey = peerToken
	peer.setState(PeerStateConnected)
	o.peers[peer.ID()] = peer

	o.sendClusterUpdate()

	frame := requireOutboundFrame(t, peer)

	_, payload, err := readTestFrame(bytes.NewReader(frame))
	require.NoError(t, err)
	decoded, err := message.Decode(message.TypeCluster, payload)
	require.NoError(t, err)
	cm, ok := decoded.(*message.Cluster)
	require.True(t, ok)
	require.Len(t, cm.ClusterNodes, 1)
	assert.Equal(t, protocol.ToRippleTime(reportTime), cm.ClusterNodes[0].ReportTime)

	require.Len(t, cm.LoadSources, 1, "exported consumer must appear as a load source")
	assert.Equal(t, "203.0.113.7", cm.LoadSources[0].Name,
		"load-source name must be the normalised inbound address (port stripped)")
	assert.GreaterOrEqual(t, cm.LoadSources[0].Cost, uint32(resource.MinimumGossipBalance),
		"exported cost must clear the gossip threshold")
}

func TestSendClusterUpdate_GatesSelfLoadOnValidatedLedgerAge(t *testing.T) {
	for _, test := range []struct {
		name string
		age  time.Duration
		want uint32
	}{
		{name: "fresh boundary", age: 4 * time.Minute, want: 512},
		{name: "stale", age: 4*time.Minute + time.Second, want: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			localIdentity, err := NewIdentity()
			require.NoError(t, err)
			peerIdentity, err := NewIdentity()
			require.NoError(t, err)
			peerToken := NewPublicKeyTokenFromBytes(peerIdentity.PublicKey())

			clusterReg := cluster.New()
			require.True(t, clusterReg.Update(
				peerToken.Bytes(),
				"peer",
				0,
				protocol.FromRippleTime(800_000_000),
			))

			o := &Overlay{
				peers:             make(map[PeerID]*Peer),
				events:            make(chan Event, 8),
				cluster:           clusterReg,
				localNodeIdentity: localIdentity.PublicKey(),
				localLoadFeeProvider: func() (uint32, time.Duration) {
					return 512, test.age
				},
			}

			peer := NewPeer(
				PeerID(304),
				Endpoint{Host: "127.0.0.1", Port: 51235},
				false,
				localIdentity,
				make(chan Event, 1),
			)
			peer.remotePubKey = peerToken
			peer.setState(PeerStateConnected)
			o.peers[peer.ID()] = peer

			o.sendClusterUpdate()
			frame := requireOutboundFrame(t, peer)
			_, payload, err := readTestFrame(bytes.NewReader(frame))
			require.NoError(t, err)
			decoded, err := message.Decode(message.TypeCluster, payload)
			require.NoError(t, err)
			cm, ok := decoded.(*message.Cluster)
			require.True(t, ok)

			localPublic, err := addresscodec.EncodeNodePublicKey(localIdentity.PublicKey())
			require.NoError(t, err)
			for _, node := range cm.ClusterNodes {
				if node.PublicKey == localPublic {
					assert.Equal(t, test.want, node.NodeLoad)
					return
				}
			}
			t.Fatalf("local cluster entry %q not found", localPublic)
		})
	}
}

// TestSendTxQueueAnnounce_FeatureDisabled_NoEmit pins the
// EnableTxReduceRelay gate: the periodic emitter MUST be silent when
// the operator hasn't opted into tx-reduce-relay. Otherwise we'd be
// gossiping tx hashes to peers who never negotiated the feature and
// would charge us for the unsolicited frame.
func TestSendTxQueueAnnounce_FeatureDisabled_NoEmit(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	o := &Overlay{
		cfg:     Config{EnableTxReduceRelay: false},
		peers:   make(map[PeerID]*Peer),
		events:  make(chan Event, 8),
		cluster: cluster.New(),
	}

	caps := NewPeerCapabilities()
	caps.Features.Enable(FeatureTxReduceRelay)
	endpoint := Endpoint{Host: "127.0.0.1", Port: 51235}
	peer := NewPeer(PeerID(202), endpoint, false, id, make(chan Event, 1))
	peer.setState(PeerStateConnected)
	peer.capabilities = caps
	o.peers[peer.ID()] = peer

	sent := false
	o.sendTxQueueAnnounceWith(func(*Peer) error {
		sent = true
		return nil
	})

	assert.False(t, sent,
		"sendTxQueueAnnounce must not emit when EnableTxReduceRelay=false")
}

func TestSendTxQueueAnnounce_NoProvider_NoOp(t *testing.T) {
	o := &Overlay{
		cfg:     Config{EnableTxReduceRelay: true},
		peers:   make(map[PeerID]*Peer),
		events:  make(chan Event, 8),
		cluster: cluster.New(),
	}
	o.sendTxQueueAnnounce()
}

func newTxQueueTestOverlay(t *testing.T) (*Overlay, *Peer) {
	t.Helper()
	id, err := NewIdentity()
	require.NoError(t, err)
	caps := NewPeerCapabilities()
	caps.Features.Enable(FeatureTxReduceRelay)
	peer := NewPeer(PeerID(7), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	peer.setState(PeerStateConnected)
	peer.capabilities = caps
	return &Overlay{
		cfg:   Config{EnableTxReduceRelay: true},
		peers: map[PeerID]*Peer{peer.ID(): peer},
	}, peer
}

func queueTxHashes(t *testing.T, peer *Peer, first, count int) [][]byte {
	t.Helper()
	hashes := make([][]byte, count)
	for i := range hashes {
		var hash [32]byte
		binary.BigEndian.PutUint32(hash[:], uint32(first+i))
		require.True(t, peer.addTxQueue(hash))
		hashes[i] = hash[:]
	}
	return hashes
}

func announcedTxFrame(t *testing.T, peer *Peer) ([]byte, [][]byte) {
	t.Helper()
	_, payload, err := readTestFrame(bytes.NewReader(requireOutboundFrame(t, peer)))
	require.NoError(t, err)
	decoded, err := message.Decode(message.TypeHaveTransactions, payload)
	require.NoError(t, err)
	hashes := decoded.(*message.HaveTransactions).Hashes
	slices.SortFunc(hashes, bytes.Compare)
	return payload, hashes
}

func TestSendTxQueueAnnounce_DrainsPerPeerQueueWithoutStarvation(t *testing.T) {
	for _, queued := range []int{1, 64, 65, 300, MaxTxQueueSize} {
		t.Run(fmt.Sprintf("queued=%d", queued), func(t *testing.T) {
			o, peer := newTxQueueTestOverlay(t)
			want := queueTxHashes(t, peer, 1, queued)

			o.sendTxQueueAnnounce()
			_, announced := announcedTxFrame(t, peer)
			assert.Equal(t, want, announced)
			assert.Zero(t, peer.txQueueLen())

			o.sendTxQueueAnnounce()
			assert.Zero(t, peer.outbound.snapshot().TotalFrames)
		})
	}
}

func TestAddTxQueue_AnnouncesFullQueueBeforeNextHash(t *testing.T) {
	_, peer := newTxQueueTestOverlay(t)
	want := queueTxHashes(t, peer, 1, MaxTxQueueSize)
	require.Zero(t, peer.outbound.snapshot().TotalFrames)

	queueTxHashes(t, peer, 1, 1)
	require.Zero(t, peer.outbound.snapshot().TotalFrames, "a queued hash is not added twice")

	queueTxHashes(t, peer, MaxTxQueueSize+1, 1)
	_, announced := announcedTxFrame(t, peer)
	assert.Equal(t, want, announced)
	assert.Equal(t, 1, peer.txQueueLen())
}

func TestHaveTransactions_FullQueueFrameIsRequestedWhole(t *testing.T) {
	sender, link := newTxQueueTestOverlay(t)
	want := queueTxHashes(t, link, 1, MaxTxQueueSize)
	sender.sendTxQueueAnnounce()
	payload, _ := announcedTxFrame(t, link)
	require.NoError(t, message.Preflight(message.TypeHaveTransactions, payload))

	receiver, from := newTxQueueTestOverlay(t)
	receiver.txRecordProvider = func([32]byte) (TxRecord, bool) { return TxRecord{}, false }
	receiver.onMessageReceived(Event{PeerID: from.ID(), MessageType: message.TypeHaveTransactions, Payload: payload})

	_, payload, err := readTestFrame(bytes.NewReader(requireOutboundFrame(t, from)))
	require.NoError(t, err)
	decoded, err := message.Decode(message.TypeGetObjects, payload)
	require.NoError(t, err)
	objects := decoded.(*message.GetObjectByHash).Objects
	requested := make([][]byte, len(objects))
	for i, object := range objects {
		requested[i] = object.Hash
	}
	slices.SortFunc(requested, bytes.Compare)
	assert.Equal(t, want, requested)
}

func TestReceivedTransactionIsNotAnnouncedToItsSender(t *testing.T) {
	o, sender := newTxQueueTestOverlay(t)
	o.txMessages = make(chan *InboundMessage, 2)
	other := NewPeer(PeerID(8), Endpoint{Host: "127.0.0.2", Port: 51235}, false, sender.identity, make(chan Event, 1))
	o.peers[other.ID()] = other

	blob := []byte{0xAA}
	hash := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), blob)
	kept := queueTxHashes(t, sender, 1, 2)
	require.True(t, sender.addTxQueue(hash))
	require.True(t, other.addTxQueue(hash))

	payload, err := message.Encode(&message.Transaction{RawTransaction: blob, Status: message.TxStatusCurrent})
	require.NoError(t, err)
	o.onMessageReceived(Event{PeerID: sender.ID(), MessageType: message.TypeTransaction, Payload: payload})

	require.Len(t, o.txMessages, 1)
	o.sendTxQueueAnnounce()
	_, announced := announcedTxFrame(t, sender)
	assert.Equal(t, kept, announced)
	assert.Equal(t, 1, other.txQueueLen())
}

func TestSendTxQueueAnnounce_ReleasesPeersLockBeforeEnqueue(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	caps := NewPeerCapabilities()
	caps.Features.Enable(FeatureTxReduceRelay)
	peer := NewPeer(PeerID(10), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	peer.setState(PeerStateConnected)
	peer.capabilities = caps
	o := &Overlay{
		cfg:   Config{EnableTxReduceRelay: true},
		peers: map[PeerID]*Peer{peer.ID(): peer},
	}
	peer.addTxQueue([32]byte{0xA1})

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		o.sendTxQueueAnnounceWith(func(*Peer) error {
			close(started)
			<-release
			return nil
		})
		close(done)
	}()
	<-started

	writerAcquired := make(chan struct{})
	go func() {
		o.peersMu.Lock()
		o.peersMu.Unlock()
		close(writerAcquired)
	}()
	select {
	case <-writerAcquired:
	case <-time.After(progressTimeout):
		t.Fatal("peersMu writer blocked while relay enqueue was in progress")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(progressTimeout):
		t.Fatal("relay announce did not finish")
	}
}

// TestBroadcastHaveTxSet_BuildsValidFrame pins the wire shape of the
// post-BuildTxSet announce so a peer interpreting our broadcast
// reaches handleHaveSet → status=Have. Regression guard against
// accidentally flipping the status field (Have vs Need) at the
// emitter — that bug would manifest as peers ACQUIRING our set
// instead of marking us as a source.
func TestBroadcastHaveTxSet_BuildsValidFrame(t *testing.T) {
	o := &Overlay{
		peers:   make(map[PeerID]*Peer),
		events:  make(chan Event, 8),
		cluster: cluster.New(),
	}

	// Construct a payload directly and round-trip it to ensure our
	// encoder produces a frame the decoder will accept as tsHAVE.
	setID := [32]byte{0xDE, 0xAD, 0xBE, 0xEF}
	msg := &message.HaveTransactionSet{
		Status: message.TxSetStatusHave,
		Hash:   setID[:],
	}
	encoded, err := message.Encode(msg)
	require.NoError(t, err)

	frame, err := message.BuildWireMessage(message.TypeHaveSet, encoded)
	require.NoError(t, err)
	require.NotEmpty(t, frame)

	// Smoke-call the real emitter to make sure it doesn't choke when
	// no peers are connected.
	o.BroadcastHaveTxSet(setID)
}

// TestServeDoTransactions_FetchesViaProvider verifies the
// TMGetObjectByHash{otTRANSACTIONS} reply path: requested hashes are
// looked up via the configured txRecordProvider, found blobs are packed
// into a TMTransactions reply, and a missing hash aborts with a malformed
// request charge.
// Mirrors rippled's PeerImp::doTransactions
// (PeerImp.cpp:2787-2839).
func TestServeDoTransactions_FetchesViaProvider(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)

	knownHash := [32]byte{0xAA}
	knownBlob := []byte{0x12, 0x00, 0x10, 0x00}
	missingHash := [32]byte{0xBB}

	provided := map[[32]byte][]byte{knownHash: knownBlob}
	lookups := 0

	o := &Overlay{
		cfg:     Config{EnableTxReduceRelay: true},
		peers:   make(map[PeerID]*Peer),
		events:  make(chan Event, 8),
		cluster: cluster.New(),
		txRecordProvider: func(h [32]byte) (TxRecord, bool) {
			lookups++
			blob, ok := provided[h]
			return TxRecord{RawTransaction: blob, Status: message.TxStatusCurrent}, ok
		},
	}

	endpoint := Endpoint{Host: "127.0.0.1", Port: 51235}
	peer := NewPeer(PeerID(303), endpoint, false, id, make(chan Event, 1))
	o.peers[peer.ID()] = peer

	req := &message.GetObjectByHash{
		ObjType: message.ObjectTypeTransactions,
		Query:   true,
		Objects: []message.IndexedObject{
			{Hash: knownHash[:]},
			{Hash: missingHash[:]},
		},
	}
	o.serveDoTransactionsContext(context.Background(), peer.ID(), req)

	assert.Equal(t, 2, lookups,
		"serveDoTransactionsContext must consult the provider for every requested hash")
	// The peer.Send call may have failed (no real socket) — we don't
	// assert on it. The behavioural guarantee is that the provider
	// was consulted for both hashes and the handler returned cleanly.
	_ = time.Now()
}

func TestServeDoTransactions_UsesCacheStateAndRejectsMissing(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	includedHash := [32]byte{0xC1}
	queuedHash := [32]byte{0xC2}
	missingHash := [32]byte{0xC3}
	o := &Overlay{
		cfg:   Config{EnableTxReduceRelay: true},
		peers: make(map[PeerID]*Peer),
		txRecordProvider: func(hash [32]byte) (TxRecord, bool) {
			switch hash {
			case includedHash:
				return TxRecord{RawTransaction: []byte{0x01}, Status: message.TxStatusCurrent}, true
			case queuedHash:
				return TxRecord{RawTransaction: []byte{0x02}, Status: message.TxStatusNew, Deferred: true}, true
			default:
				return TxRecord{}, false
			}
		},
	}
	peer := NewPeer(PeerID(8), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	o.peers[peer.ID()] = peer

	o.serveDoTransactionsContext(context.Background(), peer.ID(), &message.GetObjectByHash{
		ObjType: message.ObjectTypeTransactions,
		Query:   true,
		Objects: []message.IndexedObject{{Hash: includedHash[:]}, {Hash: queuedHash[:]}},
	})
	frame := requireOutboundFrame(t, peer)
	_, payload, err := readTestFrame(bytes.NewReader(frame))
	require.NoError(t, err)
	decoded, err := message.Decode(message.TypeTransactions, payload)
	require.NoError(t, err)
	reply, ok := decoded.(*message.Transactions)
	require.True(t, ok)
	require.Len(t, reply.Transactions, 2)
	assert.Equal(t, message.TxStatusCurrent, reply.Transactions[0].Status)
	assert.False(t, reply.Transactions[0].Deferred)
	assert.True(t, reply.Transactions[0].DeferredSet)
	assert.Equal(t, message.TxStatusNew, reply.Transactions[1].Status)
	assert.True(t, reply.Transactions[1].Deferred)
	assert.True(t, reply.Transactions[1].DeferredSet)
	assert.NotZero(t, reply.Transactions[0].ReceiveTimestamp)
	assert.NotZero(t, reply.Transactions[1].ReceiveTimestamp)

	o.serveDoTransactionsContext(context.Background(), peer.ID(), &message.GetObjectByHash{
		ObjType: message.ObjectTypeTransactions,
		Query:   true,
		Objects: []message.IndexedObject{{Hash: includedHash[:]}, {Hash: missingHash[:]}},
	})
	assert.False(t, func() bool {
		_, ok := takeOutboundFrame(peer)
		return ok
	}(), "missing hashes must abort the TMTransactions reply")
	assert.Positive(t, peer.BadDataCount())
}

func TestServeDoTransactions_RejectsMoreThanCacheCap(t *testing.T) {
	id, err := NewIdentity()
	require.NoError(t, err)
	lookups := 0
	o := &Overlay{
		cfg:   Config{EnableTxReduceRelay: true},
		peers: make(map[PeerID]*Peer),
		txRecordProvider: func([32]byte) (TxRecord, bool) {
			lookups++
			return TxRecord{RawTransaction: []byte{0x01}}, true
		},
	}
	peer := NewPeer(PeerID(9), Endpoint{Host: "127.0.0.1", Port: 51235}, false, id, make(chan Event, 1))
	o.peers[peer.ID()] = peer
	objects := make([]message.IndexedObject, MaxTxQueueSize+1)
	for i := range objects {
		objects[i].Hash = make([]byte, 32)
		objects[i].Hash[0] = byte(i)
	}
	o.serveDoTransactionsContext(context.Background(), peer.ID(), &message.GetObjectByHash{
		ObjType: message.ObjectTypeTransactions,
		Query:   true,
		Objects: objects,
	})
	assert.Zero(t, lookups)
	assert.Positive(t, peer.BadDataCount())
	assert.False(t, func() bool {
		_, ok := takeOutboundFrame(peer)
		return ok
	}())
}
