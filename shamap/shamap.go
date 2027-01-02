package shamap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// Common errors
var (
	ErrImmutable    = errors.New("cannot modify immutable SHAMap")
	errNilItem      = errors.New("cannot add nil item")
	ErrItemNotFound = errors.New("item not found")
	errInvalidType  = errors.New("invalid node type")
	errInvalidState = errors.New("invalid state for operation")
	errItemTooLarge = errors.New("item data exceeds 16 MiB")
	errItemTooSmall = errors.New("item data too small (minimum 12 bytes)")
	errNilFamily    = errors.New("family is required for backed SHAMap")
)

type mapState int

const (
	stateModifying mapState = iota
	stateImmutable
	stateSyncing
	stateInvalid
)

type treeState struct {
	mu         sync.RWMutex
	root       *innerNode
	mapType    Type
	state      mapState
	ledgerSeq  uint32
	cachedSize atomic.Int64
}

type backingState struct {
	mu        sync.RWMutex
	access    *familyAccess
	fullBelow *FullBelowCache
	loads     atomic.Uint64
}

type acquisitionState struct {
	walkMu       sync.Mutex
	attachmentMu sync.Mutex
	scan         *backedScanCursor
	base         *verifiedWalkBase
	unreadable   func(hash [32]byte, err error)
	budget       *AcquisitionBudget
	stats        backedWalkStats
	retained     acquisitionRetention
}

// Type defines the SHAMap type
type Type int

// SHAMap tree types: a transaction tree or an account-state tree.
const (
	TypeTransaction Type = iota
	TypeState
)

// String returns a string representation of the type
func (t Type) String() string {
	switch t {
	case TypeTransaction:
		return "transaction"
	case TypeState:
		return "state"
	default:
		return fmt.Sprintf("unknown(%d)", int(t))
	}
}

// SHAMap is the main structure representing the tree
type SHAMap struct {
	tree        treeState
	backing     backingState
	acquisition acquisitionState
}

// New creates a new empty SHAMap with the specified type
func New(mapType Type) *SHAMap {
	sm := &SHAMap{
		tree: treeState{
			root:    newInnerNode(),
			mapType: mapType,
			state:   stateModifying,
		},
	}
	sm.tree.cachedSize.Store(-1)
	return sm
}

// NewBacked creates a new empty backed SHAMap with the specified type and Family.
// Unlike New(), this map will flush dirty nodes to the Family and support lazy loading.
func NewBacked(mapType Type, family Family) (*SHAMap, error) {
	if family == nil {
		return nil, errNilFamily
	}
	access := bindFamily(family)
	sm := &SHAMap{
		tree: treeState{
			root:    newInnerNode(),
			mapType: mapType,
			state:   stateModifying,
		},
		backing: backingState{
			access:    access,
			fullBelow: familyFullBelowCache(family),
		},
		acquisition: acquisitionState{budget: NewAcquisitionBudget(0)},
	}
	sm.tree.cachedSize.Store(-1)
	return sm, nil
}

// SetAcquisitionBudget attaches a shared memory budget to this map. Set it
// before attaching acquisition nodes or starting a walk.
func (sm *SHAMap) SetAcquisitionBudget(budget *AcquisitionBudget) {
	if budget == nil {
		budget = NewAcquisitionBudget(0)
	}
	sm.acquisition.walkMu.Lock()
	defer sm.acquisition.walkMu.Unlock()
	sm.tree.mu.Lock()
	defer sm.tree.mu.Unlock()
	if sm.acquisition.scan != nil || sm.acquisition.retained.bytes.Load() != 0 {
		panic("cannot replace an active acquisition budget")
	}
	sm.acquisition.budget = budget
}

// SetUnreadableNodeHandler makes missing-node walks hand a stored node they
// cannot read to handle and report it as missing instead of failing.
func (sm *SHAMap) SetUnreadableNodeHandler(handle func(hash [32]byte, err error)) {
	sm.acquisition.walkMu.Lock()
	defer sm.acquisition.walkMu.Unlock()
	sm.acquisition.unreadable = handle
}

// ReleaseAcquisitionBudget retires the resumable walk and returns all cursor
// reservations to its shared budget. The attached tree is left intact and can
// still be adopted or read by its owner. Calling this method repeatedly is
// safe.
func (sm *SHAMap) ReleaseAcquisitionBudget() {
	sm.acquisition.walkMu.Lock()
	defer sm.acquisition.walkMu.Unlock()
	sm.tree.mu.Lock()
	defer sm.tree.mu.Unlock()
	sm.releaseBackedWalkCursorLocked()
	sm.releaseAcquisitionNodesLocked()
	sm.acquisition.budget = nil
	sm.acquisition.unreadable = nil
}

// SetFamily sets the Family on an existing SHAMap, enabling backed mode.
// This allows converting an unbacked map to a backed map.
func (sm *SHAMap) SetFamily(family Family) {
	access := bindFamily(family)
	var fullBelow *FullBelowCache
	if family != nil {
		fullBelow = familyFullBelowCache(family)
	}

	sm.acquisition.walkMu.Lock()
	sm.tree.mu.Lock()
	sm.backing.mu.Lock()
	sm.releaseBackedWalkCursorLocked()
	if sm.tree.root != nil {
		sm.tree.root = sm.tree.root.cloneSharedHeader()
	}
	sm.backing.access = access
	sm.backing.fullBelow = fullBelow
	sm.acquisition.base = nil
	if family != nil {
		if sm.acquisition.budget == nil {
			sm.acquisition.budget = NewAcquisitionBudget(0)
		}
	}
	sm.backing.mu.Unlock()
	sm.tree.mu.Unlock()
	sm.acquisition.walkMu.Unlock()
}

// NewFromRootHash creates a backed SHAMap from a root hash and a Family.
// The root inner node is fetched from the store with child pointers nil (hash-only).
// Children are loaded lazily on demand via descend().
func NewFromRootHash(mapType Type, rootHash [32]byte, family Family) (*SHAMap, error) {
	return NewFromRootHashContext(context.Background(), mapType, rootHash, family)
}

// NewFromRootHashContext creates a backed SHAMap while forwarding ctx to the
// root-node fetch. Descendants remain lazily loaded.
func NewFromRootHashContext(ctx context.Context, mapType Type, rootHash [32]byte, family Family) (*SHAMap, error) {
	if family == nil {
		return nil, errNilFamily
	}
	access := bindFamily(family)

	// Fetch root node from store
	data, err := access.fetch(ctx, rootHash)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch root node: %w", err)
	}
	if data == nil {
		return nil, fmt.Errorf("root node: %w", &MissingNodeError{Hash: rootHash})
	}

	node, err := decodeAndVerifyPrefixNode(data, rootHash)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to deserialize root node: %v", ErrInvalidNodeData, err)
	}

	root, ok := node.(*innerNode)
	if !ok {
		return nil, fmt.Errorf("%w: root node is not an inner node, got %T", ErrInvalidNodeData, node)
	}

	sm := &SHAMap{
		tree: treeState{
			root:    root,
			mapType: mapType,
			state:   stateModifying,
		},
		backing: backingState{
			access:    access,
			fullBelow: familyFullBelowCache(family),
		},
		acquisition: acquisitionState{budget: NewAcquisitionBudget(0)},
	}
	sm.tree.cachedSize.Store(-1)
	return sm, nil
}

func (sm *SHAMap) descend(inner *innerNode, branch int) (mapNode, error) {
	return sm.descendCtx(context.Background(), inner, branch)
}

// descendCtx returns the child node at the given branch of an inner node.
// For backed maps, if the child pointer is nil but the hash is set, the node
// is fetched from the Family and deserialized. Normal reads deliberately do
// not attach that clean node to the tree: mutation walks already retain their
// ancestor path and dirtyUp copies the path before publishing a change. Sync
// walks remain attachable because their acquisition budget owns the loaded
// nodes until the persistence acknowledgement.
func (sm *SHAMap) descendCtx(ctx context.Context, inner *innerNode, branch int) (mapNode, error) {
	return sm.readChild(ctx, inner, branch, sm.tree.state == stateSyncing, ReadForeground)
}

// readChild can fetch a child without attaching it to a shared tree. Serving
// peers uses this mode: a read-only request must not grow all snapshots that
// share the node, bypassing the bounded NodeStore cache and acquisition budget.
func (sm *SHAMap) readChild(ctx context.Context, inner *innerNode, branch int, retain bool, policy ReadPolicy) (mapNode, error) {
	child, hash, hasBranch := inner.LoadChild(branch)
	if child != nil {
		return child, nil
	}

	sm.backing.mu.RLock()
	access := sm.backing.access
	sm.backing.mu.RUnlock()
	if !access.available() {
		return nil, nil
	}

	if !hasBranch || isZeroHash(hash) {
		return nil, nil
	}

	var (
		residency           *CleanResidency
		residencyGeneration uint64
	)
	if !retain && access.residency != nil {
		residency = access.residency
		if node, ok := residency.lookupForPolicy(hash, policy); ok {
			return node, nil
		}
		// Only misses fetch from the Family and therefore need to pin a
		// generation for the subsequent admission attempt.
		residencyGeneration = residency.beginRead()
	}

	var data []byte
	var err error
	if retain {
		data, err = access.fetch(ctx, hash)
	} else {
		data, err = access.fetchWithPolicy(ctx, hash, policy)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to fetch child node %x: %w", [8]byte(hash[:8]), err)
	}
	if data == nil {
		return nil, fmt.Errorf("child node: %w", &MissingNodeError{Hash: hash})
	}

	// Fresh deserialised copy — not shared across SHAMap instances.
	node, body, err := decodeAndVerifyPrefixNodeRecord(data, hash)
	if err != nil {
		return nil, err
	}
	if !retain {
		if residency != nil {
			residency.insertForPolicy(residencyGeneration, hash, body, policy)
		}
		return node, nil
	}

	// If another reader installed a child while we were fetching, return
	// theirs and let ours be GC'd.
	if !sm.retainAcquisitionNode(node) {
		return node, nil
	}
	installed := inner.SetChildIfNil(branch, node)
	if installed == node {
		sm.backing.loads.Add(1)
	} else {
		sm.releaseAcquisitionNode(node)
	}
	return installed, nil
}

// readChildForWire is the bounded serving read path. It checks retained clean
// records before materializing them and requires the Family's strict bounded
// fetch capability for a cold node. The wire walker never falls back to
// access.fetch here: an unbounded backend read would defeat the reply budget.
func (sm *SHAMap) readChildForWire(ctx context.Context, inner *innerNode, branch int, maxWireBytes int) (mapNode, error) {
	child, hash, hasBranch := inner.LoadChild(branch)
	if child != nil {
		return child, nil
	}

	sm.backing.mu.RLock()
	access := sm.backing.access
	sm.backing.mu.RUnlock()
	if !access.available() {
		return nil, nil
	}
	if !hasBranch || isZeroHash(hash) {
		return nil, nil
	}

	var (
		residency           *CleanResidency
		residencyGeneration uint64
	)
	if access.residency != nil {
		residency = access.residency
		if node, hit, tooLarge := residency.lookupForPolicyBounded(hash, ReadPeer, maxWireBytes); hit {
			return node, nil
		} else if tooLarge {
			return nil, ErrWireBudget
		}
		// A miss is the only path that fetches and later admits a record, so
		// avoid taking the generation read lock on every warm peer hit.
		residencyGeneration = residency.beginRead()
	}

	maxPrefixBytes := maxBoundedPrefixBytes(maxWireBytes)
	if maxPrefixBytes == 0 {
		return nil, ErrWireBudget
	}
	data, exceeded, err := access.fetchBounded(ctx, hash, maxPrefixBytes)
	if err != nil {
		return nil, err
	}
	if exceeded || len(data) > maxPrefixBytes {
		return nil, ErrWireBudget
	}
	if data == nil {
		return nil, fmt.Errorf("child node: %w", &MissingNodeError{Hash: hash})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	body, err := decodePrefixBody(data)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to deserialize child node: %v", ErrInvalidNodeData, err)
	}
	dataBytes, err := wireSizeForPrefixBody(body)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to deserialize child node: %v", ErrInvalidNodeData, err)
	}
	if maxWireBytes < wireNodeIDSize || dataBytes > maxWireBytes-wireNodeIDSize {
		return nil, ErrWireBudget
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	node, err := materializeAndVerifyPrefixNode(body, hash)
	if err != nil {
		return nil, err
	}
	if residency != nil {
		residency.insertForPolicy(residencyGeneration, hash, body, ReadPeer)
	}
	return node, nil
}

// FamilyLoadCount returns how many nodes this map has loaded and verified from
// its backing Family. The count includes temporary traversal nodes released
// after their subtrees are proven complete.
func (sm *SHAMap) FamilyLoadCount() uint64 {
	return sm.backing.loads.Load()
}

// Type returns the map type
func (sm *SHAMap) Type() Type {
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()
	return sm.tree.mapType
}

// SetImmutable sets the SHAMap state to immutable
func (sm *SHAMap) SetImmutable() error {
	sm.tree.mu.Lock()
	defer sm.tree.mu.Unlock()

	if sm.tree.state == stateInvalid {
		return fmt.Errorf("%w: cannot set invalid map to immutable", errInvalidState)
	}

	sm.tree.state = stateImmutable
	return nil
}

// SetLedgerSeq sets the ledger sequence number
func (sm *SHAMap) SetLedgerSeq(seq uint32) {
	sm.tree.mu.Lock()
	defer sm.tree.mu.Unlock()
	sm.tree.ledgerSeq = seq
}

// Hash returns the root hash of the SHAMap
func (sm *SHAMap) Hash() ([32]byte, error) {
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()

	if sm.tree.state == stateInvalid {
		return [32]byte{}, fmt.Errorf("%w: cannot get hash of invalid map", errInvalidState)
	}

	return sm.tree.root.Hash(), nil
}

// findItem returns the item with the specified key, or nil if not found.
func (sm *SHAMap) findItem(ctx context.Context, key [32]byte) (*Item, error) {
	if sm.tree.state == stateImmutable && sm.tree.mapType == TypeState {
		child, hash, present := sm.tree.root.LoadChild(getBranchAtDepth(key, 0))
		if present && child == nil && !isZeroHash(hash) {
			sm.backing.mu.RLock()
			access := sm.backing.access
			sm.backing.mu.RUnlock()
			if access.available() && access.residency != nil {
				if item, ok := access.residency.lookupStateItem(hash, key); ok {
					return item, nil
				}
			}
		}
	}
	node, err := sm.walkToKey(ctx, key, nil, false)
	if err != nil {
		return nil, err
	}
	if node == nil {
		return nil, nil
	}

	leaf, ok := node.(mapLeaf)
	if !ok {
		return nil, errInvalidType
	}

	item := leaf.Item()
	itemKey := item.Key()
	if !bytes.Equal(itemKey[:], key[:]) {
		return nil, nil
	}

	return item, nil
}

// Has checks if an item with the given key exists
func (sm *SHAMap) Has(key [32]byte) (bool, error) {
	return sm.HasContext(context.Background(), key)
}

// HasContext checks whether key exists while forwarding ctx to lazy fetches.
func (sm *SHAMap) HasContext(ctx context.Context, key [32]byte) (bool, error) {
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()

	item, err := sm.findItem(ctx, key)
	if err != nil {
		return false, err
	}
	return item != nil, nil
}

// Get returns the item associated with the key
func (sm *SHAMap) Get(key [32]byte) (*Item, bool, error) {
	return sm.GetContext(context.Background(), key)
}

// GetContext returns key's item while forwarding ctx to lazy fetches.
func (sm *SHAMap) GetContext(ctx context.Context, key [32]byte) (*Item, bool, error) {
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()

	item, err := sm.findItem(ctx, key)
	if err != nil {
		return nil, false, err
	}
	return item, item != nil, nil
}

// getLeafNodeType determines the appropriate leaf node type
func (sm *SHAMap) getLeafNodeType() (NodeType, error) {
	switch sm.tree.mapType {
	case TypeTransaction:
		return NodeTypeTransactionNoMeta, nil
	case TypeState:
		return NodeTypeAccountState, nil
	default:
		return NodeType(0), fmt.Errorf("unknown map type: %v", sm.tree.mapType)
	}
}

// createTypedLeaf creates a new leaf node with the specified type
func (sm *SHAMap) createTypedLeaf(nodeType NodeType, item *Item) (mapLeaf, error) {
	return createLeafNode(nodeType, item)
}

// IsBacked returns true if this SHAMap is backed by a NodeStore.
func (sm *SHAMap) IsBacked() bool {
	sm.backing.mu.RLock()
	defer sm.backing.mu.RUnlock()
	return sm.backing.access.available()
}
