package adaptor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cancelOnNthErrContext struct {
	cancelAt int
	calls    int
	canceled bool
}

func (c *cancelOnNthErrContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *cancelOnNthErrContext) Done() <-chan struct{}       { return nil }
func (c *cancelOnNthErrContext) Value(any) any               { return nil }

func (c *cancelOnNthErrContext) Err() error {
	c.calls++
	if c.calls >= c.cancelAt {
		c.canceled = true
		return context.Canceled
	}
	return nil
}

// fakeLookup is a hand-rolled ledgerLookup double. It maps a ledger hash to
// a *ledger.Ledger so each test can inject the exact graph it wants without
// spinning up a full *service.Service. Sequence-based lookups are used by
// only one production code path (mtGET_LEDGER fallback) and are not
// exercised by the LedgerProvider contract tests, so we leave it minimal.
type fakeLookup struct {
	byHash        map[[32]byte]*ledger.Ledger
	earliestFetch uint32
}

type contextErrorLookup struct {
	*fakeLookup
	err          error
	beforeReturn func()
}

func (f *contextErrorLookup) GetLedgerByHashContext(context.Context, [32]byte) (*ledger.Ledger, error) {
	if f.beforeReturn != nil {
		f.beforeReturn()
	}
	return nil, f.err
}

func newFakeLookup() *fakeLookup {
	return &fakeLookup{byHash: make(map[[32]byte]*ledger.Ledger)}
}

func (f *fakeLookup) add(l *ledger.Ledger) {
	f.byHash[l.Hash()] = l
}

func (f *fakeLookup) GetLedgerByHash(hash [32]byte) (*ledger.Ledger, error) {
	l, ok := f.byHash[hash]
	if !ok {
		return nil, errors.New("not found")
	}
	return l, nil
}

func (f *fakeLookup) EarliestFetch() uint32 { return f.earliestFetch }

type contextFakeLookup struct {
	*fakeLookup
	contextCalls int
}

func (f *contextFakeLookup) GetLedgerByHashContext(_ context.Context, hash [32]byte) (*ledger.Ledger, error) {
	f.contextCalls++
	return f.GetLedgerByHash(hash)
}

type blockingContextLookup struct {
	*fakeLookup
	started chan struct{}
}

func (f *blockingContextLookup) GetLedgerByHashContext(ctx context.Context, _ [32]byte) (*ledger.Ledger, error) {
	close(f.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

// makeGenesisLedger returns a genesis-derived, validated (and therefore
// immutable) ledger. It is the cheapest "real" ledger we can hand the
// provider for tests that don't need transactions in the tx map.
func makeGenesisLedger(t *testing.T) *ledger.Ledger {
	t.Helper()
	res, err := genesis.Create(genesis.DefaultConfig())
	require.NoError(t, err)
	l, err := ledger.FromGenesis(res.Header, res.StateMap, res.TxMap, drops.Fees{})
	require.NoError(t, err)
	return l
}

// makeClosedLedgerWithTxs builds a fresh open ledger on top of genesis,
// stuffs the supplied (key, blob) pairs into the tx map, then closes it
// (which freezes both SHAMaps and computes the ledger hash). Returns the
// closed ledger ready for hash-based lookup.
func makeClosedLedgerWithTxs(t *testing.T, txs []struct {
	key  [32]byte
	blob []byte
}) *ledger.Ledger {
	t.Helper()
	parent := makeGenesisLedger(t)
	open, err := ledger.NewOpen(parent, time.Now())
	require.NoError(t, err)
	for _, txn := range txs {
		// Real wire-format txs use NodeTypeTransactionWithMeta; this matches
		// what AcceptConsensusResult would do.
		require.NoError(t, open.AddTransactionWithMeta(txn.key, txn.blob))
	}
	require.NoError(t, open.Close(time.Now(), 0))
	return open
}

// makeOpenLedger returns an unclosed (mutable) ledger built on genesis.
// Unlike makeClosedLedgerWithTxs it leaves state == StateOpen so
// IsImmutable() reports false — the input we want for the
// "open ledger refused" replay-delta test.
func makeOpenLedger(t *testing.T) *ledger.Ledger {
	t.Helper()
	parent := makeGenesisLedger(t)
	open, err := ledger.NewOpen(parent, time.Now())
	require.NoError(t, err)
	return open
}

func TestLedgerProvider_ContextMethodsUseCancellableLedgerLookup(t *testing.T) {
	closed := makeGenesisLedger(t)
	lookup := &contextFakeLookup{fakeLookup: newFakeLookup()}
	lookup.add(closed)
	provider := newLedgerProviderForTest(lookup)
	hash := closed.Hash()

	headerBytes, _, err := provider.GetReplayDeltaContext(context.Background(), hash[:])
	require.NoError(t, err)
	require.NotEmpty(t, headerBytes)
	var key [32]byte
	found := false
	require.NoError(t, closed.ForEach(func(candidate [32]byte, _ []byte) bool {
		key = candidate
		found = true
		return false
	}))
	require.True(t, found)
	_, _, err = provider.GetProofPathContext(context.Background(), hash[:], key[:], message.LedgerMapAccountState)
	require.NoError(t, err)
	assert.Equal(t, 2, lookup.contextCalls,
		"context serving paths must use the cancellable ledger lookup")
}

func TestLedgerProvider_ContextLookupCancellationUnblocksEveryServePath(t *testing.T) {
	tests := []struct {
		name string
		call func(*ledgerProvider, context.Context) error
	}{
		{
			name: "replay delta",
			call: func(provider *ledgerProvider, ctx context.Context) error {
				_, _, err := provider.GetReplayDeltaContext(ctx, make([]byte, 32))
				return err
			},
		},
		{
			name: "proof path",
			call: func(provider *ledgerProvider, ctx context.Context) error {
				_, _, err := provider.GetProofPathContext(
					ctx, make([]byte, 32), make([]byte, 32), message.LedgerMapAccountState,
				)
				return err
			},
		},
		{
			name: "fetch pack",
			call: func(provider *ledgerProvider, ctx context.Context) error {
				_, err := provider.MakeFetchPackContext(ctx, [32]byte{1}, 0)
				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			lookup := &blockingContextLookup{
				fakeLookup: newFakeLookup(),
				started:    make(chan struct{}),
			}
			done := make(chan error, 1)
			go func() {
				done <- tc.call(newLedgerProviderForTest(lookup), ctx)
			}()

			select {
			case <-lookup.started:
			case <-time.After(time.Second):
				t.Fatal("provider did not enter the cancellable ledger lookup")
			}
			cancel()

			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("provider did not return after lookup cancellation")
			}
		})
	}
}

// fixedKey32 produces a deterministic 32-byte key with byte i+offset, so
// tests can use multiple distinct keys without worrying about collisions.
func fixedKey32(offset byte) [32]byte {
	var k [32]byte
	for i := range k {
		k[i] = byte(i) + offset
	}
	return k
}

// TestLedgerProvider_GetReplayDelta_ImmutableLedger verifies the happy
// path: a closed ledger with three known tx leaves yields the serialized
// header plus those leaves in tx-map iteration order.
func TestLedgerProvider_GetReplayDelta_ImmutableLedger(t *testing.T) {
	// SHAMap leaves require >= 12 bytes; pad the blobs accordingly. The
	// exact contents are opaque to the provider — what matters for this
	// test is that distinct keys yield distinct, recoverable blobs.
	txs := []struct {
		key  [32]byte
		blob []byte
	}{
		{fixedKey32(1), []byte("tx-blob-one--padded")},
		{fixedKey32(2), []byte("tx-blob-two--padded")},
		{fixedKey32(3), []byte("tx-blob-three-padded")},
	}
	closed := makeClosedLedgerWithTxs(t, txs)
	require.True(t, closed.IsImmutable(), "closed ledger must be immutable")

	lookup := newFakeLookup()
	lookup.add(closed)
	provider := newLedgerProviderForTest(lookup)

	hash := closed.Hash()
	headerBytes, leaves, err := provider.GetReplayDeltaContext(context.Background(), hash[:])
	require.NoError(t, err)
	// Mirror rippled's `addRaw(info, s)` (includeHash=false) at
	// LedgerReplayMsgHandler.cpp:207 — the hash is conveyed via the
	// ledger_hash field of the response, not appended to the header
	// body. Including it would defeat the receiver's hash recompute.
	assert.Len(t, headerBytes, header.SizeBase,
		"serve-side replay-delta header must use hash-less encoding")
	require.Len(t, leaves, len(txs),
		"all tx leaves must be returned")

	// SHAMap iteration order is by key (radix tree). Our test keys are
	// already monotonically increasing in their first byte, so the
	// expected order is the input order.
	for i, want := range txs {
		assert.Equal(t, want.blob, leaves[i],
			"leaf %d blob mismatch", i)
		// Defensive copy contract: provider must not share storage with
		// the SHAMap. Mutating the returned slice must not be observable
		// on a subsequent call.
		leaves[i][0] ^= 0xFF
	}
	_, leavesAgain, err := provider.GetReplayDeltaContext(context.Background(), hash[:])
	require.NoError(t, err)
	for i, want := range txs {
		assert.Equal(t, want.blob, leavesAgain[i],
			"leaf %d must be unchanged after caller-side mutation (defensive copy)", i)
	}
}

func TestLedgerProvider_GetReplayDelta_ContextCancellationNeverReturnsPartialDelta(t *testing.T) {
	closed := makeClosedLedgerWithTxs(t, []struct {
		key  [32]byte
		blob []byte
	}{
		{fixedKey32(1), []byte("tx-blob-one--padded")},
		{fixedKey32(2), []byte("tx-blob-two--padded")},
	})
	lookup := newFakeLookup()
	lookup.add(closed)
	provider := newLedgerProviderForTest(lookup)
	hash := closed.Hash()

	for cancelAt := 2; cancelAt <= 256; cancelAt++ {
		ctx := &cancelOnNthErrContext{cancelAt: cancelAt}
		headerBytes, leaves, err := provider.GetReplayDeltaContext(ctx, hash[:])
		if !ctx.canceled {
			continue
		}
		require.ErrorIs(t, err, context.Canceled, "cancelAt=%d", cancelAt)
		assert.Nil(t, headerBytes, "cancelAt=%d", cancelAt)
		assert.Nil(t, leaves, "cancelAt=%d", cancelAt)
	}
}

func TestLedgerProvider_ContextCancellationWinsOverLookupErrorTranslation(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*ledgerProvider, context.Context) error
	}{
		{
			name: "replay delta",
			call: func(provider *ledgerProvider, ctx context.Context) error {
				_, _, err := provider.GetReplayDeltaContext(ctx, make([]byte, 32))
				return err
			},
		},
		{
			name: "proof path",
			call: func(provider *ledgerProvider, ctx context.Context) error {
				_, _, err := provider.GetProofPathContext(
					ctx, make([]byte, 32), make([]byte, 32), message.LedgerMapAccountState,
				)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			provider := newLedgerProviderForTest(&contextErrorLookup{
				fakeLookup:   newFakeLookup(),
				err:          errors.New("storage unavailable"),
				beforeReturn: cancel,
			})
			require.ErrorIs(t, tc.call(provider, ctx), context.Canceled)
		})
	}
}

func TestLedgerProvider_PropagatesLookupContextErrors(t *testing.T) {
	tests := []struct {
		name    string
		wantErr error
		call    func(*ledgerProvider) ([]byte, [][]byte, error)
	}{
		{
			name:    "replay delta cancellation",
			wantErr: context.Canceled,
			call: func(p *ledgerProvider) ([]byte, [][]byte, error) {
				return p.GetReplayDeltaContext(context.Background(), make([]byte, 32))
			},
		},
		{
			name:    "proof path deadline",
			wantErr: context.DeadlineExceeded,
			call: func(p *ledgerProvider) ([]byte, [][]byte, error) {
				return p.GetProofPathContext(context.Background(), make([]byte, 32), make([]byte, 32), message.LedgerMapAccountState)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider := newLedgerProviderForTest(&contextErrorLookup{
				fakeLookup: newFakeLookup(),
				err:        fmt.Errorf("lookup failed: %w", tc.wantErr),
			})
			headerBytes, payload, err := tc.call(provider)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Nil(t, headerBytes)
			assert.Nil(t, payload)
		})
	}
}

// Unknown and still-open ledgers are not served: the provider reports
// (nil, nil, nil) rather than an error.
func TestLedgerProvider_GetReplayDelta_NotServed(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, lookup *fakeLookup) [32]byte
	}{
		{
			name:  "unknown ledger",
			setup: func(*testing.T, *fakeLookup) [32]byte { return fixedKey32(0xAA) },
		},
		{
			name: "open ledger",
			setup: func(t *testing.T, lookup *fakeLookup) [32]byte {
				open := makeOpenLedger(t)
				require.False(t, open.IsImmutable(), "freshly opened ledger must not be immutable")
				// An open ledger has no hash until Close(); index it under a
				// synthetic one so only the immutability check can refuse it.
				synthetic := fixedKey32(0xCC)
				lookup.byHash[synthetic] = open
				return synthetic
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lookup := newFakeLookup()
			hash := tc.setup(t, lookup)
			headerBytes, leaves, err := newLedgerProviderForTest(lookup).GetReplayDeltaContext(context.Background(), hash[:])
			require.NoError(t, err)
			assert.Nil(t, headerBytes)
			assert.Nil(t, leaves)
		})
	}
}

func firstStateKey(t *testing.T, l *ledger.Ledger) [32]byte {
	t.Helper()
	var key [32]byte
	found := false
	require.NoError(t, l.ForEach(func(candidate [32]byte, _ []byte) bool {
		key = candidate
		found = true
		return false
	}))
	require.True(t, found, "state map must contain at least one entry")
	return key
}

func TestLedgerProvider_GetProofPath_ExistingKey(t *testing.T) {
	tests := []struct {
		name    string
		mapType message.LedgerMapType
		setup   func(t *testing.T) (*ledger.Ledger, [32]byte)
	}{
		{
			name:    "transaction map",
			mapType: message.LedgerMapTransaction,
			setup: func(t *testing.T) (*ledger.Ledger, [32]byte) {
				key := fixedKey32(1)
				return makeClosedLedgerWithTxs(t, []struct {
					key  [32]byte
					blob []byte
				}{{key, []byte("tx-leaf-data")}}), key
			},
		},
		{
			name:    "account state map",
			mapType: message.LedgerMapAccountState,
			setup: func(t *testing.T) (*ledger.Ledger, [32]byte) {
				closed := makeGenesisLedger(t)
				require.True(t, closed.IsImmutable())
				return closed, firstStateKey(t, closed)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			closed, key := tc.setup(t)
			lookup := newFakeLookup()
			lookup.add(closed)

			hash := closed.Hash()
			headerBytes, path, err := newLedgerProviderForTest(lookup).GetProofPathContext(context.Background(), hash[:], key[:], tc.mapType)
			require.NoError(t, err)
			assert.Equal(t, header.AddRaw(closed.Header(), false), headerBytes)
			assert.Len(t, headerBytes, header.SizeBase)
			require.NotEmpty(t, path, "proof path for an existing key must be non-empty")
		})
	}
}

func TestLedgerProvider_GetProofPath_Rejects(t *testing.T) {
	closed := makeGenesisLedger(t)
	lookup := newFakeLookup()
	lookup.add(closed)
	provider := newLedgerProviderForTest(lookup)
	known := closed.Hash()
	unknown := fixedKey32(0xAA)
	someKey := fixedKey32(0x11)
	absentKey := fixedKey32(0xEE)

	tests := []struct {
		name    string
		hash    []byte
		key     []byte
		mapType message.LedgerMapType
		wantErr error
	}{
		{name: "short ledger hash", hash: []byte{0x01, 0x02}, key: someKey[:], mapType: message.LedgerMapAccountState, wantErr: peermanagement.ErrLedgerNotFound},
		{name: "unknown ledger", hash: unknown[:], key: someKey[:], mapType: message.LedgerMapAccountState, wantErr: peermanagement.ErrLedgerNotFound},
		{name: "short key", hash: known[:], key: []byte{0x01, 0x02}, mapType: message.LedgerMapAccountState, wantErr: peermanagement.ErrKeyNotFound},
		{name: "absent key", hash: known[:], key: absentKey[:], mapType: message.LedgerMapAccountState, wantErr: peermanagement.ErrKeyNotFound},
		// Must not masquerade as a lookup miss so the handler answers reBAD_REQUEST.
		{name: "invalid map type", hash: known[:], key: someKey[:], mapType: 99},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			headerBytes, path, err := provider.GetProofPathContext(context.Background(), tc.hash, tc.key, tc.mapType)
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			} else {
				assert.NotErrorIs(t, err, peermanagement.ErrLedgerNotFound)
				assert.NotErrorIs(t, err, peermanagement.ErrKeyNotFound)
			}
			assert.Nil(t, headerBytes)
			assert.Nil(t, path)
		})
	}
}

func TestToHash32(t *testing.T) {
	ascending := make([]byte, 32)
	for i := range ascending {
		ascending[i] = byte(i)
	}
	tests := []struct {
		name   string
		input  []byte
		wantOK bool
	}{
		{name: "32 bytes", input: ascending, wantOK: true},
		{name: "31 bytes", input: make([]byte, 31)},
		{name: "33 bytes", input: make([]byte, 33)},
		{name: "nil", input: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := inbound.ToHash32(tc.input)
			require.Equal(t, tc.wantOK, ok)
			if ok {
				assert.Equal(t, tc.input, got[:])
			}
		})
	}
}
