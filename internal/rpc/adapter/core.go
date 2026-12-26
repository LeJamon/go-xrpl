package adapter

import (
	"context"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// LedgerServiceAdapter adapts the ledger service to the RPC LedgerService interface
type LedgerServiceAdapter struct {
	svc           Backend
	txBroadcaster func(txBlob []byte) // called after successful submit to relay tx to peers
}

var _ types.LedgerService = (*LedgerServiceAdapter)(nil)
var _ types.LedgerReadService = (*LedgerServiceAdapter)(nil)
var _ types.LedgerMutationService = (*LedgerServiceAdapter)(nil)
var _ types.LedgerNavigator = (*LedgerServiceAdapter)(nil)
var _ types.LedgerAccessor = (*LedgerServiceAdapter)(nil)
var _ types.TransactionSubmitter = (*LedgerServiceAdapter)(nil)
var _ types.AccountQuerier = (*LedgerServiceAdapter)(nil)
var _ types.OwnerDirectoryReader = (*LedgerServiceAdapter)(nil)
var _ types.TxTablesProvider = (*LedgerServiceAdapter)(nil)
var _ types.RangedTransactionLookup = (*LedgerServiceAdapter)(nil)
var _ types.LedgerContextReader = (*LedgerServiceAdapter)(nil)
var _ types.LedgerViewSource = (*LedgerServiceAdapter)(nil)
var _ types.LedgerShortcutSource = (*LedgerServiceAdapter)(nil)
var _ types.TransactionRulesSource = (*LedgerServiceAdapter)(nil)

// NewLedgerServiceAdapter creates a new adapter
func NewLedgerServiceAdapter(svc Backend) *LedgerServiceAdapter {
	if isNilBackend(svc) {
		svc = nil
	}
	return &LedgerServiceAdapter{svc: svc}
}

// SetTxBroadcaster sets the callback for relaying submitted transactions to P2P peers.
// Called during server startup once the overlay is available.
func (a *LedgerServiceAdapter) SetTxBroadcaster(fn func(txBlob []byte)) {
	a.txBroadcaster = fn
}

// GetCurrentLedgerIndex returns the current open ledger index
func (a *LedgerServiceAdapter) GetCurrentLedgerIndex() uint32 {
	return a.svc.GetCurrentLedgerIndex()
}

// GetClosedLedgerIndex returns the last closed ledger index
func (a *LedgerServiceAdapter) GetClosedLedgerIndex() uint32 {
	return a.svc.GetClosedLedgerIndex()
}

// GetValidatedLedgerIndex returns the highest validated ledger index
func (a *LedgerServiceAdapter) GetValidatedLedgerIndex() uint32 {
	return a.svc.GetValidatedLedgerIndex()
}

// GetValidatedLedgerAge returns the age of trusted validation used for RPC
// ledger-admission checks.
func (a *LedgerServiceAdapter) GetValidatedLedgerAge() time.Duration {
	return a.svc.GetValidatedLedgerAge()
}

// AcceptLedger closes the current open ledger (standalone mode only)
func (a *LedgerServiceAdapter) AcceptLedger(ctx context.Context) (uint32, error) {
	return a.svc.AcceptLedger(ctx)
}

// IsStandalone returns true if running in standalone mode
func (a *LedgerServiceAdapter) IsStandalone() bool {
	return a.svc.IsStandalone()
}

// GetServerInfo returns server status information
func (a *LedgerServiceAdapter) GetServerInfo() types.LedgerServerInfo {
	info := a.svc.GetServerInfo()
	return types.LedgerServerInfo{
		Standalone:                info.Standalone,
		ServerState:               info.ServerState,
		NeedsNetworkLedger:        info.NeedsNetworkLedger,
		OpenLedgerSeq:             info.OpenLedgerSeq,
		ClosedLedgerSeq:           info.ClosedLedgerSeq,
		ClosedLedgerHash:          info.ClosedLedgerHash,
		ClosedLedgerCloseTime:     info.ClosedLedgerCloseTime,
		HaveValidated:             info.HaveValidated,
		ValidatedLedgerSeq:        info.ValidatedLedgerSeq,
		ValidatedLedgerHash:       info.ValidatedLedgerHash,
		ValidatedLedgerCloseTime:  info.ValidatedLedgerCloseTime,
		SelectedLedgerFees:        info.SelectedLedgerFees,
		SelectedLedgerSmartEscrow: info.SelectedLedgerSmartEscrow,
		CompleteLedgers:           info.CompleteLedgers,
		HavePublished:             info.HavePublished,
		PublishedLedgerSeq:        info.PublishedLedgerSeq,
		HaveValidatedRange:        info.HaveValidatedRange,
		ValidatedRangeMin:         info.ValidatedRangeMin,
		ValidatedRangeMax:         info.ValidatedRangeMax,
		NetworkID:                 info.NetworkID,
		PersistFailures:           info.PersistFailures,
		LastFailedPersist:         info.LastFailedPersist,
	}
}

// GetCurrentFees returns the current fee settings.
func (a *LedgerServiceAdapter) GetCurrentFees() (baseFee, reserveBase, reserveIncrement uint64) {
	return a.svc.GetCurrentFees()
}
