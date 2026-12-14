package peermanagement

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

type contextLedgerProvider struct {
	calls int
}

func (p *contextLedgerProvider) wait(ctx context.Context) error {
	p.calls++
	<-ctx.Done()
	return ctx.Err()
}

func (p *contextLedgerProvider) MakeFetchPackContext(ctx context.Context, _ [32]byte, _ int) ([]message.IndexedObject, error) {
	return nil, p.wait(ctx)
}

func (p *contextLedgerProvider) GetReplayDeltaContext(ctx context.Context, _ []byte) ([]byte, [][]byte, error) {
	return nil, nil, p.wait(ctx)
}

func (p *contextLedgerProvider) GetProofPathContext(ctx context.Context, _ []byte, _ []byte, _ message.LedgerMapType) ([]byte, [][]byte, error) {
	return nil, nil, p.wait(ctx)
}

func TestLedgerSyncContextProviderCancellation(t *testing.T) {
	for name, serve := range map[string]func(context.Context, *LedgerSyncHandler) error{
		"replay delta": func(ctx context.Context, h *LedgerSyncHandler) error {
			return h.HandleMessage(ctx, 1, &message.ReplayDeltaRequest{LedgerHash: make([]byte, 32)})
		},
		"proof path": func(ctx context.Context, h *LedgerSyncHandler) error {
			return h.HandleMessage(ctx, 1, &message.ProofPathRequest{
				LedgerHash: make([]byte, 32), Key: make([]byte, 32), MapType: message.LedgerMapAccountState,
			})
		},
		"fetch pack": func(ctx context.Context, h *LedgerSyncHandler) error {
			_, err := h.MakeFetchPackContext(ctx, [32]byte{1}, 0)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				events := make(chan Event, 1)
				provider := &contextLedgerProvider{}
				var charges []resource.Charge
				h := newLedgerSyncHandler(events, provider, ledgerSyncHooks{
					chargePeer: func(_ PeerID, fee resource.Charge, _ string) { charges = append(charges, fee) },
				})
				canceled, stop := context.WithCancel(t.Context())
				stop()
				require.ErrorIs(t, serve(canceled, h), context.Canceled)
				require.Zero(t, provider.calls)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- serve(ctx, h) }()
				synctest.Wait()
				require.Equal(t, 1, provider.calls)
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
				require.Empty(t, events)
				require.Empty(t, charges)
			})
		})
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
