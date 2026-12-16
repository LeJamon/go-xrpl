package handlers

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestAccountTxCacheAdmission(t *testing.T) {
	var cache accountTxCache
	ledger := types.LedgerContext{Hash: [32]byte{1}, CloseTime: 123}
	lookup := func(uint32) *types.LedgerContext { return &ledger }
	tx := types.AccountTransaction{LedgerIndex: 1, Hash: [32]byte{3}, TxBlob: []byte{1}, Meta: []byte{2}}
	require.Nil(t, cache.candidate(tx, 1, 0))
	entry := cache.candidate(tx, 1, 0)
	require.NotNil(t, entry)
	wire := entry.store(tx, ledger, map[string]string{"value": "<test>&"}).(json.RawMessage)
	require.Equal(t, `{"value":"<test>&"}`, string(wire))
	wire[0] = '!'
	raw, ok := cache.candidate(tx, 1, 0).load(tx, lookup)
	require.True(t, ok)
	require.Equal(t, `{"value":"<test>&"}`, raw)

	tx.TxBlob[0]++
	_, ok = entry.load(tx, lookup)
	require.False(t, ok)
	tx.TxBlob[0]--
	tx.Meta[0]++
	_, ok = entry.load(tx, lookup)
	require.False(t, ok)
	tx.Meta[0]--

	other := tx
	other.Meta = make([]byte, accountTxRowBytes+1)
	for range 2 {
		require.Nil(t, cache.candidate(other, 1, 0))
	}
	other = tx
	other.TxnSeq++
	require.Nil(t, cache.candidate(other, 1, 0))
	large := cache.candidate(other, 1, 0)
	big := strings.Repeat("x", accountTxRowBytes)
	got := large.store(other, ledger, big).(json.RawMessage)
	require.JSONEq(t, `"`+big+`"`, string(got))
	raw, ok = large.load(other, lookup)
	require.True(t, ok)
	require.Empty(t, raw)

	for i := range len(cache[3].rows) {
		other.TxnSeq = uint32(i + 2)
		cache.candidate(other, 1, 0)
	}
	// A concurrent fill finishing after eviction cannot republish the old key.
	entry.store(tx, ledger, "retired")
	require.Nil(t, cache.candidate(tx, 1, 0))
}

func TestAccountTxMetadataWireShape(t *testing.T) {
	for _, meta := range []map[string]any{
		{"TransactionResult": "tesSUCCESS", "TransactionIndex": uint32(0), "AffectedNodes": []any{}},
		{"TransactionResult": "tesSUCCESS", "TransactionIndex": uint32(2), "AffectedNodes": []any{}, "delivered_amount": "42"},
		{"TransactionResult": "tesSUCCESS", "TransactionIndex": uint32(3), "OtherField": true},
		{},
	} {
		want, err := json.Marshal(meta)
		require.NoError(t, err)
		got, err := json.Marshal(accountTxMetaJSON(meta))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}
