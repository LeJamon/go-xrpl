package jtx

import (
	"strconv"

	"github.com/LeJamon/go-xrpl/internal/tx"
)

// BuilderOptions contains common transaction fields used by test builders.
type BuilderOptions struct {
	Fee      uint64
	Sequence *uint32
	Flags    *uint32
}

// Apply copies the common options to a transaction.
func (o BuilderOptions) Apply(common *tx.Common) {
	common.Fee = strconv.FormatUint(o.Fee, 10)
	if o.Sequence != nil {
		common.SetSequence(*o.Sequence)
	}
	if o.Flags != nil {
		common.SetFlags(*o.Flags)
	}
}
