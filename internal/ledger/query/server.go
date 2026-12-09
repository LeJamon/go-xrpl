package query

import "github.com/LeJamon/go-xrpl/drops"

// ServerInfo contains basic server status information
type ServerInfo struct {
	Standalone               bool
	ServerState              string // "disconnected", "connected", "syncing", "tracking", "full"
	NeedsNetworkLedger       bool
	OpenLedgerSeq            uint32
	ClosedLedgerSeq          uint32
	ClosedLedgerHash         [32]byte
	ClosedLedgerCloseTime    int64 // Ripple-epoch seconds
	HaveValidated            bool  // mirrors rippled LedgerMaster::haveValidated()
	ValidatedLedgerSeq       uint32
	ValidatedLedgerHash      [32]byte
	ValidatedLedgerCloseTime int64 // Ripple-epoch seconds
	// SelectedLedgerFees belongs to the validated ledger, or the closed-ledger
	// fallback when no ledger is validated.
	SelectedLedgerFees        drops.Fees
	SelectedLedgerSmartEscrow *drops.SmartEscrowFees
	CompleteLedgers           string
	HavePublished             bool
	PublishedLedgerSeq        uint32
	HaveValidatedRange        bool
	ValidatedRangeMin         uint32
	ValidatedRangeMax         uint32
	NetworkID                 uint32
	// PersistFailures counts validated-ledger persists failed since the last
	// success; LastFailedPersist is the most recent failed sequence.
	PersistFailures   uint32
	LastFailedPersist uint32
}
