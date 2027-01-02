package service

import (
	"testing"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/stretchr/testify/require"
)

func TestAcquireLocalLedgerChecksBothTrees(t *testing.T) {
	for _, missing := range []shamap.Type{shamap.TypeState, shamap.TypeTransaction} {
		t.Run(missing.String(), func(t *testing.T) {
			db := newTestNodeStore(t, 0)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			family := newVerifierFamily()
			t.Cleanup(func() { require.NoError(t, family.Close()) })
			state := newPersistedVerifierMap(t, family, shamap.TypeState, 32)
			tx := newPersistedVerifierMap(t, family, shamap.TypeTransaction, 32)
			h := ledgerContextTestHeader(2)
			var err error
			h.AccountHash, err = state.Hash()
			require.NoError(t, err)
			h.TxHash, err = tx.Hash()
			require.NoError(t, err)
			h.Hash = header.CalculateHash(h)
			require.NoError(t, db.Store(t.Context(), &nodestore.Node{
				Type: nodestore.NodeLedger, Hash: nodestore.Hash256(h.Hash),
				Data: header.AddRaw(h, true), LedgerSeq: h.LedgerIndex,
			}))
			svc, err := New(Config{NodeStore: db, SHAMapFamily: family})
			require.NoError(t, err)
			tree := state
			if missing == shamap.TypeTransaction {
				tree = tx
			}
			child := verifierRootChild(t, family, tree)
			family.hide(child)
			target := inbound.NewGeneric(h.Hash, 0, 0, nil)
			got, err := svc.AcquireLocalLedger(t.Context(), target)
			require.NoError(t, err)
			require.Nil(t, got)
			snap := target.Snapshot()
			require.Equal(t, h.LedgerIndex, snap.Seq)
			require.True(t, snap.HaveHeader)
			require.Equal(t, missing != shamap.TypeState, snap.HaveState)
			require.Equal(t, missing != shamap.TypeTransaction, snap.HaveTransactions)
			require.Equal(t, [][32]byte{child}, append(snap.NeededState, snap.NeededTx...))
			_, cached := svc.HeldLedgerByHash(h.Hash)
			require.False(t, cached)

			delete(family.hidden, child)
			got, err = svc.AcquireLocalLedger(t.Context(), inbound.NewGeneric(h.Hash, 0, 0, nil))
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, h.Hash, got.Hash())
			require.True(t, got.IsImmutable())
			cachedLedger, cached := svc.HeldLedgerByHash(h.Hash)
			require.True(t, cached)
			require.Same(t, got, cachedLedger)
			_, err = svc.AcquireLocalLedger(t.Context(), inbound.NewGeneric(h.Hash, h.LedgerIndex+1, 0, nil))
			require.ErrorIs(t, err, inbound.ErrHeaderRejected)
		})
	}
}

func TestAcquireLocalLedgerRejectsOnlyAuthenticatedInvalidHeaders(t *testing.T) {
	db := newTestNodeStore(t, 0)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc, err := New(Config{NodeStore: db})
	require.NoError(t, err)
	h := ledgerContextTestHeader(2)
	bad := h
	bad.CloseTimeResolution = 0
	bad.Hash = header.CalculateHash(bad)
	other := []byte("not a ledger header")
	for _, test := range []struct {
		name   string
		hash   [32]byte
		data   []byte
		reject bool
	}{
		{"corrupt record", h.Hash, header.AddRaw(bad, true), false},
		{"invalid resolution", bad.Hash, header.AddRaw(bad, true), true},
		{"malformed preimage", sha512half.Sum(other), other, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, db.Store(t.Context(), &nodestore.Node{
				Type: nodestore.NodeLedger, Hash: nodestore.Hash256(test.hash),
				Data: test.data, LedgerSeq: h.LedgerIndex,
			}))
			target := inbound.NewGeneric(test.hash, 0, 0, nil)
			got, err := svc.AcquireLocalLedger(t.Context(), target)
			if test.reject {
				require.ErrorIs(t, err, inbound.ErrHeaderRejected)
			} else {
				require.NoError(t, err)
			}
			require.Nil(t, got)
			require.False(t, target.Snapshot().HaveHeader)
		})
	}
}
