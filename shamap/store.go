package shamap

import (
	"fmt"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/protocol"
)

// FlushEntry holds a serialized node ready to be written to NodeStore.
type FlushEntry struct {
	Hash      [32]byte // SHAMap node hash (used as key in NodeStore)
	Data      []byte   // SerializeWithPrefix() output
	LedgerSeq uint32
	MapType   Type
}

// DeserializeFromPrefix creates a SHAMap node from prefix-format data,
// returning a read-only NodeReader.
func DeserializeFromPrefix(data []byte) (NodeReader, error) {
	return deserializeFromPrefix(data)
}

// FlushEntryFromWire verifies a wire-format node and converts it to the
// prefix-format representation used by Family implementations.
func FlushEntryFromWire(data []byte, ledgerSeq uint32, mapType Type) (FlushEntry, error) {
	node, err := deserializeNodeFromWire(data)
	if err != nil {
		return FlushEntry{}, err
	}
	if err := node.UpdateHash(); err != nil {
		return FlushEntry{}, err
	}
	return flushEntryForNode(node, ledgerSeq, mapType)
}

func flushEntryForNode(node mapNode, ledgerSeq uint32, mapType Type) (FlushEntry, error) {
	prefixed, err := node.SerializeWithPrefix()
	if err != nil {
		return FlushEntry{}, err
	}
	return FlushEntry{
		Hash:      node.Hash(),
		Data:      prefixed,
		LedgerSeq: ledgerSeq,
		MapType:   mapType,
	}, nil
}

type storedNodeKind uint8

const (
	storedInner storedNodeKind = iota + 1
	storedAccountState
	storedTransaction
	storedTransactionWithMeta
)

type prefixNodeBody struct {
	kind    storedNodeKind
	payload []byte
	key     [32]byte
}

func clonePrefixNodeBody(body prefixNodeBody) prefixNodeBody {
	payload := make([]byte, len(body.payload))
	copy(payload, body.payload)
	return prefixNodeBody{kind: body.kind, payload: payload, key: body.key}
}

func deserializeFromPrefix(data []byte) (mapNode, error) {
	body, err := decodePrefixBody(data)
	if err != nil {
		return nil, err
	}
	return materializePrefixNode(body)
}

func decodePrefixBody(data []byte) (prefixNodeBody, error) {
	if len(data) < 4 {
		return prefixNodeBody{}, fmt.Errorf("data too short for prefix: %d bytes", len(data))
	}

	var prefix [4]byte
	copy(prefix[:], data[:4])

	var body prefixNodeBody
	switch prefix {
	case protocol.HashPrefixInnerNode():
		if len(data) != fullInnerSerializedSize {
			return prefixNodeBody{}, fmt.Errorf("invalid inner node prefix data size: expected %d, got %d", fullInnerSerializedSize, len(data))
		}
		return prefixNodeBody{kind: storedInner, payload: data[4:]}, nil
	case protocol.HashPrefixLeafNode():
		if len(data) < 4+32 {
			return prefixNodeBody{}, fmt.Errorf("account state prefix data too short: %d bytes", len(data))
		}
		body.kind = storedAccountState
		keyStart := len(data) - 32
		body.payload = data[4:keyStart]
		copy(body.key[:], data[keyStart:])
		if isZeroHash(body.key) {
			return prefixNodeBody{}, fmt.Errorf("invalid account state: zero key")
		}
	case protocol.HashPrefixTransactionID():
		if len(data) <= 4 {
			return prefixNodeBody{}, fmt.Errorf("transaction prefix data too short: %d bytes", len(data))
		}
		body = prefixNodeBody{kind: storedTransaction, payload: data[4:]}
	case protocol.HashPrefixTxNode():
		if len(data) < 4+32 {
			return prefixNodeBody{}, fmt.Errorf("transaction+meta prefix data too short: %d bytes", len(data))
		}
		body.kind = storedTransactionWithMeta
		keyStart := len(data) - 32
		body.payload = data[4:keyStart]
		copy(body.key[:], data[keyStart:])
	default:
		return prefixNodeBody{}, fmt.Errorf("unknown hash prefix: %x", prefix)
	}
	if len(body.payload) > MaxItemBytes {
		return prefixNodeBody{}, errItemTooLarge
	}
	return body, nil
}

func decodeInnerBranches(body prefixNodeBody, hashes *[BranchFactor][32]byte) (uint16, error) {
	if body.kind != storedInner || len(body.payload) != BranchFactor*32 {
		return 0, fmt.Errorf("invalid inner node body")
	}
	var branches uint16
	for branch := range BranchFactor {
		start := branch * 32
		copy(hashes[branch][:], body.payload[start:start+32])
		if !isZeroHash(hashes[branch]) {
			branches |= 1 << branch
		}
	}
	return branches, nil
}

func materializePrefixNode(body prefixNodeBody) (mapNode, error) {
	if body.kind == storedInner {
		return materializeInnerNode(body, nil)
	}

	var (
		node *leafNode
		err  error
	)
	switch body.kind {
	case storedAccountState:
		node, err = newAccountStateLeafNode(NewItem(body.key, body.payload))
	case storedTransaction:
		key := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), body.payload)
		node, err = newTransactionLeafNode(NewItem(key, body.payload))
	case storedTransactionWithMeta:
		node, err = newTransactionWithMetaLeafNode(NewItem(body.key, body.payload))
	default:
		return nil, fmt.Errorf("unknown stored node kind: %d", body.kind)
	}
	if err != nil {
		return nil, err
	}
	node.SetDirty(false)
	return node, nil
}

// materializeOwnedPrefixNode builds a node from a caller-owned body. The body
// must not be reused after this call because leaf nodes take ownership of its
// payload slice; this avoids copying a cache hit a second time after the cache
// mutex has been released.
func materializeOwnedPrefixNode(body prefixNodeBody, cachedHash *[32]byte) (mapNode, error) {
	if body.kind == storedInner {
		return materializeInnerNode(body, cachedHash)
	}
	if len(body.payload) > MaxItemBytes {
		return nil, errItemTooLarge
	}
	if len(body.payload) < 12 {
		return nil, errItemTooSmall
	}

	var (
		kind leafKind
		key  = body.key
	)
	switch body.kind {
	case storedAccountState:
		if isZeroHash(key) {
			return nil, fmt.Errorf("invalid account state: zero key")
		}
		kind = leafAccountState
	case storedTransaction:
		kind = leafTransaction
		if cachedHash != nil && !isZeroHash(*cachedHash) {
			key = *cachedHash
		} else {
			key = sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), body.payload)
		}
	case storedTransactionWithMeta:
		kind = leafTransactionWithMeta
	default:
		return nil, fmt.Errorf("unknown stored node kind: %d", body.kind)
	}

	node := &leafNode{item: &Item{key: key, data: body.payload}, kind: kind}
	if cachedHash != nil && !isZeroHash(*cachedHash) {
		node.hash = *cachedHash
	} else if err := node.UpdateHash(); err != nil {
		return nil, fmt.Errorf("failed to update leaf node hash: %w", err)
	}
	node.SetDirty(false)
	return node, nil
}

func materializeInnerNode(body prefixNodeBody, cachedHash *[32]byte) (mapNode, error) {
	node := &innerNode{}
	branches, err := decodeInnerBranches(body, &node.hashes)
	if err != nil {
		return nil, err
	}
	node.isBranch = branches
	if branches != 0 && cachedHash != nil && !isZeroHash(*cachedHash) {
		node.hash = *cachedHash
		return node, nil
	}
	if err := node.UpdateHash(); err != nil {
		return nil, fmt.Errorf("failed to update inner node hash: %w", err)
	}
	return node, nil
}

// wireSizeForPrefixBody returns the exact SerializeForWire payload size for a
// validated prefix record without materializing a node. Prefix records for
// leaf nodes carry three bytes more than their wire form; inner records carry
// all sixteen child hashes even when the compressed wire form is smaller.
func wireSizeForPrefixBody(body prefixNodeBody) (int, error) {
	switch body.kind {
	case storedInner:
		if len(body.payload) != BranchFactor*32 {
			return 0, fmt.Errorf("invalid inner node body")
		}
		var branches int
		for branch := range BranchFactor {
			start := branch * 32
			if !isZeroHash([32]byte(body.payload[start : start+32])) {
				branches++
			}
		}
		if branches == 0 {
			return 0, errEmptyNonRoot
		}
		if branches < 12 {
			return branches*33 + 1, nil
		}
		return BranchFactor*32 + 1, nil
	case storedAccountState, storedTransactionWithMeta:
		return len(body.payload) + 33, nil
	case storedTransaction:
		return len(body.payload) + 1, nil
	default:
		return 0, fmt.Errorf("unknown stored node kind: %d", body.kind)
	}
}

func decodeAndVerifyPrefixNode(data []byte, expected [32]byte) (mapNode, error) {
	node, _, err := decodeAndVerifyPrefixNodeRecord(data, expected)
	return node, err
}

func decodeAndVerifyPrefixNodeRecord(data []byte, expected [32]byte) (mapNode, prefixNodeBody, error) {
	body, err := decodePrefixBody(data)
	if err != nil {
		return nil, prefixNodeBody{}, fmt.Errorf("%w: failed to deserialize child node: %v", ErrInvalidNodeData, err)
	}
	node, err := materializeAndVerifyPrefixNode(body, expected)
	if err != nil {
		return nil, prefixNodeBody{}, err
	}
	return node, body, nil
}

func materializeAndVerifyPrefixNode(body prefixNodeBody, expected [32]byte) (mapNode, error) {
	node, err := materializePrefixNode(body)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to deserialize child node: %v", ErrInvalidNodeData, err)
	}
	if actual := node.Hash(); actual != expected {
		return nil, fmt.Errorf("%w: child node hash mismatch: expected %x, got %x", ErrInvalidNodeData, expected[:8], actual[:8])
	}
	return node, nil
}
