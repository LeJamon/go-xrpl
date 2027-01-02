package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func TestAcquireLedgerLocalResultUsesRouterTracker(t *testing.T) {
	f := newRouterFixture(t)
	r := f.router
	target := f.svc.GetClosedLedger()
	hash := target.Hash()
	trackCatchupPeer(r, 7, target.Sequence())
	lookup := func(il *inbound.Ledger) (*ledger.Ledger, error) {
		require.Same(t, il, r.catchupReplay.registry.Find(hash))
		return f.svc.AcquireLocalLedger(t.Context(), il)
	}
	got, progress, err := r.AcquireLedger(hash, 0, lookup)
	require.NoError(t, err)
	require.Nil(t, progress)
	require.NotNil(t, got)
	require.Equal(t, hash, got.Hash())
	require.Nil(t, r.catchupReplay.registry.Find(hash))
	require.Equal(t, map[string]any{"2": map[string]any{
		"hash": protocol.Hash256Hex(hash), "complete": true, "timeouts": 0,
		"have_header": true, "have_state": true, "have_transactions": true,
	}}, r.FetchInfo())
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))

	r.ClearFetchInfo()
	got, progress, err = r.AcquireLedger(hash, 3, lookup)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, true, progress["failed"])
	require.Equal(t, progress, r.FetchInfo()["3"])
	got, retained, err := r.AcquireLedger(hash, 0, lookup)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, progress, retained)
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
}

func TestAcquireLedgerDoesNotPublishAfterClear(t *testing.T) {
	f := newRouterFixture(t)
	target := f.svc.GetClosedLedger()
	got, progress, err := f.router.AcquireLedger(target.Hash(), 0, func(*inbound.Ledger) (*ledger.Ledger, error) {
		f.router.ClearFetchInfo()
		return target, nil
	})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Nil(t, progress)
	require.Empty(t, f.router.FetchInfo())
}

func TestAcquireLedgerLocalHeaderRequestsMissingRoot(t *testing.T) {
	f := newRouterFixture(t)
	target := f.svc.GetClosedLedger()
	trackCatchupPeer(f.router, 7, target.Sequence())
	got, progress, err := f.router.AcquireLedger(target.Hash(), 0, func(il *inbound.Ledger) (*ledger.Ledger, error) {
		il.SeedLocal(target.Header(), nil, nil, nil, nil)
		return nil, nil
	})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, true, progress["have_header"])
	require.Equal(t, false, progress["have_state"])
	require.Equal(t, true, progress["have_transactions"])
	require.Equal(t, []any{protocol.Hash256Hex(target.Header().AccountHash)}, progress["needed_state_hashes"])
	require.Empty(t, f.net.calls("RequestLedgerBaseFromPeer"))
	calls := f.net.calls("RequestStateNodes")
	require.Len(t, calls, 1)
	require.Equal(t, uint64(7), calls[0].peer)
	require.Equal(t, [][]byte{shamap.NodeID{}.Bytes()}, calls[0].nodes)
}
