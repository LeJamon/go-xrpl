package query

import accountresult "github.com/LeJamon/go-xrpl/internal/ledger/query/result"

// AccountInfoResult contains account information from the ledger
type AccountInfoResult struct {
	Account           string
	Balance           uint64
	Flags             uint32
	OwnerCount        uint32
	Sequence          uint32
	RegularKey        string
	Domain            string
	EmailHash         string
	TransferRate      uint32
	TickSize          uint8
	PreviousTxnID     [32]byte
	PreviousTxnLgrSeq uint32
	LedgerIndex       uint32
	LedgerHash        [32]byte
	Validated         bool
	RawData           []byte   // Raw SLE binary for full deserialization
	Index             [32]byte // SLE key (keylet hash)
}

// TrustLine represents a trust line from account_lines RPC
type TrustLine = accountresult.TrustLine

// AccountLinesResult contains the result of account_lines RPC
type AccountLinesResult = accountresult.AccountLinesResult

// AccountOffer represents an offer from account_offers RPC
type AccountOffer = accountresult.AccountOffer

// AccountOffersResult contains the result of account_offers RPC
type AccountOffersResult = accountresult.AccountOffersResult

// AccountObjectsResult contains account objects
type AccountObjectsResult = accountresult.AccountObjectsResult

// AccountObjectItem represents an account object
type AccountObjectItem = accountresult.AccountObjectItem

// OwnerInfoResult groups an account's owner-directory offers and trust lines.
type OwnerInfoResult struct {
	Offers      []AccountObjectItem
	RippleLines []AccountObjectItem
	LedgerIndex uint32
	LedgerHash  [32]byte
	Validated   bool
}

// AccountChannel represents a payment channel for account_channels RPC
type AccountChannel = accountresult.AccountChannel

// AccountChannelsResult contains the result of account_channels RPC
type AccountChannelsResult = accountresult.AccountChannelsResult

// AccountCurrenciesResult contains the result of account_currencies RPC
type AccountCurrenciesResult struct {
	ReceiveCurrencies []string `json:"receive_currencies"`
	SendCurrencies    []string `json:"send_currencies"`
	LedgerIndex       uint32   `json:"ledger_index"`
	LedgerHash        [32]byte `json:"ledger_hash"`
	Validated         bool     `json:"validated"`
	Marker            string   `json:"marker,omitempty"`
	Inspected         uint32   `json:"-"`
}

// NFTInfo represents an individual NFT
type NFTInfo struct {
	Flags        uint16
	Issuer       string
	NFTokenID    string
	NFTokenTaxon uint32
	URI          string
	NFTSerial    uint32
	TransferFee  uint16
}

// AccountNFTsResult contains the result of account_nfts RPC
type AccountNFTsResult struct {
	Account     string
	AccountNFTs []NFTInfo
	LedgerIndex uint32
	LedgerHash  [32]byte
	Validated   bool
	Marker      string
}

// CurrencyBalance represents a currency balance for gateway_balances
type CurrencyBalance struct {
	Currency string
	Value    string
}

// GatewayBalancesResult contains the result of gateway_balances RPC
type GatewayBalancesResult struct {
	Account        string
	Obligations    map[string]string            // currency -> value
	Balances       map[string][]CurrencyBalance // account -> []balance (hotwallets)
	FrozenBalances map[string][]CurrencyBalance // account -> []balance
	Assets         map[string][]CurrencyBalance // account -> []balance
	Locked         map[string]string            // currency -> value (escrows)
	LedgerIndex    uint32
	LedgerHash     [32]byte
	Validated      bool
}

// NoRippleCheckResult contains the result of noripple_check RPC
type NoRippleCheckResult struct {
	Problems     []string
	Transactions []SuggestedTransaction
	LedgerIndex  uint32
	LedgerHash   [32]byte
	Validated    bool
	Marker       string
	Inspected    uint32
}

// SuggestedTransaction represents a suggested transaction to fix NoRipple issues
type SuggestedTransaction struct {
	TransactionType string
	Account         string
	Fee             string
	Sequence        uint32
	SetFlag         uint32
	Flags           uint32
	LimitAmount     map[string]any
}
