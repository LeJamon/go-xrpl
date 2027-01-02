package adaptor

import (
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
)

// AcquireLedger accepts the exact target already resolved by ledger_request.
func (r *Router) AcquireLedger(hash [32]byte, seq uint32, local inbound.LocalLookup) (*ledger.Ledger, map[string]any, error) {
	c := r.catchupReplay
	return c.admission.startGenericAcquisitionWithLocal(hash, seq, local, func(il *inbound.Ledger) {
		c.requestMissingAcquisitionNodes(il, 0)
	})
}
