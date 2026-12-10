package adapter

import (
	"context"
	"reflect"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

// Backend is the ledger-layer surface the RPC adapter translates.
type Backend interface {
	ledgerControl
	ledgerReader
	transactionHistory
	transactionSubmitter
	amendmentControl
	replayFaultControl
}

type ledgerControl interface {
	GetCurrentLedgerIndex() uint32
	GetClosedLedgerIndex() uint32
	GetValidatedLedgerIndex() uint32
	IsStandalone() bool
	GetServerInfo() query.ServerInfo
	GetCurrentFees() (baseFee, reserveBase, reserveIncrement uint64)
	FeeTrack() *feetrack.LoadFeeTrack
	AcceptLedger(ctx context.Context) (uint32, error)
}

type ledgerReader interface {
	GetClosedLedger() *ledger.Ledger
	GetOpenLedger() *ledger.Ledger
	GetLedgerByHash(hash [32]byte) (*ledger.Ledger, error)
	GetLedgerByHashContext(ctx context.Context, hash [32]byte) (*ledger.Ledger, error)
	GetLedgerBySequence(seq uint32) (*ledger.Ledger, error)
	GetGenesisAccount() (string, error)
	GetLedgerContext(ctx context.Context, sequence uint32) (*query.LedgerContext, error)
	GetLedgerRange(ctx context.Context, minSeq, maxSeq uint32) (*query.LedgerRangeResult, error)
	ResolveLedger(ctx context.Context, ledgerIndex string) (*ledger.Ledger, bool, error)
}

type transactionHistory interface {
	GetAccountTransactionsWithDelegate(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *relationaldb.AccountTxMarker, forward bool, delegate *relationaldb.AccountTxDelegateFilter) (*query.AccountTxResult, error)
	GetTransaction(txHash [32]byte) (*query.TransactionResult, error)
	GetTransactionHistory(ctx context.Context, startIndex uint32) (*query.TxHistoryResult, error)
	GetTransactionWithRange(ctx context.Context, txHash [32]byte, minLedger, maxLedger uint32) (*query.TransactionResult, relationaldb.TxSearchResult, error)
	UseTxTables() bool
}

type transactionSubmitter interface {
	SubmitTransaction(transaction tx.Transaction, rawBlob []byte, failHard bool) (*query.SubmitResult, error)
	SimulateTransaction(transaction tx.Transaction) (*query.SubmitResult, error)
	GetAutofillFee(parsedTx tx.Transaction, unlimited bool, mult, div int) (uint64, error)
	GetAutofillSequence(account string, hasTicketSequence bool) (uint32, error)
	TransactionRules() *amendment.Rules
}

type amendmentControl interface {
	Table() *amendment.Table
	IsAmendmentBlocked() bool
	SetAmendmentVote(ctx context.Context, id [32]byte, vetoed bool) error
}

type replayFaultControl interface {
	ReplayFaultStatus() replayfault.Status
	ReplayBlocked() bool
	StartReplayFaultRecovery(id string) error
	RevalidateReplayFault(ctx context.Context, id string) error
}

// isNilBackend also reports an interface holding a typed nil pointer, so the
// adapter's nil guards keep working when a nil service pointer is injected.
func isNilBackend(b Backend) bool {
	if b == nil {
		return true
	}
	v := reflect.ValueOf(b)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
