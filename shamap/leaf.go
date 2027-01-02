package shamap

import (
	"fmt"
	"sync"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/protocol"
)

// leafKind discriminates the three flavours of SHAMap leaf node.
type leafKind uint8

const (
	leafAccountState        leafKind = iota + 1
	leafTransaction                  // without metadata
	leafTransactionWithMeta          // with metadata
)

// leafKindInfo holds the protocol attributes that distinguish the leaf
// flavours. leafKinds is indexed by leafKind value (1..3); index 0 is
// unused, so an out-of-range kind panics uniformly across all accessors.
type leafKindInfo struct {
	nodeType   NodeType
	hashPrefix []byte
	wireType   protocol.WireType
	keyOnWire  bool
	label      string
}

var leafKinds = [...]leafKindInfo{
	leafAccountState: {
		nodeType:   NodeTypeAccountState,
		hashPrefix: protocol.HashPrefixLeafNode().Bytes(),
		wireType:   protocol.WireTypeAccountState,
		keyOnWire:  true,
		label:      "AccountStateLeafNode",
	},
	leafTransaction: {
		nodeType:   NodeTypeTransactionNoMeta,
		hashPrefix: protocol.HashPrefixTransactionID().Bytes(),
		wireType:   protocol.WireTypeTransaction,
		keyOnWire:  false,
		label:      "TransactionLeafNode",
	},
	leafTransactionWithMeta: {
		nodeType:   NodeTypeTransactionWithMeta,
		hashPrefix: protocol.HashPrefixTxNode().Bytes(),
		wireType:   protocol.WireTypeTransactionWithMeta,
		keyOnWire:  true,
		label:      "TransactionWithMetaLeafNode",
	},
}

// LeafReader is the read-only view of a leaf node returned to callers outside
// the package: the node's identity plus its stored Item, without the
// item-replacement or hashing mutators.
type LeafReader interface {
	NodeReader
	Item() *Item
}

// mapLeaf is the mutable interface implemented by leaf nodes owned by a SHAMap.
type mapLeaf interface {
	mapNode
	Item() *Item
}

// leafNode is the single leaf implementation for all three
// flavours.  Which hash prefix, wire format, and node type to use is
// dispatched on kind.
type leafNode struct {
	baseNode
	mu   sync.RWMutex
	item *Item
	kind leafKind
}

const minItemBytes = 12

// newLeafNode is the common constructor.
func newLeafNode(kind leafKind, item *Item) (*leafNode, error) {
	return newLeafNodeWithHash(kind, item, nil)
}

func newLeafNodeWithHash(kind leafKind, item *Item, cachedHash *[32]byte) (*leafNode, error) {
	if item == nil {
		return nil, errNilItem
	}
	if item.DataSize() < minItemBytes {
		return nil, errItemTooSmall
	}
	return buildLeafNode(kind, item, cachedHash)
}

func buildLeafNode(kind leafKind, item *Item, cachedHash *[32]byte) (*leafNode, error) {
	n := &leafNode{
		item: item,
		kind: kind,
	}
	if cachedHash != nil && !isZeroHash(*cachedHash) {
		n.hash = *cachedHash
		return n, nil
	}
	n.SetDirty(true)
	if err := n.UpdateHash(); err != nil {
		return nil, fmt.Errorf("failed to update hash: %w", err)
	}
	return n, nil
}

// newAccountStateLeafNode creates a new account state leaf node.
func newAccountStateLeafNode(item *Item) (*leafNode, error) {
	return newLeafNode(leafAccountState, item)
}

// newTransactionLeafNode creates a new transaction leaf node (without metadata).
func newTransactionLeafNode(item *Item) (*leafNode, error) {
	return newLeafNode(leafTransaction, item)
}

// newTransactionWithMetaLeafNode creates a new transaction+metadata leaf node.
func newTransactionWithMetaLeafNode(item *Item) (*leafNode, error) {
	return newLeafNode(leafTransactionWithMeta, item)
}

// Hash returns the node's hash under the node lock, so readers on a
// structurally-shared subtree never race a concurrent recompute.
func (n *leafNode) Hash() [32]byte {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.hash
}

// Item returns the item stored in this leaf node.
func (n *leafNode) Item() *Item {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.item
}

// UpdateHash recomputes the node's hash from its item.
func (n *leafNode) UpdateHash() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.updateHashUnsafe()
}

func (n *leafNode) updateHashUnsafe() error {
	if n.item == nil {
		return errNilItem
	}
	if n.keyOnWire() {
		key := n.item.Key()
		return n.setHash(n.hashPrefix(), n.item.dataBytes(), key[:])
	}
	return n.setHash(n.hashPrefix(), n.item.dataBytes())
}

// Type returns the SHAMap node type.
func (n *leafNode) Type() NodeType {
	return leafKinds[n.kind].nodeType
}

// hashPrefix returns the 4-byte hash prefix used for SerializeWithPrefix.
func (n *leafNode) hashPrefix() []byte {
	return leafKinds[n.kind].hashPrefix
}

// keyOnWire reports whether the wire/prefix format includes the key.
func (n *leafNode) keyOnWire() bool {
	return leafKinds[n.kind].keyOnWire
}

// SerializeForWire returns the leaf's wire-format encoding.
func (n *leafNode) SerializeForWire() ([]byte, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.item == nil {
		return nil, errNilItem
	}
	return encodeWireLeaf(n.kind, n.item.key, n.item.dataBytes()), nil
}

func encodeWireLeaf(kind leafKind, key [32]byte, data []byte) []byte {
	info := leafKinds[kind]
	size := len(data) + 1
	if info.keyOnWire {
		size += len(key)
	}
	wire := make([]byte, size)
	offset := copy(wire, data)
	if info.keyOnWire {
		copy(wire[offset:], key[:])
	}
	wire[size-1] = byte(info.wireType)
	return wire
}

// SerializeWithPrefix returns the leaf prefixed with its hash prefix, in the
// form hashed to produce the node hash.
func (n *leafNode) SerializeWithPrefix() ([]byte, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.item == nil {
		return nil, errNilItem
	}
	data := n.item.dataBytes()
	if n.keyOnWire() {
		key := n.item.Key()
		result := make([]byte, 0, 4+len(data)+32)
		result = append(result, n.hashPrefix()...)
		result = append(result, data...)
		result = append(result, key[:]...)
		return result, nil
	}
	result := make([]byte, 0, 4+len(data))
	result = append(result, n.hashPrefix()...)
	result = append(result, data...)
	return result, nil
}

// newAccountStateLeafFromWire creates a leafNode from wire format data
// for an account-state leaf.
func newAccountStateLeafFromWire(data []byte) (*leafNode, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty wire data")
	}
	wireType := protocol.WireType(data[len(data)-1])
	if wireType != protocol.WireTypeAccountState {
		return nil, fmt.Errorf("invalid wire type for account state: %d", wireType)
	}
	nodeData := data[:len(data)-1]
	if len(nodeData) < 32 {
		return nil, fmt.Errorf("account state data too short")
	}
	keyStart := len(nodeData) - 32
	var key [32]byte
	copy(key[:], nodeData[keyStart:])
	if isZeroHash(key) {
		return nil, fmt.Errorf("invalid account state: zero key")
	}
	stateData := nodeData[:keyStart]
	item := NewItem(key, stateData)
	if item == nil {
		return nil, errItemTooLarge
	}
	node, err := newLeafNode(leafAccountState, item)
	if err != nil {
		return nil, err
	}
	node.SetDirty(false)
	return node, nil
}

// NewTransactionLeafFromWire creates a transaction leaf (without metadata)
// from wire format data. The key is derived by hashing the data. It returns a
// read-only LeafReader; the mutable node is used only within the package.
func NewTransactionLeafFromWire(data []byte) (LeafReader, error) {
	return newTransactionLeafFromWire(data)
}

func newTransactionLeafFromWire(data []byte) (*leafNode, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty wire data")
	}
	wireType := protocol.WireType(data[len(data)-1])
	if wireType != protocol.WireTypeTransaction {
		return nil, fmt.Errorf("invalid wire type for transaction: %d", wireType)
	}
	nodeData := data[:len(data)-1]
	key := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), nodeData)
	item := NewItem(key, nodeData)
	if item == nil {
		return nil, errItemTooLarge
	}
	node, err := newLeafNode(leafTransaction, item)
	if err != nil {
		return nil, err
	}
	node.SetDirty(false)
	return node, nil
}

// newTransactionWithMetaLeafFromWire creates a leafNode from wire format
// data for a transaction+metadata leaf.
func newTransactionWithMetaLeafFromWire(data []byte) (*leafNode, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty wire data")
	}
	wireType := protocol.WireType(data[len(data)-1])
	if wireType != protocol.WireTypeTransactionWithMeta {
		return nil, fmt.Errorf("invalid wire type for transaction with meta: %d", wireType)
	}
	nodeData := data[:len(data)-1]
	if len(nodeData) < 32 {
		return nil, fmt.Errorf("transaction with meta data too short")
	}
	keyStart := len(nodeData) - 32
	var key [32]byte
	copy(key[:], nodeData[keyStart:])
	txData := nodeData[:keyStart]
	item := NewItem(key, txData)
	if item == nil {
		return nil, errItemTooLarge
	}
	node, err := newLeafNode(leafTransactionWithMeta, item)
	if err != nil {
		return nil, err
	}
	node.SetDirty(false)
	return node, nil
}

// createLeafNode creates the appropriate leaf node type for the given node type.
func createLeafNode(nodeType NodeType, item *Item) (mapLeaf, error) {
	if item == nil {
		return nil, errNilItem
	}
	switch nodeType {
	case NodeTypeAccountState:
		return newAccountStateLeafNode(item)
	case NodeTypeTransactionNoMeta:
		return newTransactionLeafNode(item)
	case NodeTypeTransactionWithMeta:
		return newTransactionWithMetaLeafNode(item)
	default:
		return nil, fmt.Errorf("invalid node type for leaf: %v", nodeType)
	}
}
