package service

import (
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/shamap"
)

// Counts is a snapshot of the runtime counters surfaced by the get_counts RPC.
// It deliberately includes only counters go-xrpl actually tracks. ObjectCounts
// currently contains the live Ledger objects held by the service's active
// frontier owners; unsupported rippled object types are omitted rather than
// inferred from cache or history sizes.
type Counts struct {
	Standalone   bool
	LocalTxs     int
	ObjectCounts map[string]int
	NodeStore    *NodeStoreCounts
	FullBelow    *FullBelowCounts
}

// NodeStoreCounts holds the node store's I/O counters. Fields map 1:1 onto the
// node_* keys rippled emits from NodeStore::Database::getCountsJson; go-xrpl
// surfaces only the ones it has real data for.
type NodeStoreCounts struct {
	Reads      uint64 // node_reads_total  (rippled fetchTotalCount_)
	FetchHits  uint64 // node_reads_hit    (rippled fetchHitCount_: reads that found data)
	Writes     uint64 // node_writes       (rippled storeCount_)
	ReadBytes  uint64 // node_read_bytes   (rippled fetchSz_)
	WriteBytes uint64 // node_written_bytes (rippled storeSz_)
}

// FullBelowCounts holds the shared SHAMap completeness-cache metrics.
type FullBelowCounts struct {
	Size       int
	TargetSize int
	Hits       uint64
	Misses     uint64
	Inserts    uint64
	Evictions  uint64
	Sweeps     uint64
}

// Counts returns a snapshot of the node's runtime counters for the
// get_counts RPC. Node-store statistics are present only when a persistent
// node store is configured (nil in pure in-memory / standalone setups).
func (s *Service) Counts() Counts {
	info := s.GetServerInfo()

	// rippled's local_txs is the held-tx pool (LocalTxsImp), not the
	// open-ledger apply buffer; s.pendingTxs is the latter and is cleared on
	// every close, so it under-reports held txs.
	s.mu.RLock()
	localTxs := 0
	if s.localTxs != nil {
		localTxs = s.localTxs.Size()
	}
	objectCounts := s.objectCountsLocked()
	s.mu.RUnlock()

	c := Counts{
		Standalone:   info.Standalone,
		LocalTxs:     localTxs,
		ObjectCounts: objectCounts,
	}

	if s.nodeStore != nil {
		st := s.nodeStore.database().Stats()
		c.NodeStore = &NodeStoreCounts{
			Reads:      st.Reads,
			FetchHits:  st.FetchHits,
			Writes:     st.Writes,
			ReadBytes:  st.ReadBytes,
			WriteBytes: st.WriteBytes,
		}
	}
	if provider, ok := s.shamapFamily.(interface {
		FullBelowCache() *shamap.FullBelowCache
	}); ok {
		if cache := provider.FullBelowCache(); cache != nil {
			stats := cache.Stats()
			c.FullBelow = &FullBelowCounts{
				Size: stats.Size, TargetSize: stats.TargetSize, Hits: stats.Hits,
				Misses: stats.Misses, Inserts: stats.Inserts,
				Evictions: stats.Evictions, Sweeps: stats.Sweeps,
			}
		}
	}
	return c
}

// objectCountsLocked snapshots the supported CountedObject-equivalent
// instances while Service.mu is held for reading. Only the active frontier
// owners are included: history and persisted-ledger lookups are caches, not
// live object populations for this RPC.
func (s *Service) objectCountsLocked() map[string]int {
	var owned [5]*ledger.Ledger
	ownedCount := 0
	addLedger := func(l *ledger.Ledger) {
		if l == nil {
			return
		}
		for i := 0; i < ownedCount; i++ {
			if owned[i] == l {
				return
			}
		}
		owned[ownedCount] = l
		ownedCount++
	}

	addLedger(s.genesisLedger)
	addLedger(s.openLedger)
	addLedger(s.closedLedger)
	addLedger(s.validatedLedger)
	if s.openLedgerView != nil {
		addLedger(s.openLedgerView.Current())
	}

	counts := map[string]int{"Ledger": ownedCount}
	return counts
}
