package shamap

import (
	"bytes"
	"context"
)

// Iterator visits items in ascending key order. A bound lookup positions it
// on the first result. Check Err after Valid becomes false.
type Iterator struct {
	sm      *SHAMap
	current *Item
	err     error
	ctx     context.Context

	// Each frame records the branch taken to reach the current item.
	// Keep the path local to this iterator, including for lazy reads.
	path  [maxDepth]iterStackEntry
	depth int
}

const (
	iterForward  = 1
	iterBackward = -1
)

type iterStackEntry struct {
	node   *innerNode
	branch int
}

// Next advances to the next greater key. It returns false on exhaustion or error.
func (it *Iterator) Next() bool {
	if !it.Valid() {
		return false
	}

	it.sm.tree.mu.RLock()
	defer it.sm.tree.mu.RUnlock()

	// A write or SetFamily can replace the root between calls.
	if it.depth > 0 && it.sm.tree.state == stateImmutable && it.path[0].node == it.sm.tree.root {
		it.current, it.err = it.stepLocked(iterForward)
		if it.err != nil {
			it.clearPath()
		}
	} else {
		it.seekLocked(it.current.Key(), iterForward)
	}
	return it.Valid()
}

// Item returns the current item, or nil if the iterator is invalid.
func (it *Iterator) Item() *Item {
	return it.current
}

// Err returns any error that occurred during iteration.
func (it *Iterator) Err() error {
	return it.err
}

// Valid returns true if the iterator is positioned at a valid item.
func (it *Iterator) Valid() bool {
	return it.current != nil && it.err == nil
}

// UpperBound returns an iterator positioned at the first key strictly above id.
func (sm *SHAMap) UpperBound(id [32]byte) *Iterator {
	return sm.UpperBoundContext(context.Background(), id)
}

// UpperBoundContext forwards ctx to the initial seek and subsequent steps.
func (sm *SHAMap) UpperBoundContext(ctx context.Context, id [32]byte) *Iterator {
	return sm.boundIterator(ctx, id, iterForward)
}

// LowerBound returns an iterator positioned at the greatest key strictly below
// id. Next advances in ascending order, including id itself when present.
func (sm *SHAMap) LowerBound(id [32]byte) *Iterator {
	return sm.LowerBoundContext(context.Background(), id)
}

// LowerBoundContext forwards ctx to the initial seek and subsequent steps.
func (sm *SHAMap) LowerBoundContext(ctx context.Context, id [32]byte) *Iterator {
	return sm.boundIterator(ctx, id, iterBackward)
}

func (sm *SHAMap) boundIterator(ctx context.Context, id [32]byte, direction int) *Iterator {
	it := &Iterator{sm: sm, ctx: ctx}
	sm.tree.mu.RLock()
	defer sm.tree.mu.RUnlock()
	it.seekLocked(id, direction)
	return it
}

func (it *Iterator) seekLocked(id [32]byte, direction int) {
	it.clearPath()
	it.current, it.err = it.boundLocked(id, direction)
	if it.sm.tree.state != stateImmutable || !it.Valid() {
		it.clearPath()
	}
}

func (it *Iterator) clearPath() {
	clear(it.path[:it.depth])
	it.depth = 0
}

// Follow id until its branch is empty or ends in a leaf. A compressed path
// can end at a different key which already satisfies the requested bound.
func (it *Iterator) boundLocked(id [32]byte, direction int) (*Item, error) {
	inner := it.sm.tree.root
	for inner != nil {
		if err := it.ctx.Err(); err != nil {
			return nil, err
		}
		if it.depth == maxDepth {
			return nil, errMaxDepthExceeded
		}
		branch := getBranchAtDepth(id, it.depth)
		it.path[it.depth] = iterStackEntry{inner, branch}
		it.depth++
		child, err := it.sm.descendCtx(it.ctx, inner, branch)
		if err != nil {
			return nil, err
		}
		if child == nil {
			break
		}
		if leaf, ok := child.(mapLeaf); ok {
			if item := leaf.Item(); item != nil && compareKeys(item.Key(), id) == direction {
				return item, nil
			}
			break
		}
		var ok bool
		inner, ok = child.(*innerNode)
		if !ok {
			return nil, errInvalidType
		}
	}
	return it.stepLocked(direction)
}

// stepLocked climbs to the next sibling and follows its extreme branch,
// keeping the entire descent so the next step can resume inside that subtree.
func (it *Iterator) stepLocked(direction int) (*Item, error) {
	for it.depth > 0 {
		if err := it.ctx.Err(); err != nil {
			return nil, err
		}
		frame := &it.path[it.depth-1]
		frame.branch += direction
		if frame.branch < 0 || frame.branch >= BranchFactor {
			*frame = iterStackEntry{}
			it.depth--
			continue
		}
		if frame.node.IsEmptyBranch(frame.branch) {
			continue
		}
		child, err := it.sm.descendCtx(it.ctx, frame.node, frame.branch)
		if err != nil {
			return nil, err
		}
		switch n := child.(type) {
		case nil:
			continue
		case mapLeaf:
			return n.Item(), nil
		case *innerNode:
			if it.depth == maxDepth {
				return nil, errMaxDepthExceeded
			}
			branch := -1
			if direction == iterBackward {
				branch = BranchFactor
			}
			it.path[it.depth] = iterStackEntry{n, branch}
			it.depth++
		default:
			return nil, errInvalidType
		}
	}
	return nil, nil
}

func compareKeys(a, b [32]byte) int {
	return bytes.Compare(a[:], b[:])
}
