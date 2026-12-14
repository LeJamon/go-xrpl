package oracle

import (
	"strings"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/oracle"
)

// OracleSetBuilder provides a fluent interface for building OracleSet transactions.
type OracleSetBuilder struct {
	options           jtx.BuilderOptions
	account           *jtx.Account
	oracleDocumentID  uint32
	provider          string
	providerPresent   bool
	uri               string
	uriPresent        bool
	assetClass        string
	assetClassPresent bool
	lastUpdateTime    uint32
	priceDataSeries   []oracle.PriceData
}

// OracleSet creates a new OracleSetBuilder.
// oracleDocumentID identifies this oracle.
// lastUpdateTime is the timestamp of the last update (Unix epoch, must be >= 946684800).
func OracleSet(account *jtx.Account, oracleDocumentID uint32, lastUpdateTime uint32) *OracleSetBuilder {
	return &OracleSetBuilder{
		account:          account,
		oracleDocumentID: oracleDocumentID,
		lastUpdateTime:   lastUpdateTime,
		options:          jtx.BuilderOptions{Fee: 10},
	}
}

// Provider sets the oracle provider name (required for creation).
// The provider string should be hex-encoded.
func (b *OracleSetBuilder) Provider(provider string) *OracleSetBuilder {
	b.provider = provider
	b.providerPresent = true
	return b
}

// ProviderHex sets the provider from a byte length (generates hex string).
func (b *OracleSetBuilder) ProviderHex(byteLen int) *OracleSetBuilder {
	b.provider = strings.Repeat("AB", byteLen)
	b.providerPresent = true
	return b
}

// URI sets the URI for the oracle data (optional).
// The URI string should be hex-encoded.
func (b *OracleSetBuilder) URI(uri string) *OracleSetBuilder {
	b.uri = uri
	b.uriPresent = true
	return b
}

// URIHex sets the URI from a byte length (generates hex string).
func (b *OracleSetBuilder) URIHex(byteLen int) *OracleSetBuilder {
	b.uri = strings.Repeat("AB", byteLen)
	b.uriPresent = true
	return b
}

// AssetClass sets the asset class for pricing (required for creation).
// The asset class string should be hex-encoded.
func (b *OracleSetBuilder) AssetClass(assetClass string) *OracleSetBuilder {
	b.assetClass = assetClass
	b.assetClassPresent = true
	return b
}

// AssetClassHex sets the asset class from a byte length (generates hex string).
func (b *OracleSetBuilder) AssetClassHex(byteLen int) *OracleSetBuilder {
	b.assetClass = strings.Repeat("AB", byteLen)
	b.assetClassPresent = true
	return b
}

// AddPrice adds a price data entry with price and scale.
func (b *OracleSetBuilder) AddPrice(baseAsset, quoteAsset string, price uint64, scale uint8) *OracleSetBuilder {
	p := price
	s := scale
	b.priceDataSeries = append(b.priceDataSeries, oracle.PriceData{
		PriceData: oracle.PriceDataEntry{
			BaseAsset:  baseAsset,
			QuoteAsset: quoteAsset,
			AssetPrice: &p,
			Scale:      &s,
		},
	})
	return b
}

// AddPriceNoScale adds a price data entry with price only (no scale).
func (b *OracleSetBuilder) AddPriceNoScale(baseAsset, quoteAsset string, price uint64) *OracleSetBuilder {
	p := price
	b.priceDataSeries = append(b.priceDataSeries, oracle.PriceData{
		PriceData: oracle.PriceDataEntry{
			BaseAsset:  baseAsset,
			QuoteAsset: quoteAsset,
			AssetPrice: &p,
		},
	})
	return b
}

// AddDelete adds a delete request for a token pair (no price = delete).
func (b *OracleSetBuilder) AddDelete(baseAsset, quoteAsset string) *OracleSetBuilder {
	b.priceDataSeries = append(b.priceDataSeries, oracle.PriceData{
		PriceData: oracle.PriceDataEntry{
			BaseAsset:  baseAsset,
			QuoteAsset: quoteAsset,
			// AssetPrice nil = delete
		},
	})
	return b
}

// Fee sets the transaction fee in drops.
func (b *OracleSetBuilder) Fee(f uint64) *OracleSetBuilder {
	b.options.Fee = f
	return b
}

// Sequence sets the sequence number explicitly.
func (b *OracleSetBuilder) Sequence(seq uint32) *OracleSetBuilder {
	b.options.Sequence = &seq
	return b
}

// Flags sets the transaction flags.
func (b *OracleSetBuilder) Flags(flags uint32) *OracleSetBuilder {
	b.options.Flags = &flags
	return b
}

// Build constructs the OracleSet transaction.
func (b *OracleSetBuilder) Build() tx.Transaction {
	oset := oracle.NewOracleSet(b.account.Address, b.oracleDocumentID, b.lastUpdateTime)
	b.options.Apply(oset.GetCommon())

	if b.providerPresent {
		oset.Provider = b.provider
		oset.ProviderPresent = true
	}
	if b.uriPresent {
		oset.URI = b.uri
		oset.URIPresent = true
	}
	if b.assetClassPresent {
		oset.AssetClass = b.assetClass
		oset.AssetClassPresent = true
	}
	if len(b.priceDataSeries) > 0 {
		oset.PriceDataSeries = b.priceDataSeries
	}
	return oset
}

// BuildOracleSet is a convenience method that returns the concrete *oracle.OracleSet type.
func (b *OracleSetBuilder) BuildOracleSet() *oracle.OracleSet {
	return b.Build().(*oracle.OracleSet)
}

// OracleDeleteBuilder provides a fluent interface for building OracleDelete transactions.
type OracleDeleteBuilder struct {
	options          jtx.BuilderOptions
	account          *jtx.Account
	oracleDocumentID uint32
}

// OracleDelete creates a new OracleDeleteBuilder.
// oracleDocumentID identifies the oracle to delete.
func OracleDelete(account *jtx.Account, oracleDocumentID uint32) *OracleDeleteBuilder {
	return &OracleDeleteBuilder{
		account:          account,
		oracleDocumentID: oracleDocumentID,
		options:          jtx.BuilderOptions{Fee: 10},
	}
}

// Fee sets the transaction fee in drops.
func (b *OracleDeleteBuilder) Fee(f uint64) *OracleDeleteBuilder {
	b.options.Fee = f
	return b
}

// Sequence sets the sequence number explicitly.
func (b *OracleDeleteBuilder) Sequence(seq uint32) *OracleDeleteBuilder {
	b.options.Sequence = &seq
	return b
}

// Flags sets the transaction flags.
func (b *OracleDeleteBuilder) Flags(flags uint32) *OracleDeleteBuilder {
	b.options.Flags = &flags
	return b
}

// Build constructs the OracleDelete transaction.
func (b *OracleDeleteBuilder) Build() tx.Transaction {
	odel := oracle.NewOracleDelete(b.account.Address, b.oracleDocumentID)
	b.options.Apply(odel.GetCommon())

	return odel
}

// BuildOracleDelete is a convenience method that returns the concrete *oracle.OracleDelete type.
func (b *OracleDeleteBuilder) BuildOracleDelete() *oracle.OracleDelete {
	return b.Build().(*oracle.OracleDelete)
}

// DefaultLastUpdateTime returns a valid LastUpdateTime for the given test env.
// It uses the current env clock time as a Unix timestamp.
// Reference: rippled Oracle.h testStartTime = epoch_offset + 10000s
func DefaultLastUpdateTime(env *jtx.TestEnv) uint32 {
	return uint32(env.Now().Unix())
}
