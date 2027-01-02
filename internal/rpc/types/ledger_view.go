package types

import "context"

type ledgerViewKey struct{}

type selectedLedgerView struct {
	view      LedgerStateView
	validated bool
}

// WithLedgerView keeps state queries on the snapshot used for the response metadata.
func WithLedgerView(ctx context.Context, view LedgerStateView, validated bool) context.Context {
	return context.WithValue(ctx, ledgerViewKey{}, selectedLedgerView{view, validated})
}

func LedgerViewFromContext(ctx context.Context) (LedgerStateView, bool) {
	selected, _ := ctx.Value(ledgerViewKey{}).(selectedLedgerView)
	return selected.view, selected.validated
}
