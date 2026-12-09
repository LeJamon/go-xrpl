package query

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
type TrustLine struct {
	Account        string `json:"account"`
	Balance        string `json:"balance"`
	Currency       string `json:"currency"`
	Limit          string `json:"limit"`
	LimitPeer      string `json:"limit_peer"`
	QualityIn      uint32 `json:"quality_in,omitempty"`
	QualityOut     uint32 `json:"quality_out,omitempty"`
	NoRipple       bool   `json:"no_ripple,omitempty"`
	NoRipplePeer   bool   `json:"no_ripple_peer,omitempty"`
	Authorized     bool   `json:"authorized,omitempty"`
	PeerAuthorized bool   `json:"peer_authorized,omitempty"`
	Freeze         bool   `json:"freeze,omitempty"`
	FreezePeer     bool   `json:"freeze_peer,omitempty"`
	DeepFreeze     bool   `json:"deep_freeze,omitempty"`
	DeepFreezePeer bool   `json:"deep_freeze_peer,omitempty"`
	HasReserve     bool   `json:"-"`
}

// AccountLinesResult contains the result of account_lines RPC
type AccountLinesResult struct {
	Account     string      `json:"account"`
	Lines       []TrustLine `json:"lines"`
	LedgerIndex uint32      `json:"ledger_index"`
	LedgerHash  [32]byte    `json:"ledger_hash"`
	Validated   bool        `json:"validated"`
	Marker      string      `json:"marker,omitempty"`
}

// AccountOffer represents an offer from account_offers RPC
type AccountOffer struct {
	Flags      uint32 `json:"flags"`
	Seq        uint32 `json:"seq"`
	TakerGets  any    `json:"taker_gets"`
	TakerPays  any    `json:"taker_pays"`
	Quality    string `json:"quality"`
	Expiration uint32 `json:"expiration,omitempty"`
}

// AccountOffersResult contains the result of account_offers RPC
type AccountOffersResult struct {
	Account     string         `json:"account"`
	Offers      []AccountOffer `json:"offers"`
	LedgerIndex uint32         `json:"ledger_index"`
	LedgerHash  [32]byte       `json:"ledger_hash"`
	Validated   bool           `json:"validated"`
	Marker      string         `json:"marker,omitempty"`
}

// AccountObjectsResult contains account objects
type AccountObjectsResult struct {
	Account        string              `json:"account"`
	AccountObjects []AccountObjectItem `json:"account_objects"`
	LedgerIndex    uint32              `json:"ledger_index"`
	LedgerHash     [32]byte            `json:"ledger_hash"`
	Validated      bool                `json:"validated"`
	Marker         string              `json:"marker,omitempty"`
}

// AccountObjectItem represents an account object
type AccountObjectItem struct {
	Index           string `json:"index"`
	LedgerEntryType string `json:"LedgerEntryType"`
	Data            []byte `json:"data"`
}

// OwnerInfoResult groups an account's owner-directory offers and trust lines.
type OwnerInfoResult struct {
	Offers      []AccountObjectItem
	RippleLines []AccountObjectItem
	LedgerIndex uint32
	LedgerHash  [32]byte
	Validated   bool
}

// AccountChannel represents a payment channel for account_channels RPC
type AccountChannel struct {
	ChannelID          string `json:"channel_id"`
	Account            string `json:"account"`
	DestinationAccount string `json:"destination_account"`
	Amount             string `json:"amount"`
	Balance            string `json:"balance"`
	SettleDelay        uint32 `json:"settle_delay"`
	PublicKey          string `json:"public_key,omitempty"`
	PublicKeyHex       string `json:"public_key_hex,omitempty"`
	Expiration         uint32 `json:"expiration,omitempty"`
	CancelAfter        uint32 `json:"cancel_after,omitempty"`
	SourceTag          uint32 `json:"source_tag,omitempty"`
	DestinationTag     uint32 `json:"destination_tag,omitempty"`
	HasCancelAfter     bool   `json:"-"`
	HasSourceTag       bool   `json:"-"`
	HasDestTag         bool   `json:"-"`
}

// AccountChannelsResult contains the result of account_channels RPC
type AccountChannelsResult struct {
	Account     string           `json:"account"`
	Channels    []AccountChannel `json:"channels"`
	LedgerIndex uint32           `json:"ledger_index"`
	LedgerHash  [32]byte         `json:"ledger_hash"`
	Validated   bool             `json:"validated"`
	Marker      string           `json:"marker,omitempty"`
	Limit       uint32           `json:"limit,omitempty"`
}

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
