package peermanagement

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func opaqueTestPayload(value []byte) []byte {
	payload := protowire.AppendTag(nil, 100, protowire.BytesType)
	return protowire.AppendBytes(payload, value)
}

func testLedgerDataPayload(t *testing.T, data []byte) []byte {
	t.Helper()
	payload, err := message.Encode(&message.LedgerData{
		LedgerHash: make([]byte, 32),
		LedgerSeq:  1,
		InfoType:   message.LedgerInfoBase,
		Nodes:      []message.LedgerNode{{NodeData: data}},
	})
	require.NoError(t, err)
	return payload
}

func manifestAndLedgerFrames(t *testing.T, manifest, ledger []byte) []byte {
	t.Helper()
	manifestFrame, err := message.BuildWireMessage(message.TypeManifests, manifest)
	require.NoError(t, err)
	ledgerFrame, err := message.BuildWireMessage(message.TypeLedgerData, testLedgerDataPayload(t, ledger))
	require.NoError(t, err)
	return append(manifestFrame, ledgerFrame...)
}

type failingManifestSpoolWriter struct {
	err error
}

func (w failingManifestSpoolWriter) Write([]byte) (int, error) {
	return 0, w.err
}

type failingManifestSpoolReader struct {
	err error
}

func (r failingManifestSpoolReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestCopyManifestPayloadClassifiesLocalTimeoutWriteFailure(t *testing.T) {
	writeErr := &os.PathError{Op: "write", Path: "manifest-spool", Err: syscall.ETIMEDOUT}
	err := copyManifestPayload(
		failingManifestSpoolWriter{err: writeErr},
		bytes.NewReader([]byte("manifest")),
		uint32(len("manifest")),
	)

	var localErr *manifestSpoolLocalError
	require.ErrorAs(t, err, &localErr)
	require.ErrorIs(t, err, writeErr)
	require.Equal(t, err, normalizeManifestSpoolReadError(err, true))
}

func TestCopyManifestPayloadKeepsSourceFailuresRemote(t *testing.T) {
	readErr := errors.New("connection reset")
	err := copyManifestPayload(
		&bytes.Buffer{},
		failingManifestSpoolReader{err: readErr},
		1,
	)

	var localErr *manifestSpoolLocalError
	require.NotErrorAs(t, err, &localErr)
	require.ErrorIs(t, err, readErr)
}

func TestOversizedManifestPeersDoNotBlockLedgerFrames(t *testing.T) {
	spoolDir, err := prepareManifestSpoolDir(t.TempDir())
	require.NoError(t, err)

	manifestPayload := opaqueTestPayload(bytes.Repeat([]byte{0x4d}, manifestSpoolThreshold+1))
	ledgerPayloadSize := len(testLedgerDataPayload(t, []byte{1}))
	manifestMessages := make(chan *InboundMessage, 2)
	acquisitionEvents := make(chan Event, 2)
	budget := newReadBudget(int64(4*len(manifestPayload) + 2*ledgerPayloadSize))
	done := make(chan error, 2)

	for i := 1; i <= 2; i++ {
		peer := newLatencyTestPeer(t)
		peer.id = PeerID(i)
		peer.SetManifestPayloadLimit(uint32(len(manifestPayload)))
		peer.bufReader = bufio.NewReader(bytes.NewReader(
			manifestAndLedgerFrames(t, manifestPayload, []byte{byte(i)}),
		))
		peer.SetManifestMessages(manifestMessages)
		peer.SetInboundReadBudget(budget)
		peer.SetManifestSpoolDir(spoolDir)
		peer.SetAcquisitionEvents(acquisitionEvents)
		go func() {
			done <- peer.readLoop(context.Background())
		}()
	}

	descriptors := make(map[PeerID]*ManifestFrame, 2)
	for range 2 {
		inbound := <-manifestMessages
		require.Nil(t, inbound.Payload)
		require.NotNil(t, inbound.ManifestFrame)
		descriptors[inbound.PeerID] = inbound.ManifestFrame
	}
	require.Len(t, descriptors, 2)

	ledgers := make(map[PeerID][]byte, 2)
	for range 2 {
		event := <-acquisitionEvents
		ledgers[event.PeerID] = event.Payload
		event.release()
	}
	require.Equal(t, testLedgerDataPayload(t, []byte{1}), ledgers[1])
	require.Equal(t, testLedgerDataPayload(t, []byte{2}), ledgers[2])
	budget.mu.Lock()
	require.Equal(t, int64(4*len(manifestPayload)), budget.used)
	budget.mu.Unlock()

	for range 2 {
		require.ErrorIs(t, <-done, io.EOF)
	}
	for _, frame := range descriptors {
		payload, err := frame.Materialize(context.Background())
		require.NoError(t, err)
		require.Equal(t, manifestPayload, payload)
		require.NoError(t, frame.Close())
	}
}

func TestSpooledManifestTrafficCountsInitializedFrames(t *testing.T) {
	for _, tc := range []struct {
		name         string
		missingField bool
	}{
		{name: "initialized"},
		{name: "missing manifest bytes", missingField: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := opaqueTestPayload(bytes.Repeat([]byte{0x4d}, manifestSpoolThreshold+1))
			if tc.missingField {
				payload = protowire.AppendTag(payload, 1, protowire.BytesType)
				payload = protowire.AppendBytes(payload, nil)
			}
			wire, err := message.CompressLZ4(payload)
			require.NoError(t, err)
			require.NotEmpty(t, wire)
			peer, manifests, _ := newManifestLimitTestPeer(t, true)
			charges := recordPeerCharges(peer)
			peer.SetManifestPayloadLimit(uint32(len(payload)))
			spoolDir := t.TempDir()
			peer.SetManifestSpoolDir(spoolDir)
			peer.bufReader = bufio.NewReader(bytes.NewReader(compressedManifestFrame(t, wire, uint32(len(payload)))))
			if tc.missingField {
				require.ErrorIs(t, peer.readLoop(t.Context()), message.ErrMalformedWire)
				require.Empty(t, manifests)
				require.Zero(t, peer.traffic.TotalStats().MessagesIn)
				require.Equal(t, "[]", charges.String())
				entries, readErr := os.ReadDir(spoolDir)
				require.NoError(t, readErr)
				require.Empty(t, entries)
			} else {
				require.ErrorIs(t, peer.readLoop(t.Context()), io.EOF)
				require.Len(t, manifests, 1)
				msg := <-manifests
				require.NotNil(t, msg.ManifestFrame)
				stats := peer.traffic.Stats(CategoryManifests)
				require.Equal(t, uint64(1), stats.MessagesIn)
				require.Equal(t, uint64(len(wire)), stats.BytesIn)
				total := peer.traffic.TotalStats()
				require.Equal(t, stats.BytesIn, total.BytesIn)
				require.Equal(t, stats.MessagesIn, total.MessagesIn)
				_, err = msg.ManifestFrame.Materialize(t.Context())
				require.NoError(t, err)
				require.Equal(t, "[]", charges.String())
				require.NoError(t, msg.Close())
				require.Equal(t, "[trivial peer request ($1)(mtMANIFESTS)]", charges.String())
			}
		})
	}
}

func TestSpooledManifestDecodeFailureStopsReadLoopBeforeFollowingFrame(t *testing.T) {
	spoolDir := t.TempDir()
	peer, manifests, events := newManifestLimitTestPeer(t, true)
	peer.SetManifestPayloadLimit(manifestSpoolThreshold + 1)
	peer.SetManifestSpoolDir(spoolDir)
	peer.SetInboundReadBudget(newReadBudget(int64(2*manifestSpoolThreshold + 2)))

	malformed := compressedManifestFrame(t, bytes.Repeat([]byte{0xff}, (manifestSpoolThreshold+1)/255+1), uint32(manifestSpoolThreshold+1))
	following, err := message.BuildWireMessage(message.TypePing, []byte{0x08, 0x00})
	require.NoError(t, err)
	peer.bufReader = bufio.NewReader(bytes.NewReader(append(malformed, following...)))

	err = peer.readLoop(t.Context())
	require.ErrorIs(t, err, message.ErrDecompressFailed)
	require.Empty(t, manifests, "a failed spooled frame must not reach the manifest worker")
	require.Empty(t, events, "a following frame must not reach a handler")
	require.Zero(t, peer.BadDataCount(), "failed decompression must not add a resource fee")
	require.Zero(t, readBudgetUsed(peer.inboundReadBudget))
	require.Zero(t, peer.traffic.TotalStats().MessagesIn)
	require.Equal(t, uint64(len(malformed)), peer.metrics.recv.totalBytesSnapshot())
	entries, err := os.ReadDir(spoolDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestSecondOversizedManifestBlocksOnlyItsPeer(t *testing.T) {
	spoolDir, err := prepareManifestSpoolDir(t.TempDir())
	require.NoError(t, err)

	manifestPayload := opaqueTestPayload(bytes.Repeat([]byte{0x4d}, manifestSpoolThreshold+1))
	firstPayload := testLedgerDataPayload(t, []byte("first"))
	secondPayload := testLedgerDataPayload(t, []byte("second"))
	var wire bytes.Buffer
	for _, candidate := range []struct {
		msgType message.MessageType
		payload []byte
	}{
		{message.TypeManifests, manifestPayload},
		{message.TypeLedgerData, firstPayload},
		{message.TypeManifests, manifestPayload},
		{message.TypeLedgerData, secondPayload},
	} {
		frame, err := message.BuildWireMessage(candidate.msgType, candidate.payload)
		require.NoError(t, err)
		wire.Write(frame)
	}

	peer := newLatencyTestPeer(t)
	peer.SetManifestPayloadLimit(uint32(len(manifestPayload)))
	peer.bufReader = bufio.NewReader(bytes.NewReader(wire.Bytes()))
	manifestMessages := make(chan *InboundMessage, 2)
	acquisitionEvents := make(chan Event, 2)
	peer.SetManifestMessages(manifestMessages)
	peer.SetInboundReadBudget(newReadBudget(int64(2*len(manifestPayload) + len(firstPayload) + len(secondPayload))))
	peer.SetManifestSpoolDir(spoolDir)
	peer.SetAcquisitionEvents(acquisitionEvents)
	var bootstrapReady atomic.Int32
	peer.onBootstrapReady = func() {
		bootstrapReady.Add(1)
	}

	done := make(chan error, 1)
	go func() {
		done <- peer.readLoop(context.Background())
	}()

	first := <-manifestMessages
	require.NotNil(t, first.ManifestFrame)
	firstLedger := <-acquisitionEvents
	require.Equal(t, firstPayload, firstLedger.Payload)
	firstLedger.release()
	require.True(t, peer.bootstrapManifestPending.Load())
	require.Zero(t, bootstrapReady.Load())

	select {
	case second := <-manifestMessages:
		_ = second.ManifestFrame.Close()
		t.Fatal("second oversized manifest arrived before the first completed")
	case <-time.After(50 * time.Millisecond):
	}

	require.NoError(t, first.ManifestFrame.Close())
	second := <-manifestMessages
	require.NotNil(t, second.ManifestFrame)
	secondLedger := <-acquisitionEvents
	require.Equal(t, secondPayload, secondLedger.Payload)
	secondLedger.release()
	require.ErrorIs(t, <-done, io.EOF)
	require.NoError(t, second.ManifestFrame.Close())
	require.Zero(t, bootstrapReady.Load())
}

func TestManifestFrameCleanupIsPrivateExactAndIdempotent(t *testing.T) {
	dataDir := t.TempDir()
	spoolDir, err := prepareManifestSpoolDir(dataDir)
	require.NoError(t, err)
	info, err := os.Stat(spoolDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	stalePath := filepath.Join(spoolDir, "goxrpl-manifests-stale")
	keepPath := filepath.Join(spoolDir, "keep")
	require.NoError(t, os.WriteFile(stalePath, []byte("stale"), 0o600))
	require.NoError(t, os.WriteFile(keepPath, []byte("keep"), 0o600))
	_, err = prepareManifestSpoolDir(dataDir)
	require.NoError(t, err)
	_, err = os.Stat(stalePath)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(keepPath)
	require.NoError(t, err)

	header := message.Header{
		PayloadSize:      8,
		MessageType:      message.TypeManifests,
		UncompressedSize: 8,
	}
	_, err = spoolManifestFrame(context.Background(), nil, bytes.NewReader([]byte("short")), header, nil, spoolDir)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	entries, err := os.ReadDir(spoolDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "keep", entries[0].Name())

	payload := opaqueTestPayload([]byte("manifest"))
	header.PayloadSize = uint32(len(payload))
	header.UncompressedSize = uint32(len(payload))
	budget := newReadBudget(int64(2 * len(payload)))
	frame, err := spoolManifestFrame(context.Background(), nil, bytes.NewReader(payload), header, budget, spoolDir)
	require.NoError(t, err)
	require.Equal(t, int64(2*len(payload)), readBudgetUsed(budget))
	fileInfo, err := os.Stat(frame.path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())

	got, err := frame.Materialize(context.Background())
	require.NoError(t, err)
	require.Equal(t, payload, got)
	budget.mu.Lock()
	require.Equal(t, int64(2*len(payload)), budget.used)
	budget.mu.Unlock()

	require.NoError(t, frame.Close())
	require.NoError(t, frame.Close())
	require.ErrorIs(t, func() error {
		_, err := frame.Materialize(context.Background())
		return err
	}(), ErrManifestFrameClosed)
	require.ErrorIs(t, func() error {
		_, err := os.Stat(frame.path)
		return err
	}(), os.ErrNotExist)
	select {
	case <-frame.completion():
	default:
		t.Fatal("Close did not notify peer completion")
	}
	budget.mu.Lock()
	require.Zero(t, budget.used)
	budget.mu.Unlock()
}

func TestEventReleaseClosesOwnedManifestFrame(t *testing.T) {
	payload := opaqueTestPayload([]byte("manifest"))
	spoolDir := t.TempDir()
	budget := newReadBudget(int64(2 * len(payload)))
	header := message.Header{
		PayloadSize:      uint32(len(payload)),
		MessageType:      message.TypeManifests,
		UncompressedSize: uint32(len(payload)),
	}
	frame, err := spoolManifestFrame(context.Background(), nil, bytes.NewReader(payload), header, budget, spoolDir)
	require.NoError(t, err)
	path := frame.path

	event := Event{ManifestFrame: frame}
	event.release()
	require.Nil(t, event.ManifestFrame)
	require.Zero(t, readBudgetUsed(budget))
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestInboundMessageTakesManifestFrameOwnership(t *testing.T) {
	payload := opaqueTestPayload([]byte("manifest"))
	path := filepath.Join(t.TempDir(), "manifest")
	require.NoError(t, os.WriteFile(path, payload, 0o600))
	frame := newManifestFrame(path, message.Header{PayloadSize: uint32(len(payload))}, nil, 0)
	event := Event{ManifestFrame: frame}

	msg := event.inboundMessage()
	require.Nil(t, event.ManifestFrame)
	event.release()
	got, err := msg.ManifestFrame.Materialize(context.Background())
	require.NoError(t, err)
	require.Equal(t, payload, got)
	require.NoError(t, msg.Close())
}
