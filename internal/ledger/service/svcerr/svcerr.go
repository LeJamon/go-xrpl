// Package svcerr defines the typed sentinel errors returned by the
// ledger service. Lives in its own leaf package so callers (RPC
// handlers, tests) can compare via errors.Is without taking a heavy
// dependency on internal/ledger/service.
package svcerr

import (
	"errors"
	"fmt"
)

var (
	// ErrAccountNotFound is returned when a queried account does not
	// exist in the current ledger.
	ErrAccountNotFound = errors.New("account not found")

	// ErrSrcAccountNotFound is returned when the deposit_authorized
	// source account is absent from the queried ledger.
	ErrSrcAccountNotFound = errors.New("source account not found")

	// ErrDstAccountNotFound is returned when the deposit_authorized
	// destination account is absent from the queried ledger.
	ErrDstAccountNotFound = errors.New("destination account not found")

	// ErrBadCredentials flags credential-validation failures. Wrapped
	// errors carry human-readable detail (e.g. "credentials are expired").
	ErrBadCredentials = errors.New("bad credentials")

	// ErrInvalidCredentialFormat flags a credential array item that does not
	// match the RPC's required string/hash256 shape.
	ErrInvalidCredentialFormat = fmt.Errorf("%w: invalid credential format", ErrBadCredentials)

	ErrEmptyCredentials   = errors.New("expected a non-empty credential array")
	ErrTooManyCredentials = errors.New("credential array too long")

	// ErrLedgerEntryNotFound is returned when a ledger_entry lookup
	// resolves to no matching SLE.
	ErrLedgerEntryNotFound = errors.New("entry not found")

	// ErrLedgerNotFound is returned when a ledger query targets a
	// ledger sequence/hash that is not present.
	ErrLedgerNotFound = errors.New("ledger not found")

	// ErrInvalidLedgerIndex is returned when a ledger_index selector is
	// neither a shortcut nor a parseable sequence. Handlers map it to
	// rippled's "ledgerIndexMalformed" (rpcINVALID_PARAMS).
	ErrInvalidLedgerIndex = errors.New("invalid ledger_index")

	// ErrInvalidLedgerHash is returned when a 64-character ledger_hash
	// selector is not valid hex. Handlers map it to rippled's
	// "ledgerHashMalformed" (rpcINVALID_PARAMS).
	ErrInvalidLedgerHash = errors.New("invalid ledger_hash")

	// ErrTxnNotFound is returned when a transaction lookup resolves to no
	// matching transaction (rippled rpcTXN_NOT_FOUND).
	ErrTxnNotFound = errors.New("transaction not found")

	// ErrTxnDataCorrupt is returned when a transaction lookup finds malformed
	// stored/cache data or a blob whose contents do not hash to the requested
	// transaction ID. RPC handlers map it to dbDeserialization.
	ErrTxnDataCorrupt = errors.New("transaction data corrupt")

	// ErrAccountMalformed wraps a malformed-address decode failure so
	// handlers can map it to rpcACT_MALFORMED via errors.Is.
	ErrAccountMalformed = errors.New("invalid account address")

	// ErrInvalidHotWallet wraps an unparseable gateway_balances hotwallet
	// address so the handler can map it to rpcINVALID_HOTWALLET (api v1) or
	// invalidParams (api v2) via errors.Is.
	ErrInvalidHotWallet = errors.New("invalid hotwallet address")

	// ErrNoOpenLedger is returned when an operation requires an open
	// ledger but none is available (e.g. before the first close).
	ErrNoOpenLedger = errors.New("no open ledger")

	// ErrNoClosedLedger is returned when an operation requires the
	// last closed ledger but none has been produced yet.
	ErrNoClosedLedger = errors.New("no closed ledger")

	// ErrNotStandalone is returned when an operation is only valid in
	// standalone mode.
	ErrNotStandalone = errors.New("operation only valid in standalone mode")

	// ErrObjectNotFound is returned when a ledger lookup resolves to no
	// matching object (rippled rpcOBJECT_NOT_FOUND).
	ErrObjectNotFound = errors.New("object not found")

	// ErrInvalidMarker is returned when a paginated query supplies a
	// marker that is syntactically bad or refers to an entry in the
	// wrong scope (e.g. an offer in a different book). Maps to rippled's
	// invalid_field_error("marker") at AccountOffers.cpp:107-121.
	ErrInvalidMarker = errors.New("invalid marker")

	// ErrStaleMarker is returned when a paginated query supplies a
	// well-formed marker that pointed at an entry which has since been
	// removed (e.g. an offer consumed by a Payment between pages). It is
	// recoverable by retrying against a pinned ledger_index/ledger_hash.
	// Maps to rippled's rpcINVALID_PARAMS "object pointed to by the
	// marker does not exist" at AccountOffers.cpp:128-132.
	ErrStaleMarker = errors.New("stale marker")

	// ErrHighFee is the sentinel matched by errors.Is for any high-fee
	// failure. The fee-autofill path returns the structured HighFeeError
	// (which Is-matches this sentinel) so handlers can extract Fee/Limit
	// directly. Mirrors rippled TransactionSign.cpp getCurrentNetworkFee.
	ErrHighFee = errors.New("high fee")

	// ErrTxHistoryUnavailable is returned when a tx-history query runs on a
	// node with no transaction database configured. Handlers map it to
	// rpcNOT_ENABLED.
	ErrTxHistoryUnavailable = errors.New("transaction history not available (no database configured)")
)

// HighFeeError carries the structured payload of a fee-autofill rejection:
// the computed fee and the autofill ceiling that capped it. The Error()
// body matches rippled's wire message ("Fee of X exceeds the requested tx
// limit of Y", TransactionSign.cpp:870-873). errors.Is(err, ErrHighFee)
// matches via the Is method below.
type HighFeeError struct {
	Fee   uint64
	Limit uint64
}

func (e *HighFeeError) Error() string {
	return fmt.Sprintf("Fee of %d exceeds the requested tx limit of %d", e.Fee, e.Limit)
}

func (e *HighFeeError) Is(target error) bool {
	return target == ErrHighFee
}
