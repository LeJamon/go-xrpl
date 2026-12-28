package shamap

import (
	"bytes"
	"context"
	"sync"
)

// HasResidentOnlyLeaves reports whether the live tree holds leaves that cannot
// be reloaded from their stored prefix encoding.
func (sm *SHAMap) HasResidentOnlyLeaves() bool {
	if sm == nil {
		return false
	}
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()
	return sm.tree.root != nil && needsResidency(sm.tree.root)
}

// ResidentNode follows only paths to live leaves that cannot be decoded cold.
type ResidentNode struct {
	node mapNode
}

// ResidentStateRoot captures the live paths and their backing, if any.
func (sm *SHAMap) ResidentStateRoot() (*ResidentNode, Family) {
	if sm == nil {
		return nil, nil
	}
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()
	if sm.tree.mapType != TypeState || sm.tree.root == nil || !needsResidency(sm.tree.root) {
		return nil, nil
	}
	root := &ResidentNode{node: sm.tree.root}
	sm.backing.mu.RLock()
	defer sm.backing.mu.RUnlock()
	if !sm.backing.access.available() {
		return root, nil
	}
	return root, sm.backing.access.Family
}

// Child returns nil once the walk leaves a resident path.
func (r *ResidentNode) Child(branch int) *ResidentNode {
	if r == nil {
		return nil
	}
	inner, ok := r.node.(*innerNode)
	if !ok {
		return nil
	}
	child, err := inner.Child(branch)
	if err != nil || !needsResidency(child) {
		return nil
	}
	return &ResidentNode{node: child}
}

// MatchLeaf returns the live leaf only for its exact stored encoding.
func (r *ResidentNode) MatchLeaf(data []byte) LeafReader {
	if r == nil {
		return nil
	}
	leaf, ok := r.node.(*leafNode)
	if !ok {
		return nil
	}
	prefix, err := leaf.SerializeWithPrefix()
	if err != nil || !bytes.Equal(data, prefix) {
		return nil
	}
	return leaf
}

// ReopenState reuses a live leaf in an older tree. Its path may have split
// or collapsed, so follow the stored hashes independently of the live path.
func (r *ResidentNode) ReopenState(ctx context.Context, root [32]byte, family Family, key [32]byte) (*SHAMap, error) {
	for depth := 0; r != nil && depth < maxDepth; depth++ {
		if _, ok := r.node.(*leafNode); ok {
			break
		}
		r = r.Child(getBranchAtDepth(key, depth))
	}
	if r == nil {
		return nil, ErrInvalidNodeData
	}
	leaf, ok := r.node.(*leafNode)
	if !ok || leaf.Type() != NodeTypeAccountState || leaf.Item().Key() != key {
		return nil, ErrInvalidNodeData
	}
	sm, err := NewFromRootHashContext(ctx, TypeState, root, family)
	if err != nil {
		return nil, err
	}
	// Each inner node is private to the new map until the whole path matches.
	parent := sm.tree.root
	for depth := range maxDepth {
		branch := getBranchAtDepth(key, depth)
		hash := parent.hashes[branch]
		if isZeroHash(hash) {
			return nil, ErrInvalidNodeData
		}
		data, err := family.Fetch(ctx, hash)
		if err != nil {
			return nil, err
		}
		if data == nil {
			return nil, &MissingNodeError{Hash: hash}
		}
		parent.pinned |= 1 << branch
		if hash == leaf.Hash() {
			if r.MatchLeaf(data) == nil {
				return nil, ErrInvalidNodeData
			}
			parent.children[branch] = leaf
			return sm, nil
		}
		child, err := decodeAndVerifyPrefixNode(data, hash)
		if err != nil {
			return nil, err
		}
		inner, ok := child.(*innerNode)
		if !ok {
			return nil, ErrInvalidNodeData
		}
		parent.children[branch] = inner
		parent = inner
	}
	return nil, ErrInvalidNodeData
}

// CleanResidencyRelease is a one-shot proof that a particular backed-map root
// may be detached after the caller's storage durability fence completes. It
// is intentionally separate from acquisition acknowledgement, which also
// updates scanner and full-below state.
type CleanResidencyRelease struct {
	sm       *SHAMap
	access   *familyAccess
	root     *innerNode
	rootHash [32]byte

	mu           sync.Mutex
	acknowledged bool
}

// Family returns the exact Family binding captured by the token. Callers can
// compare it with the service's canonical backend before acknowledging a
// durable completion.
func (token *CleanResidencyRelease) Family() Family {
	if token == nil || token.access == nil {
		return nil
	}
	return token.access.Family
}

// PrepareCleanResidencyRelease captures the current Family binding and root.
// The caller should invoke it before storing a pending root and acknowledge
// the token only after the service has completed its durable-generation and
// header fence. A nil result means the map has no bound Family or root.
func (sm *SHAMap) PrepareCleanResidencyRelease() *CleanResidencyRelease {
	if sm == nil {
		return nil
	}
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()
	sm.backing.mu.RLock()
	defer sm.backing.mu.RUnlock()
	// Syncing nodes are owned by the acquisition budget and may still be
	// attached or replaced by the sync pipeline. Ordinary residency cleanup
	// must not detach that graph; the acquisition acknowledgement path owns it.
	if sm.tree.state == stateSyncing || !sm.backing.access.available() || sm.tree.root == nil || sm.tree.root.IsEmpty() {
		return nil
	}
	return &CleanResidencyRelease{
		sm:       sm,
		access:   sm.backing.access,
		root:     sm.tree.root,
		rootHash: sm.tree.root.Hash(),
	}
}

// AcknowledgeCleanResidencyRelease validates token identity and detaches the
// captured root's clean descendants. A changed Family, root, or root hash
// invalidates the token and leaves all pointers in place. The token is
// consumed on either outcome so a stale completion cannot be retried later.
func (sm *SHAMap) AcknowledgeCleanResidencyRelease(token *CleanResidencyRelease) bool {
	if sm == nil || token == nil || token.sm != sm {
		return false
	}
	token.mu.Lock()
	if token.acknowledged {
		token.mu.Unlock()
		return false
	}
	token.acknowledged = true
	token.mu.Unlock()

	sm.acquisition.walkMu.Lock()
	defer sm.acquisition.walkMu.Unlock()
	sm.tree.mu.Lock()
	defer sm.tree.mu.Unlock()
	sm.backing.mu.RLock()
	defer sm.backing.mu.RUnlock()
	access := sm.backing.access
	root := sm.tree.root
	valid := sm.tree.state != stateSyncing && access == token.access && root == token.root && access.available() &&
		root != nil && !root.IsDirty() && root.Hash() == token.rootHash
	if valid {
		root.ReleaseChildren()
	}
	return valid
}
