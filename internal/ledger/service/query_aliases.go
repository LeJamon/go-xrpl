package service

import "github.com/LeJamon/go-xrpl/internal/ledger/query"

// Transitional aliases for consumers that still name these through service.

type (
	AccountChannelsResult   = query.AccountChannelsResult
	AccountCurrenciesResult = query.AccountCurrenciesResult
	AccountInfoResult       = query.AccountInfoResult
	AccountLinesResult      = query.AccountLinesResult
	AccountNFTsResult       = query.AccountNFTsResult
	AccountObjectItem       = query.AccountObjectItem
	AccountObjectsResult    = query.AccountObjectsResult
	AccountOffersResult     = query.AccountOffersResult
	AccountTxResult         = query.AccountTxResult
	BookOffersResult        = query.BookOffersResult
	GatewayBalancesResult   = query.GatewayBalancesResult
	LedgerContext           = query.LedgerContext
	LedgerDataResult        = query.LedgerDataResult
	LedgerEntryResult       = query.LedgerEntryResult
	LedgerRangeResult       = query.LedgerRangeResult
	NFTOffersResult         = query.NFTOffersResult
	NoRippleCheckResult     = query.NoRippleCheckResult
	OwnerInfoResult         = query.OwnerInfoResult
	ServerInfo              = query.ServerInfo
	SubmitLedgerState       = query.SubmitLedgerState
	SubmitResult            = query.SubmitResult
	TransactionResult       = query.TransactionResult
	TxHistoryResult         = query.TxHistoryResult
)

var (
	DepositAuthorized      = query.DepositAuthorized
	GetLedgerDataForLedger = query.GetLedgerDataForLedger
)
