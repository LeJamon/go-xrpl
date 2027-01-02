// Package backend opens Pebble-backed SHAMap stores. For injected databases
// and in-memory stores without the Pebble dependency, use shamap/store.
package backend

import (
	"errors"

	"github.com/LeJamon/go-xrpl/shamap/store"
	kvpebble "github.com/LeJamon/go-xrpl/storage/kvstore/pebble"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
)

// ErrStoreBelowMinimum reports a write rejected by the online-delete floor.
var ErrStoreBelowMinimum = store.ErrStoreBelowMinimum

type nodeStore = store.NodeStore

// NodeStore adapts a node database to shamap.Family. Embed only newly
// constructed stores, before any locks are used.
type NodeStore struct{ nodeStore }

// NodeStoreOptions configures SHAMap residency and cache admission.
type NodeStoreOptions store.Options

func firstOption(options []NodeStoreOptions) store.Options {
	if len(options) == 0 {
		return store.Options{}
	}
	return store.Options(options[0])
}

// New adapts an existing database for use by SHAMaps.
func New(db nodestore.Database, options ...NodeStoreOptions) *NodeStore {
	return &NodeStore{nodeStore: *store.New(db, firstOption(options))}
}

// NewMemory returns a SHAMap store backed by an in-memory database.
func NewMemory(options ...NodeStoreOptions) *NodeStore {
	return &NodeStore{nodeStore: *store.NewMemory(firstOption(options))}
}

// OpenPebble opens a persistent Pebble-backed NodeStore.
//
// blockCacheMB sizes Pebble's block cache in MiB. nodeCacheItems bounds the
// decoded-node cache by entry count.
func OpenPebble(
	path string,
	blockCacheMB, nodeCacheItems int,
	options ...NodeStoreOptions,
) (*NodeStore, error) {
	return openPebble(path, blockCacheMB, nodeCacheItems, false, options...)
}

// OpenPebbleReadOnly opens an existing persistent Pebble-backed NodeStore for
// concurrent readers.
func OpenPebbleReadOnly(
	path string,
	blockCacheMB, nodeCacheItems int,
	options ...NodeStoreOptions,
) (*NodeStore, error) {
	return openPebble(path, blockCacheMB, nodeCacheItems, true, options...)
}

func openPebble(
	path string,
	blockCacheMB, nodeCacheItems int,
	readOnly bool,
	options ...NodeStoreOptions,
) (*NodeStore, error) {
	pebbleOptions, err := kvpebble.OptionsFromMiB(int64(blockCacheMB), kvpebble.DefaultMaxOpenFiles)
	if err != nil {
		return nil, err
	}
	var kv *kvpebble.Store
	if readOnly {
		kv, err = kvpebble.NewReadOnly(path, pebbleOptions)
	} else {
		kv, err = kvpebble.New(path, pebbleOptions)
	}
	if err != nil {
		return nil, err
	}

	dbConfig := nodestore.DefaultDatabaseConfig()
	if nodeCacheItems > 0 {
		dbConfig.PositiveCache.MaxEntries = nodeCacheItems
	} else {
		dbConfig.PositiveCache = nodestore.CacheConfig{}
	}
	if dbConfig.PositiveCache.Enabled && len(options) != 0 {
		dbConfig.PositiveCache.MemoryBudget = options[0].CacheMemoryBudget
	}
	db, err := nodestore.NewKVDatabase(kv, dbConfig)
	if err != nil {
		return nil, errors.Join(err, kv.Close())
	}
	return New(db, options...), nil
}
