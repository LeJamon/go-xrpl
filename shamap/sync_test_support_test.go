package shamap

import "context"

func (sm *SHAMap) walkMapParallel(maxMissing int, filter SyncFilter) []MissingNode {
	missing, _ := sm.walkMapParallelContext(context.Background(), maxMissing, filter)
	return missing
}
