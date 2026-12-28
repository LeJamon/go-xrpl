package shamap

import (
	"context"
	"fmt"
	"math/bits"
)

// pathEntry represents an entry in the traversal path
type pathEntry struct {
	node   mapNode
	nodeID NodeID
}

// A path can include all 64 inner levels and the leaf at depth 64.
type nodeStack struct {
	entries [maxDepth + 1]pathEntry
	size    int
}

func newNodeStack() *nodeStack {
	return &nodeStack{}
}

func (s *nodeStack) Push(node mapNode, id NodeID) {
	s.entries[s.size] = pathEntry{node, id}
	s.size++
}

func (s *nodeStack) Pop() (mapNode, NodeID, bool) {
	if s.size == 0 {
		return nil, NodeID{}, false
	}
	s.size--
	entry := s.entries[s.size]
	return entry.node, entry.nodeID, true
}

func (s *nodeStack) IsEmpty() bool {
	return s.size == 0
}

func (s *nodeStack) Clear() {
	s.size = 0
}

func (s *nodeStack) Len() int {
	return s.size
}

// walkToKey traverses the tree toward a specific key and returns the leaf node.
// If stack is non-nil, it is filled with the path from root to (but not including)
// the leaf.  If pushLeaf is true, the final leaf is also pushed onto the stack.
func (sm *SHAMap) walkToKey(ctx context.Context, key [32]byte, stack *nodeStack, pushLeaf bool) (mapNode, error) {
	if stack != nil && !stack.IsEmpty() {
		stack.Clear()
	}

	var node mapNode = sm.tree.root
	nodeID := newRootNodeID()

	for {
		inner, ok := node.(*innerNode)
		if !ok {
			break
		}

		if stack != nil {
			stack.Push(node, nodeID)
		}

		branch := selectBranch(nodeID, key)
		if inner.IsEmptyBranch(int(branch)) {
			return nil, nil
		}

		child, err := sm.descendCtx(ctx, inner, int(branch))
		if err != nil {
			return nil, fmt.Errorf("failed to get child: %w", err)
		}
		if child == nil {
			return nil, nil
		}

		node = child
		childNodeID, err := nodeID.childNodeID(branch)
		if err != nil {
			return nil, fmt.Errorf("failed to get child node ID: %w", err)
		}
		nodeID = childNodeID
	}

	if stack != nil && pushLeaf {
		stack.Push(node, nodeID)
	}

	return node, nil
}

// walkLeavesUnsafe visits every leaf in the subtree rooted at start, calling
// fn for each item. If fn returns false iteration stops early. The check on
// ctx fires before each child descend so a long-running scan can be
// interrupted. Caller must hold the read lock.
func (sm *SHAMap) walkLeavesUnsafe(ctx context.Context, start mapNode, fn func(*Item) bool) error {
	_, err := sm.walkLeavesRec(ctx, start, fn)
	return err
}

// walkLeavesRec reports whether the walk should continue into further
// siblings (false once fn has asked to stop).
func (sm *SHAMap) walkLeavesRec(ctx context.Context, node mapNode, fn func(*Item) bool) (bool, error) {
	if node == nil {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	inner, ok := node.(*innerNode)
	if !ok {
		leaf, ok := node.(mapLeaf)
		if !ok {
			return false, errInvalidType
		}
		return fn(leaf.Item()), nil
	}

	for i := range BranchFactor {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		child, err := sm.descendCtx(ctx, inner, i)
		if err != nil {
			return false, fmt.Errorf("failed to get child %d: %w", i, err)
		}
		if child != nil {
			cont, err := sm.walkLeavesRec(ctx, child, fn)
			if err != nil || !cont {
				return cont, err
			}
		}
	}
	return true, nil
}

func (sm *SHAMap) walkLeavesReleasingRec(ctx context.Context, node mapNode, fn func(*Item) bool) (bool, error) {
	if node == nil {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	inner, ok := node.(*innerNode)
	if !ok {
		leaf, ok := node.(mapLeaf)
		if !ok {
			return false, errInvalidType
		}
		return fn(leaf.Item()), nil
	}

	for i := range BranchFactor {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		child, _, present := inner.LoadChild(i)
		if !present {
			continue
		}
		loaded := child == nil
		if loaded {
			var err error
			child, err = sm.descendCtx(ctx, inner, i)
			if err != nil {
				return false, fmt.Errorf("failed to get child %d: %w", i, err)
			}
		}
		if child == nil {
			continue
		}
		cont, err := sm.walkLeavesReleasingRec(ctx, child, fn)
		if loaded {
			sm.releaseChild(inner, i, child)
		}
		if err != nil || !cont {
			return cont, err
		}
	}
	return true, nil
}

// onlyBelow checks if there's exactly one item below the given node
// Returns the item if found, nil if there are 0 or multiple items
func (sm *SHAMap) onlyBelow(node mapNode) (*Item, error) {
	if node == nil {
		return nil, nil
	}

	current := node
	for {
		inner, ok := current.(*innerNode)
		if !ok {
			break
		}

		// Branch occupancy is authoritative even when backed children are
		// not resident. Avoid loading branched subtrees or probing the empty
		// slots at every level of a long single-child path during deletion.
		inner.mu.RLock()
		mask := inner.isBranch
		inner.mu.RUnlock()
		if bits.OnesCount16(mask) != 1 {
			return nil, nil
		}

		branch := bits.TrailingZeros16(mask)
		nextNode, err := sm.descend(inner, branch)
		if err != nil {
			return nil, fmt.Errorf("failed to get child %d: %w", branch, err)
		}

		if nextNode == nil {
			// No children found
			return nil, nil
		}

		current = nextNode
	}

	// Found exactly one leaf
	leaf, ok := current.(mapLeaf)
	if !ok {
		return nil, errInvalidType
	}

	return leaf.Item(), nil
}

// Unbacked maps need completeness hints only when scanning for missing nodes.
// A family supplies its shared cache when it is attached.
func (sm *SHAMap) fullBelowCache() *FullBelowCache {
	sm.backing.mu.Lock()
	defer sm.backing.mu.Unlock()
	if sm.backing.fullBelow == nil {
		sm.backing.fullBelow = NewFullBelowCache()
	}
	return sm.backing.fullBelow
}

func fetchFromStoreForNodePlacementContext(ctx context.Context, sm *SHAMap, access *familyAccess, parent *innerNode, branch int) (mapNode, error) {
	if sm == nil || !access.available() {
		return nil, nil
	}
	child, hash, hasBranch := parent.LoadChild(branch)
	if child != nil {
		return child, nil
	}
	if !hasBranch || isZeroHash(hash) {
		return nil, nil
	}
	data, err := access.fetchForPlacement(ctx, hash)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	node, err := decodeAndVerifyPrefixNode(data, hash)
	if err != nil {
		return nil, err
	}
	sm.backing.loads.Add(1)
	return node, nil
}

func (sm *SHAMap) releaseChild(parent *innerNode, branch int, child mapNode) bool {
	sm.acquisition.attachmentMu.Lock()
	defer sm.acquisition.attachmentMu.Unlock()
	return parent.ReleaseChild(branch, child)
}
