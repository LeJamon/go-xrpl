package peermanagement

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
)

type contextLedgerProvider struct {
	calls      atomic.Int32
	fetchCalls atomic.Int32
	canceled   atomic.Bool
	started    chan struct{}
}

func (p *contextLedgerProvider) MakeFetchPackContext(ctx context.Context, _ [32]byte, _ int) ([]message.IndexedObject, error) {
	p.fetchCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (p *contextLedgerProvider) GetReplayDeltaContext(ctx context.Context, _ []byte) ([]byte, [][]byte, error) {
	p.calls.Add(1)
	if p.started != nil {
		close(p.started)
	}
	<-ctx.Done()
	p.canceled.Store(true)
	return nil, nil, ctx.Err()
}

func (p *contextLedgerProvider) GetProofPathContext(ctx context.Context, _ []byte, _ []byte, _ message.LedgerMapType) ([]byte, [][]byte, error) {
	p.calls.Add(1)
	<-ctx.Done()
	p.canceled.Store(true)
	return nil, nil, ctx.Err()
}

func TestLedgerSyncContextProviderCancellation(t *testing.T) {
	events := make(chan Event, 1)
	provider := &contextLedgerProvider{started: make(chan struct{})}
	h := NewLedgerSyncHandler(events, provider)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- h.HandleMessage(ctx, 1, &message.ReplayDeltaRequest{LedgerHash: make([]byte, 32)})
	}()
	<-provider.started
	cancel()
	err := <-errCh
	if !errors.Is(err, context.Canceled) || !provider.canceled.Load() {
		t.Fatalf("HandleMessage error/provider cancellation = %v/%v, want context canceled/true", err, provider.canceled.Load())
	}
	if len(events) != 0 {
		t.Fatal("canceled request emitted a response")
	}
}

func TestLedgerSyncCancellationBeforeProviderCall(t *testing.T) {
	provider := &contextLedgerProvider{}
	h := NewLedgerSyncHandler(make(chan Event, 1), provider)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := h.HandleMessage(ctx, 1, &message.ReplayDeltaRequest{LedgerHash: make([]byte, 32)})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("HandleMessage error = %v, want context canceled", err)
	}
	if got := provider.calls.Load(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 for an already-canceled request", got)
	}

	objects, err := h.MakeFetchPackContext(ctx, [32]byte{}, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("MakeFetchPackContext error = %v, want context canceled", err)
	}
	if objects != nil {
		t.Fatalf("MakeFetchPackContext objects = %#v, want nil", objects)
	}
	if got := provider.fetchCalls.Load(); got != 0 {
		t.Fatalf("fetch-pack provider calls = %d, want 0 for an already-canceled request", got)
	}
}

func TestLedgerSyncChargesMalformedAndUnavailable(t *testing.T) {
	events := make(chan Event, 4)
	var charges []resource.Charge
	h := newLedgerSyncHandler(events, nil, ledgerSyncHooks{
		chargePeer: func(_ PeerID, fee resource.Charge, _ string) { charges = append(charges, fee) },
	})
	if err := h.HandleMessage(context.Background(), 1, &message.ReplayDeltaRequest{LedgerHash: []byte{1}}); !errors.Is(err, ErrPeerBadRequest) {
		t.Fatalf("malformed request error = %v, want ErrPeerBadRequest", err)
	}
	if len(charges) != 1 || charges[0] != resource.FeeMalformedRequest() {
		t.Fatalf("malformed charges = %#v, want FeeMalformedRequest", charges)
	}
	charges = nil
	if err := h.HandleMessage(context.Background(), 1, &message.ReplayDeltaRequest{LedgerHash: make([]byte, 32)}); err != nil {
		t.Fatalf("unavailable provider error = %v", err)
	}
	if len(charges) != 1 || charges[0] != resource.FeeRequestNoReply() {
		t.Fatalf("unavailable charges = %#v, want FeeRequestNoReply", charges)
	}
}
