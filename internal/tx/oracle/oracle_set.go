package oracle

import (
	"sort"
	"strings"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// OracleSet creates or updates a price oracle.
type OracleSet struct {
	tx.BaseTx

	// OracleDocumentID identifies this oracle (required)
	OracleDocumentID uint32 `json:"OracleDocumentID" xrpl:"OracleDocumentID"`

	// Provider is the oracle provider name (required for creation)
	Provider string `json:"Provider,omitempty" xrpl:"Provider,omitempty"`

	// URI is the URI for the oracle data (optional)
	URI string `json:"URI,omitempty" xrpl:"URI,omitempty"`

	// AssetClass is the asset class for pricing (required for creation)
	AssetClass string `json:"AssetClass,omitempty" xrpl:"AssetClass,omitempty"`

	// LastUpdateTime is the Unix timestamp of the last update.
	LastUpdateTime uint32 `json:"LastUpdateTime" xrpl:"LastUpdateTime"`

	// PriceDataSeries is the price data (required)
	PriceDataSeries []PriceData `json:"PriceDataSeries" xrpl:"PriceDataSeries"`

	// Presence tracking fields - used to detect explicitly empty fields
	// In rippled, an explicitly set empty field (sfURI present but empty) is invalid
	// These are set during JSON/binary deserialization
	ProviderPresent   bool `json:"-" xrpl:"-"` // true if Provider field was explicitly set
	URIPresent        bool `json:"-" xrpl:"-"` // true if URI field was explicitly set
	AssetClassPresent bool `json:"-" xrpl:"-"` // true if AssetClass field was explicitly set
}

// isFieldPresent returns true if the given field was explicitly present in the
// transaction. It checks both the per-field tracking bools (set by programmatic
// construction) and Common.HasField (set by binary/JSON parsing via ParseFromBinary).
func (o *OracleSet) isFieldPresent(fieldName string) bool {
	switch fieldName {
	case "Provider":
		return o.ProviderPresent || o.GetCommon().HasField("Provider")
	case "URI":
		return o.URIPresent || o.GetCommon().HasField("URI")
	case "AssetClass":
		return o.AssetClassPresent || o.GetCommon().HasField("AssetClass")
	}
	return false
}

// NewOracleSet creates a new OracleSet transaction
func NewOracleSet(account string, oracleDocID uint32, lastUpdateTime uint32) *OracleSet {
	return &OracleSet{
		BaseTx:           *tx.NewBaseTx(tx.TypeOracleSet, account),
		OracleDocumentID: oracleDocID,
		LastUpdateTime:   lastUpdateTime,
	}
}

func (o *OracleSet) TxType() tx.Type {
	return tx.TypeOracleSet
}

// Validate matches rippled's SetOracle::preflight()
// GetFlagsMask adopts the engine FlagsMasker seam. OracleSet defines no
// type-specific flags, so it uses the base universal mask, checked at preflight0.
func (o *OracleSet) GetFlagsMask(rules *amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

func (o *OracleSet) Validate() error {
	if err := o.BaseTx.Validate(); err != nil {
		return err
	}

	// PriceDataSeries must not be empty
	if len(o.PriceDataSeries) == 0 {
		return ter.Errorf(ter.TemARRAY_EMPTY, "PriceDataSeries is required")
	}

	// Max 10 price data entries
	if len(o.PriceDataSeries) > MaxOracleDataSeries {
		return ter.Errorf(ter.TemARRAY_TOO_LARGE, "cannot have more than %d PriceDataSeries entries", MaxOracleDataSeries)
	}

	// Provider, URI and AssetClass are hex-encoded; an explicitly present field
	// must be non-empty and within its byte limit.
	if o.isFieldPresent("Provider") || o.Provider != "" {
		if err := validateHexFieldLen("Provider", o.Provider, MaxOracleProvider); err != nil {
			return err
		}
	}
	if o.isFieldPresent("URI") || o.URI != "" {
		if err := validateHexFieldLen("URI", o.URI, MaxOracleURI); err != nil {
			return err
		}
	}
	if o.isFieldPresent("AssetClass") || o.AssetClass != "" {
		if err := validateHexFieldLen("AssetClass", o.AssetClass, MaxOracleSymbolClass); err != nil {
			return err
		}
	}

	return nil
}

func (o *OracleSet) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(o)
}

// AddPriceData adds a price data entry with price and scale
func (o *OracleSet) AddPriceData(baseAsset, quoteAsset string, price uint64, scale uint8) {
	o.PriceDataSeries = append(o.PriceDataSeries, PriceData{
		PriceData: PriceDataEntry{
			BaseAsset:  baseAsset,
			QuoteAsset: quoteAsset,
			AssetPrice: &price,
			Scale:      &scale,
		},
	})
}

// AddPriceDataDelete adds a delete request for a token pair
func (o *OracleSet) AddPriceDataDelete(baseAsset, quoteAsset string) {
	o.PriceDataSeries = append(o.PriceDataSeries, PriceData{
		PriceData: PriceDataEntry{
			BaseAsset:  baseAsset,
			QuoteAsset: quoteAsset,
			// AssetPrice and Scale are nil, indicating delete
		},
	})
}

func (o *OracleSet) RequiredAmendments() [][32]byte {
	return [][32]byte{amendment.FeaturePriceOracle}
}

func validateOracleUpdateTime(config tx.EngineConfig, lastUpdateTime uint32) ter.Result {
	closeTime := uint64(config.CurrentCloseTime())
	updateTime := uint64(lastUpdateTime)
	if updateTime < uint64(protocol.RippleEpochUnix) {
		return ter.TecINVALID_UPDATE_TIME
	}
	updateTime -= uint64(protocol.RippleEpochUnix)
	if closeTime < MaxLastUpdateTimeDelta {
		return ter.TecINTERNAL
	}
	if updateTime < closeTime-MaxLastUpdateTimeDelta ||
		updateTime > closeTime+MaxLastUpdateTimeDelta {
		return ter.TecINVALID_UPDATE_TIME
	}
	return ter.TesSUCCESS
}

func readOracle(view tx.ReadOnlyLedgerView, key keylet.Keylet) (*state.OracleData, error) {
	data, err := view.Read(key)
	if err != nil || data == nil {
		return nil, err
	}
	return state.ParseOracle(data)
}

func oracleOwnerCount(pairs int) int {
	if pairs > 5 {
		return 2
	}
	return 1
}

func (o *OracleSet) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	accountID, err := state.DecodeAccountID(o.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	account, err := tx.ReadAccountRoot(view, accountID)
	if err != nil {
		return ter.TefINTERNAL
	}
	if account == nil {
		return ter.TerNO_ACCOUNT
	}
	// A stale timestamp claims a fee even when the price data is malformed.
	if result := validateOracleUpdateTime(config, o.LastUpdateTime); result != ter.TesSUCCESS {
		return result
	}

	existingOracle, err := readOracle(view, keylet.Oracle(accountID, o.OracleDocumentID))
	if err != nil {
		return ter.TefINTERNAL
	}
	pairs := make(map[string]struct{})
	pairsDel := make(map[string]struct{})

	for _, pd := range o.PriceDataSeries {
		entry := pd.PriceData

		if entry.BaseAsset == entry.QuoteAsset {
			return ter.TemMALFORMED
		}

		key := entry.TokenPairKey()
		if _, exists := pairs[key]; exists {
			return ter.TemMALFORMED
		}
		if _, exists := pairsDel[key]; exists {
			return ter.TemMALFORMED
		}

		if entry.Scale != nil && *entry.Scale > MaxPriceScale {
			return ter.TemMALFORMED
		}

		if entry.AssetPrice != nil {
			pairs[key] = struct{}{}
		} else if existingOracle != nil {
			pairsDel[key] = struct{}{}
		} else {
			return ter.TemMALFORMED
		}
	}

	oldCount := 0
	if existingOracle != nil {
		if o.LastUpdateTime <= existingOracle.LastUpdateTime {
			return ter.TecINVALID_UPDATE_TIME
		}

		// If field is present in tx, it must match the existing value. Both are
		// hex-encoded Blob bytes; the tx-decode and SLE-parse paths can differ in
		// hex case for identical bytes, so compare case-insensitively to mirror
		// rippled comparing the raw Blob.
		if (o.Provider != "" || o.isFieldPresent("Provider")) && !strings.EqualFold(o.Provider, existingOracle.Provider) {
			return ter.TemMALFORMED
		}
		if (o.AssetClass != "" || o.isFieldPresent("AssetClass")) && !strings.EqualFold(o.AssetClass, existingOracle.AssetClass) {
			return ter.TemMALFORMED
		}

		for _, existing := range existingOracle.PriceDataSeries {
			key := pairKey(existing.BaseAsset, existing.QuoteAsset)
			if _, deleted := pairsDel[key]; deleted {
				delete(pairsDel, key)
			} else {
				pairs[key] = struct{}{}
			}
		}

		if len(pairsDel) > 0 {
			return ter.TecTOKEN_PAIR_NOT_FOUND
		}

		oldCount = oracleOwnerCount(len(existingOracle.PriceDataSeries))
	} else if o.Provider == "" || o.AssetClass == "" {
		return ter.TemMALFORMED
	}

	if len(pairs) == 0 {
		return ter.TecARRAY_EMPTY
	}
	if len(pairs) > MaxOracleDataSeries {
		return ter.TecARRAY_TOO_LARGE
	}

	ownerCount := tx.ConfineOwnerCount(account.OwnerCount, oracleOwnerCount(len(pairs))-oldCount)
	reserve, ok := tx.AccountReserveForView(view, config, account, ownerCount)
	if !ok || account.Balance < reserve {
		return ter.TecINSUFFICIENT_RESERVE
	}
	return ter.TesSUCCESS
}

func (o *OracleSet) Apply(ctx *tx.ApplyContext) ter.Result {
	ctx.Log.Trace("oracle set apply",
		"account", o.Account,
		"oracleDocumentID", o.OracleDocumentID,
		"provider", o.Provider,
		"priceDataCount", len(o.PriceDataSeries),
	)

	oracleKey := keylet.Oracle(ctx.AccountID, o.OracleDocumentID)
	existingOracle, err := readOracle(ctx.View, oracleKey)
	if err != nil {
		return ter.TefINTERNAL
	}
	if existingOracle != nil {
		return o.doApplyUpdate(ctx, oracleKey, existingOracle)
	}
	return o.doApplyCreate(ctx, oracleKey)
}

// doApplyUpdate applies an OracleSet update to an existing oracle.
// Reference: rippled SetOracle.cpp doApply lines 223-280
func (o *OracleSet) doApplyUpdate(ctx *tx.ApplyContext, oracleKey keylet.Keylet,
	existingOracle *state.OracleData) ter.Result {
	// Build ordered pairs map from existing PriceDataSeries.
	// Existing pairs are stored WITHOUT price/scale (just base/quote).
	type orderedPair struct {
		baseAsset  string
		quoteAsset string
		price      *uint64
		scale      *uint8
	}
	orderedPairs := make(map[string]*orderedPair)
	for _, existing := range existingOracle.PriceDataSeries {
		key := pairKey(existing.BaseAsset, existing.QuoteAsset)
		orderedPairs[key] = &orderedPair{
			baseAsset:  existing.BaseAsset,
			quoteAsset: existing.QuoteAsset,
		}
	}
	oldCount := oracleOwnerCount(len(orderedPairs))

	// Apply tx changes: delete, update, or add
	for _, pd := range o.PriceDataSeries {
		entry := pd.PriceData
		key := entry.TokenPairKey()

		if entry.AssetPrice == nil {
			delete(orderedPairs, key)
		} else if existing, ok := orderedPairs[key]; ok {
			existing.price = entry.AssetPrice
			existing.scale = entry.Scale
		} else {
			orderedPairs[key] = &orderedPair{
				baseAsset:  entry.BaseAsset,
				quoteAsset: entry.QuoteAsset,
				price:      entry.AssetPrice,
				scale:      entry.Scale,
			}
		}
	}

	// Emit the pairs ordered by canonical Currency bytes (base, then quote),
	// matching rippled's std::map<std::pair<Currency, Currency>>.
	keys := make([]string, 0, len(orderedPairs))
	for k := range orderedPairs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := orderedPairs[keys[i]], orderedPairs[keys[j]]
		return currencyOrderKey(a.baseAsset, a.quoteAsset) <
			currencyOrderKey(b.baseAsset, b.quoteAsset)
	})

	updatedSeries := make([]state.OraclePriceData, 0, len(orderedPairs))
	for _, k := range keys {
		p := orderedPairs[k]
		pd := state.OraclePriceData{
			BaseAsset:  p.baseAsset,
			QuoteAsset: p.quoteAsset,
		}
		if p.price != nil {
			pd.AssetPrice = *p.price
			pd.HasPrice = true
		}
		if p.scale != nil && *p.scale != 0 {
			pd.Scale = *p.scale
			pd.HasScale = true
		}
		updatedSeries = append(updatedSeries, pd)
	}

	existingOracle.PriceDataSeries = updatedSeries
	existingOracle.LastUpdateTime = o.LastUpdateTime
	if o.isFieldPresent("URI") || o.URI != "" {
		existingOracle.URI = o.URI
	}

	// fixIncludeKeyletFields: backfill sfOracleDocumentID on an entry created
	// before the amendment; leave an already-present value untouched.
	if ctx.Rules().Enabled(amendment.FeatureFixIncludeKeyletFields) && !existingOracle.HasOracleDocumentID {
		existingOracle.OracleDocumentID = o.OracleDocumentID
		existingOracle.HasOracleDocumentID = true
	}

	// Adjust OwnerCount
	newCount := oracleOwnerCount(len(updatedSeries))
	adjust := newCount - oldCount
	if adjust > 0 {
		ctx.Account.OwnerCount += uint32(adjust)
	} else if adjust < 0 {
		ctx.Account.OwnerCount -= uint32(-adjust)
	}

	// Serialize and write back
	data, err := state.SerializeOracle(existingOracle)
	if err != nil {
		ctx.Log.Error("oracle set update: failed to serialize oracle", "error", err)
		return ter.TefINTERNAL
	}
	if err := ctx.View.Update(oracleKey, data); err != nil {
		ctx.Log.Error("oracle set update: failed to update oracle", "error", err)
		return ter.TefINTERNAL
	}

	return ter.TesSUCCESS
}

// doApplyCreate applies an OracleSet create for a new oracle.
// Reference: rippled SetOracle.cpp doApply lines 282-327
func (o *OracleSet) doApplyCreate(ctx *tx.ApplyContext, oracleKey keylet.Keylet) ter.Result {
	rules := ctx.Rules()

	series := make([]state.OraclePriceData, len(o.PriceDataSeries))
	for i, pd := range o.PriceDataSeries {
		entry := pd.PriceData
		if entry.AssetPrice == nil {
			return ter.TemMALFORMED
		}
		series[i] = state.OraclePriceData{
			BaseAsset:  entry.BaseAsset,
			QuoteAsset: entry.QuoteAsset,
			AssetPrice: *entry.AssetPrice,
			HasPrice:   true,
		}
		if entry.Scale != nil && *entry.Scale != 0 {
			series[i].Scale = *entry.Scale
			series[i].HasScale = true
		}
	}
	if rules.Enabled(amendment.FeatureFixPriceOracleOrder) {
		sort.Slice(series, func(i, j int) bool {
			a, b := series[i], series[j]
			return currencyOrderKey(a.BaseAsset, a.QuoteAsset) < currencyOrderKey(b.BaseAsset, b.QuoteAsset)
		})
	}

	// Build oracle SLE
	oracleData := &state.OracleData{
		Owner:           ctx.AccountID,
		Provider:        o.Provider,
		AssetClass:      o.AssetClass,
		LastUpdateTime:  o.LastUpdateTime,
		PriceDataSeries: series,
	}
	if o.isFieldPresent("URI") || o.URI != "" {
		oracleData.URI = o.URI
	}

	// fixIncludeKeyletFields: store sfOracleDocumentID (a keylet input).
	if rules.Enabled(amendment.FeatureFixIncludeKeyletFields) {
		oracleData.OracleDocumentID = o.OracleDocumentID
		oracleData.HasOracleDocumentID = true
	}

	// DirInsert into owner directory
	ownerDirKey := keylet.OwnerDir(ctx.AccountID)
	dirResult, err := state.DirInsert(ctx.View, ownerDirKey, oracleKey.Key, false, func(dir *state.DirectoryNode) {
		dir.Owner = ctx.AccountID
	})
	if err != nil {
		ctx.Log.Error("oracle set create: directory full", "error", err)
		return ter.TecDIR_FULL
	}
	oracleData.OwnerNode = dirResult.Page

	// Serialize oracle
	data, err := state.SerializeOracle(oracleData)
	if err != nil {
		ctx.Log.Error("oracle set create: failed to serialize oracle", "error", err)
		return ter.TefINTERNAL
	}

	// Insert oracle SLE
	if err := ctx.View.Insert(oracleKey, data); err != nil {
		ctx.Log.Error("oracle set create: failed to insert oracle", "error", err)
		return ter.TefINTERNAL
	}

	// Adjust OwnerCount
	ctx.Account.OwnerCount += uint32(oracleOwnerCount(len(series)))

	return ter.TesSUCCESS
}
