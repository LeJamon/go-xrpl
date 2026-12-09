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

// nodeStack holds the path from the root to a node during tree traversal
type nodeStack struct {
	entries []pathEntry
}

// newNodeStack creates a new empty node stack
func newNodeStack() *nodeStack {
	return &nodeStack{
		entries: make([]pathEntry, 0, maxDepth),
	}
}

// Push adds a node and its ID to the stack
func (s *nodeStack) Push(node mapNode, id NodeID) {
	s.entries = append(s.entries, pathEntry{node, id})
}

// Pop removes and returns the top node and ID from the stack
func (s *nodeStack) Pop() (mapNode, NodeID, bool) {
	if len(s.entries) == 0 {
		return nil, NodeID{}, false
	}

	idx := len(s.entries) - 1
	entry := s.entries[idx]
	s.entries = s.entries[:idx]

	return entry.node, entry.nodeID, true
}

// IsEmpty returns true if the stack is empty
func (s *nodeStack) IsEmpty() bool {
	return len(s.entries) == 0
}

// Clear removes all entries from the stack
func (s *nodeStack) Clear() {
	s.entries = s.entries[:0]
}

// Len returns the number of entries in the stack
func (s *nodeStack) Len() int {
	return len(s.entries)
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

// boundBelow returns the extreme leaf below the given node: the
// smallest-key leaf when ascending is true (branch 0 first), the
// largest-key leaf otherwise (branch 15 first). A non-empty branch whose
// child cannot be loaded is an error, matching rippled's descendThrow in
// belowHelper (SHAMap.cpp:481).
func (sm *SHAMap) boundBelowCtx(ctx context.Context, node mapNode, ascending bool) (mapLeaf, error) {
	inner, ok := node.(*innerNode)
	if !ok {
		leaf, _ := node.(mapLeaf)
		return leaf, nil
	}

	start, end, step := 0, BranchFactor, 1
	if !ascending {
		start, end, step = BranchFactor-1, -1, -1
	}
	for i := start; i != end; i += step {
		child, err := sm.descendCtx(ctx, inner, i)
		if err != nil {
			return nil, err
		}
		if child != nil {
			result, err := sm.boundBelowCtx(ctx, child, ascending)
			if err != nil {
				return nil, err
			}
			if result != nil {
				return result, nil
			}
		}
	}
	return nil, nil
}

// fullBelowContext returns the generation and cache a walk over sm should
// use. Every constructed SHAMap installs a cache, but defend against a
// zero-value map by falling back to generation 0 (which no node ever
// matches, disabling the prune) and a nil cache.
func fullBelowContext(sm *SHAMap) (uint32, *FullBelowCache, func()) {
	if sm == nil {
		return 0, nil, func() {}
	}
	sm.backing.mu.RLock()
	cache := sm.backing.fullBelow
	sm.backing.mu.RUnlock()
	if cache == nil {
		return 0, nil, func() {}
	}
	gen, done := cache.Begin()
	return gen, cache, done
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
