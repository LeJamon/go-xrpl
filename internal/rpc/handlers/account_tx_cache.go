package handlers

import (
	"bytes"
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// A registry retains up to 8 MiB of row data (128 buckets of 8 rows).
// Record only the key on first access to avoid encoding one-off reads twice.
const accountTxRowBytes = 8 << 10

type accountTxCache [128]accountTxBucket

type accountTxBucket struct {
	mu   sync.Mutex
	next int
	rows []accountTxSlot
}

type accountTxKey struct {
	hash                     [32]byte
	sequence, index, network uint32
	version                  int
}

type accountTxSlot struct {
	key   accountTxKey
	entry *accountTxCacheEntry
}

type accountTxCacheEntry struct {
	value atomic.Pointer[encodedAccountTx]
}

// The same transaction may be republished with different metadata or ledger context.
type encodedAccountTx struct {
	ledger        types.LedgerContext
	tx, meta, raw string
}

func (c *accountTxCache) candidate(txn types.AccountTransaction, version int, network uint32) *accountTxCacheEntry {
	if txn.LedgerIndex == 0 || len(txn.TxBlob) > accountTxRowBytes || len(txn.Meta) > accountTxRowBytes-len(txn.TxBlob) {
		return nil
	}
	key := accountTxKey{
		hash:     txn.Hash,
		sequence: txn.LedgerIndex,
		index:    txn.TxnSeq,
		network:  network,
		version:  version,
	}
	b := &c[int(txn.Hash[0])%len(c)]
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rows == nil {
		b.rows = make([]accountTxSlot, 8)
	}
	for i := range b.rows {
		slot := &b.rows[i]
		if slot.key == key {
			if slot.entry == nil {
				slot.entry = new(accountTxCacheEntry)
			}
			return slot.entry
		}
	}
	b.rows[b.next] = accountTxSlot{key: key}
	b.next = (b.next + 1) % len(b.rows)
	return nil
}

func (entry *accountTxCacheEntry) load(txn types.AccountTransaction, lookup func(uint32) *types.LedgerContext) (string, bool) {
	if entry == nil {
		return "", false
	}
	cached := entry.value.Load()
	if cached == nil {
		return "", false
	}
	if cached.raw == "" {
		return "", true
	}
	if cached.tx != string(txn.TxBlob) || cached.meta != string(txn.Meta) {
		return "", false
	}
	info := lookup(txn.LedgerIndex)
	return cached.raw, info != nil && cached.ledger == *info
}

func (entry *accountTxCacheEntry) store(txn types.AccountTransaction, ledger types.LedgerContext, row any) any {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(row); err != nil {
		return row
	}
	raw := json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	value := &encodedAccountTx{ledger: ledger}
	if len(raw) <= accountTxRowBytes-len(txn.TxBlob)-len(txn.Meta) {
		value.tx = string(txn.TxBlob)
		value.meta = string(txn.Meta)
		value.raw = string(raw)
	}
	entry.value.Store(value)
	return raw
}
