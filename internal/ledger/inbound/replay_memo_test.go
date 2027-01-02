package inbound

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

// The two signed AccountSets carry the same tic/tac/toe memo. The second
// adds Flags=13, which fails local submission but is valid in a closed ledger.
// The headers, changed entries and metadata are from rippled 3.5.0.
type memoReplayFixture struct {
	Amendments                      []string
	ParentState, ParentTransactions map[string]string
	AccountID, Metadata             string
	Transactions                    []memoTransaction
	Profiles                        []memoProfile
}

type memoTransaction struct {
	Name, ID, Blob, AccountRoot string
}

type memoProfile struct {
	Cleanup                           bool
	Parent, ParentHashes, ChildHashes string
	Headers                           map[string]string
}

func memoBytes(t *testing.T, value string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(value)
	require.NoError(t, err)
	return raw
}

func memoLedger(t *testing.T, raw string, entries, transactions *shamap.SHAMap) *ledger.Ledger {
	t.Helper()
	h, err := header.DeserializeHeader(memoBytes(t, raw), true)
	require.NoError(t, err)
	l, err := ledger.NewFromHeader(*h, entries, transactions, drops.DefaultFees())
	require.NoError(t, err)
	requireMemoLedger(t, l, raw)
	return l
}

func requireMemoLedger(t *testing.T, l *ledger.Ledger, raw string) {
	t.Helper()
	h := l.Header()
	require.Equal(t, memoBytes(t, raw), header.AddRaw(h, true))
	require.Equal(t, h.Hash, header.CalculateHash(h))
	stateRoot, err := l.StateMapHash()
	require.NoError(t, err)
	require.Equal(t, h.AccountHash, stateRoot)
	txRoot, err := l.TxMapHash()
	require.NoError(t, err)
	require.Equal(t, h.TxHash, txRoot)
}

func (f *memoReplayFixture) storedParent(t *testing.T, profile memoProfile) *ledger.Ledger {
	t.Helper()
	entries := shamap.New(shamap.TypeState)
	for key, value := range f.ParentState {
		require.NoError(t, entries.Put([32]byte(memoBytes(t, key)), memoBytes(t, value)))
	}

	var ids []string
	for _, name := range f.Amendments {
		if name != "fixCleanup3_5_0" || profile.Cleanup {
			ids = append(ids, protocol.Hash256Hex(amendment.FeatureID(name)))
		}
	}
	var amendments entry.Amendments
	amendments.SetFlags(0)
	amendments.SetAmendments(ids)
	raw, err := amendments.Encode()
	require.NoError(t, err)
	require.NoError(t, entries.Put(keylet.Amendments().Key, raw))
	require.NoError(t, entries.Put(keylet.LedgerHashes().Key, memoBytes(t, profile.ParentHashes)))

	transactions := shamap.New(shamap.TypeTransaction)
	for id, leaf := range f.ParentTransactions {
		require.NoError(t, transactions.PutWithNodeType([32]byte(memoBytes(t, id)), memoBytes(t, leaf), shamap.NodeTypeTransactionWithMeta))
	}
	parent := memoLedger(t, profile.Parent, entries, transactions)
	require.Equal(t, profile.Cleanup, parent.Rules().Enabled(amendment.FeatureFixCleanup3_5_0))
	return parent
}

func (p memoProfile) storedTarget(t *testing.T, parent *ledger.Ledger, payer [20]byte, tc memoTransaction, meta []byte) *ledger.Ledger {
	t.Helper()
	entries, err := parent.StateMapSnapshot()
	require.NoError(t, err)
	require.NoError(t, entries.Put(keylet.LedgerHashes().Key, memoBytes(t, p.ChildHashes)))
	require.NoError(t, entries.Put(keylet.Account(payer).Key, memoBytes(t, tc.AccountRoot)))

	id := [32]byte(memoBytes(t, tc.ID))
	blob := memoBytes(t, tc.Blob)
	transaction, err := tx.EncodeWithVL(blob)
	require.NoError(t, err)
	metadata, err := tx.EncodeWithVL(meta)
	require.NoError(t, err)
	txMap := shamap.New(shamap.TypeTransaction)
	require.NoError(t, txMap.PutWithNodeType(id, append(transaction, metadata...), shamap.NodeTypeTransactionWithMeta))
	return memoLedger(t, p.Headers[tc.Name], entries, txMap)
}

func TestStoredReplayAccountSetMemo(t *testing.T) {
	all.RegisterAll()
	data, err := os.ReadFile("testdata/memo_replay.json")
	require.NoError(t, err)
	var f memoReplayFixture
	require.NoError(t, json.Unmarshal(data, &f))
	require.Len(t, f.Profiles, 2)
	require.Len(t, f.Transactions, 2)
	payer := [20]byte(memoBytes(t, f.AccountID))
	meta := memoBytes(t, f.Metadata)
	for _, profile := range f.Profiles {
		t.Run(fmt.Sprintf("fixCleanup3_5_0=%t", profile.Cleanup), func(t *testing.T) {
			parent := f.storedParent(t, profile)
			before, err := state.ReadAccountRoot(parent, payer)
			require.NoError(t, err)
			require.NotNil(t, before)
			require.Equal(t, uint64(10_000_000_000), before.Balance)
			require.Equal(t, uint32(3), before.Sequence)

			for _, tc := range f.Transactions {
				t.Run(tc.Name, func(t *testing.T) {
					target := profile.storedTarget(t, parent, payer, tc, meta)
					replay, err := NewStoredLedgerReplay(parent, target, nil)
					require.NoError(t, err)
					defer replay.ReleaseMemory()
					derived, err := replay.Apply(tx.EngineConfig{BaseFee: 10, ReserveBase: 200_000_000, ReserveIncrement: 50_000_000})
					require.NoError(t, err)
					requireMemoLedger(t, derived, profile.Headers[tc.Name])
					require.Equal(t, parent.TotalDrops()-10, derived.TotalDrops())

					after, err := state.ReadAccountRoot(derived, payer)
					require.NoError(t, err)
					require.NotNil(t, after)
					require.Equal(t, before.Balance-10, after.Balance)
					require.Equal(t, before.Sequence+1, after.Sequence)
					id := [32]byte(memoBytes(t, tc.ID))
					require.Equal(t, id, after.PreviousTxnID)

					leaf, found, err := derived.GetTransaction(id)
					require.NoError(t, err)
					require.True(t, found)
					gotTx, gotMeta, err := splitTxWithMetaBlob(leaf)
					require.NoError(t, err)
					require.Equal(t, memoBytes(t, tc.Blob), gotTx)
					require.Equal(t, meta, gotMeta)
					fields, err := binarycodec.DecodeMetadata(gotMeta)
					require.NoError(t, err)
					require.Equal(t, "tesSUCCESS", fields["TransactionResult"])
				})
			}
		})
	}
}
