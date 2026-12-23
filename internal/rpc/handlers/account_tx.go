package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/txprojection"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
)

// AccountTxMethod handles account_tx: it pages through the transactions that
// affected the account over a validated-ledger range, oldest- or newest-first.
type AccountTxMethod struct {
	baseHandler
	cache accountTxCache
}

func (m *AccountTxMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	if err := requireTxTables(ctx.Services); err != nil {
		return nil, err
	}
	if err := validateJsonCppIntegerRange(params); err != nil {
		return nil, err
	}

	fields := make(map[string]json.RawMessage)
	if len(bytes.TrimSpace(params)) != 0 {
		if err := json.Unmarshal(params, &fields); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams(fmt.Sprintf("Invalid parameters: %v", err))
		}
	}

	if ctx.ApiVersion > 1 {
		if raw, ok := fields["binary"]; ok {
			if _, isBool := accountTxBoolValue(raw); !isBool {
				return nil, rpcerrors.RpcErrorInvalidField("binary")
			}
		}
		if raw, ok := fields["forward"]; ok {
			if _, isBool := accountTxBoolValue(raw); !isBool {
				return nil, rpcerrors.RpcErrorInvalidField("forward")
			}
		}
	}

	limit, limitErr := readLimitField(params, limitAccountTx, ctx.Role.IsUnlimited())
	if limitErr != nil {
		return nil, limitErr
	}

	binary := jsonCppBoolRaw(fields["binary"])
	forward := jsonCppBoolRaw(fields["forward"])
	pageLimit := limit
	if !ctx.Role.IsUnlimited() || limit == math.MaxUint32 {
		pageSize := uint32(200)
		if binary {
			pageSize = 500
		}
		pageLimit = min(pageLimit, pageSize)
	}

	accountRaw, ok := fields["account"]
	if !ok {
		return nil, rpcerrors.RpcErrorMissingField("account")
	}
	account, ok := strictJsonCppString(accountRaw)
	if !ok {
		return nil, rpcerrors.RpcErrorInvalidField("account")
	}
	if !types.IsValidClassicAddress(account) {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
	}

	ledgerSelection, ledgerErr := parseAccountTxLedgerSelection(ctx, fields)
	if ledgerErr != nil {
		return nil, ledgerErr
	}

	var marker *types.AccountTxMarker
	markerFromDelegate := false
	if raw, ok := fields["marker"]; ok {
		var markerErr *rpcerrors.RpcError
		marker, markerFromDelegate, markerErr = parseAccountTxMarker(raw)
		if markerErr != nil {
			return nil, markerErr
		}
	}

	var delegate *types.AccountTxDelegateFilter
	if raw, ok := fields["delegate"]; ok {
		var delegateErr *rpcerrors.RpcError
		delegate, delegateErr = parseAccountTxDelegate(raw)
		if delegateErr != nil {
			return nil, delegateErr
		}
	}
	if marker != nil && markerFromDelegate != (delegate != nil) {
		return nil, rpcerrors.RpcErrorInvalidParams("Do not mix delegate and non-delegate pagination markers in account_tx; repeat the same `delegate` object when using a delegate marker.")
	}

	ledgerService := ctx.Services.Ledger()
	serverInfo := ledgerService.GetServerInfo()
	ledgerIndexMin, ledgerIndexMax, ledgerErr := resolveAccountTxLedgerSelection(ctx, ledgerSelection, serverInfo.CompleteLedgers)
	if ledgerErr != nil {
		return nil, ledgerErr
	}

	setLoadMedium(ctx)
	var result *types.AccountTxResult
	var err error
	if delegate == nil {
		result, err = ledgerService.GetAccountTransactions(
			ctx.Context,
			account,
			ledgerIndexMin,
			ledgerIndexMax,
			pageLimit,
			marker,
			forward,
		)
	} else {
		querier, ok := ledgerService.(types.AccountTxDelegateQuerier)
		if !ok {
			return nil, rpcerrors.RpcErrorInternal()
		}
		result, err = querier.GetAccountTransactionsWithDelegate(
			ctx.Context,
			account,
			ledgerIndexMin,
			ledgerIndexMax,
			pageLimit,
			marker,
			forward,
			delegate,
		)
	}
	if err != nil {
		if errors.Is(err, svcerr.ErrTxHistoryUnavailable) {
			return nil, rpcerrors.RpcErrorNotEnabled("")
		}
		return nil, mapAccountQueryErr(err, "account_tx: transaction query failed")
	}

	var transactions any
	if binary {
		transactions = binaryAccountTransactions(result.Transactions, ctx.ApiVersion)
	} else {
		transactions = m.accountTransactionsJSON(ctx, result, serverInfo.NetworkID)
	}

	response := map[string]any{
		"account":          result.Account,
		"ledger_index_min": result.LedgerMin,
		"ledger_index_max": result.LedgerMax,
		"limit":            limit,
		"transactions":     transactions,
		"validated":        result.Validated,
	}

	if result.Marker != nil {
		responseMarker := map[string]any{
			"ledger": result.Marker.LedgerSeq,
			"seq":    result.Marker.TxnSeq,
		}
		if delegate != nil {
			responseMarker["delegate"] = true
		}
		response["marker"] = responseMarker
	}

	return response, nil
}

type binaryAccountTx struct {
	LedgerIndex uint32  `json:"ledger_index"`
	Meta        *string `json:"meta,omitempty"`
	MetaBlob    *string `json:"meta_blob,omitempty"`
	TxBlob      string  `json:"tx_blob"`
	Validated   bool    `json:"validated"`
}

func binaryAccountTransactions(rows []types.AccountTransaction, apiVersion int) []binaryAccountTx {
	entries := make([]binaryAccountTx, len(rows))
	for i, txn := range rows {
		entry := &entries[i]
		entry.LedgerIndex = txn.LedgerIndex
		entry.TxBlob = protocol.UpperHex(txn.TxBlob)
		entry.Validated = true
		meta := protocol.UpperHex(txn.Meta)
		if apiVersion > 1 {
			entry.MetaBlob = &meta
		} else {
			entry.Meta = &meta
		}
	}
	return entries
}

type accountTxV1 struct {
	Meta      any  `json:"meta"`
	Tx        any  `json:"tx"`
	Validated bool `json:"validated"`
}

type accountTxV2 struct {
	CloseTimeISO string `json:"close_time_iso,omitempty"`
	Hash         string `json:"hash"`
	LedgerHash   string `json:"ledger_hash,omitempty"`
	LedgerIndex  uint32 `json:"ledger_index"`
	Meta         any    `json:"meta"`
	TxJSON       any    `json:"tx_json"`
	Validated    bool   `json:"validated"`
}

type accountTxMetadata struct {
	AffectedNodes     []any  `json:"AffectedNodes"`
	TransactionIndex  uint32 `json:"TransactionIndex"`
	TransactionResult string `json:"TransactionResult"`
}

func accountTxMetaJSON(meta map[string]any) any {
	if len(meta) == 3 {
		nodes, hasNodes := meta["AffectedNodes"].([]any)
		index, hasIndex := meta["TransactionIndex"].(uint32)
		result, hasResult := meta["TransactionResult"].(string)
		if hasNodes && hasIndex && hasResult {
			return accountTxMetadata{AffectedNodes: nodes, TransactionIndex: index, TransactionResult: result}
		}
	}
	return meta
}

func (m *AccountTxMethod) accountTransactionsJSON(ctx *types.RpcContext, result *types.AccountTxResult, networkID uint32) []any {
	ledgerService := ctx.Services.Ledger()
	source, _ := ledgerService.(types.LedgerContextReader)
	ledgerCache := make(map[uint32]*types.LedgerContext)
	lookupLedger := func(seq uint32) *types.LedgerContext {
		if entry, ok := ledgerCache[seq]; ok {
			return entry
		}
		if source != nil {
			if info, err := source.GetLedgerContext(ctx.Context, seq); err == nil && info != nil {
				ledgerCache[seq] = info
				return info
			}
		}
		var entry *types.LedgerContext
		if ledger, err := ledgerService.GetLedgerBySequence(seq); err == nil && ledger != nil {
			entry = &types.LedgerContext{Hash: ledger.Hash(), CloseTime: ledger.CloseTime()}
		}
		ledgerCache[seq] = entry
		return entry
	}

	transactions := make([]any, 0, len(result.Transactions))
	for _, txn := range result.Transactions {
		var pending *accountTxCacheEntry
		if result.Validated {
			pending = m.cache.candidate(txn, ctx.ApiVersion, networkID)
		}
		if raw, ok := pending.load(txn, lookupLedger); ok {
			if raw != "" {
				transactions = append(transactions, json.RawMessage(raw))
				continue
			}
			// A previous encoding exceeded the retention limit.
			pending = nil
		}

		txJSON, err := decodeTransactionBinaryObject(txn.TxBlob)
		if err != nil {
			continue
		}
		ledgerInfo := lookupLedger(txn.LedgerIndex)
		row := projectAccountTx(txn, txJSON, ledgerInfo, ctx.ApiVersion, networkID)
		if pending != nil && ledgerInfo != nil && ledgerInfo.Hash != ([32]byte{}) {
			row = pending.store(txn, *ledgerInfo, row)
		}
		transactions = append(transactions, row)
	}
	return transactions
}

func projectAccountTx(txn types.AccountTransaction, txJSON map[string]any, ledgerInfo *types.LedgerContext, version int, networkID uint32) any {
	var closeTime int64
	if ledgerInfo != nil {
		closeTime = ledgerInfo.CloseTime
	}

	var metadata any
	meta, err := decodeBinaryObject(txn.Meta)
	if err != nil {
		metadata = protocol.UpperHex(txn.Meta)
	} else {
		// Delivered amount needs the original Amount before API v2 replaces it with DeliverMax.
		InjectSyntheticFields(txJSON, meta, SyntheticMetadataContext{
			LedgerSequence: txn.LedgerIndex,
			CloseTime:      closeTime,
		})
		metadata = accountTxMetaJSON(meta)
	}

	txprojection.InjectDeliverMax(txJSON, version)
	if closeTime > 0 {
		txJSON["date"] = closeTime
	}
	if txn.LedgerIndex > 0 {
		txJSON["ledger_index"] = txn.LedgerIndex
		if version <= 1 {
			txJSON["inLedger"] = txn.LedgerIndex
		}
		ctidNetworkID := transactionNetworkID(txJSON, networkID)
		if ctid, ok := EncodeCTID(txn.LedgerIndex, txn.TxnSeq, ctidNetworkID); ok {
			txJSON["ctid"] = ctid
		}
	}
	if version <= 1 {
		txJSON["hash"] = protocol.UpperHex(txn.Hash[:])
		return accountTxV1{Meta: metadata, Tx: txJSON, Validated: true}
	}
	row := accountTxV2{
		Hash: protocol.UpperHex(txn.Hash[:]), LedgerIndex: txn.LedgerIndex,
		Meta: metadata, TxJSON: txJSON, Validated: true,
	}
	if ledgerInfo != nil {
		row.LedgerHash = protocol.UpperHex(ledgerInfo.Hash[:])
		if closeTime > 0 {
			row.CloseTimeISO = protocol.FormatCloseTimeISO(protocol.FromRippleTime(uint32(closeTime)))
		}
	}
	return row
}

func decodeAccountTxValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func accountTxBoolValue(raw json.RawMessage) (bool, bool) {
	value, err := decodeAccountTxValue(raw)
	if err != nil {
		return false, false
	}
	b, ok := value.(bool)
	return b, ok
}

type accountTxLedgerSelection struct {
	hasRange bool
	min      uint32
	max      uint32
	spec     json.RawMessage
}

func parseAccountTxLedgerSelection(ctx *types.RpcContext, fields map[string]json.RawMessage) (accountTxLedgerSelection, *rpcerrors.RpcError) {
	minRaw, hasMin := fields["ledger_index_min"]
	maxRaw, hasMax := fields["ledger_index_max"]
	_, hasHash := fields["ledger_hash"]
	_, hasIndex := fields["ledger_index"]

	if ctx.ApiVersion > 1 && (hasMin || hasMax) && (hasHash || hasIndex) {
		return accountTxLedgerSelection{}, rpcerrors.RpcErrorInvalidParams("invalidParams")
	}
	if hasMin || hasMax {
		min := uint32(0)
		max := uint32(math.MaxUint32)
		var err *rpcerrors.RpcError
		if hasMin {
			min, err = accountTxRangeBound(minRaw, 0)
			if err != nil {
				return accountTxLedgerSelection{}, err
			}
		}
		if hasMax {
			max, err = accountTxRangeBound(maxRaw, math.MaxUint32)
			if err != nil {
				return accountTxLedgerSelection{}, err
			}
		}
		return accountTxLedgerSelection{hasRange: true, min: min, max: max}, nil
	}

	if hashRaw, ok := fields["ledger_hash"]; ok {
		hash, isString := strictJsonCppString(hashRaw)
		if !isString {
			return accountTxLedgerSelection{}, rpcerrors.RpcErrorInvalidParams("ledgerHashNotString")
		}
		if _, ok := parseUint256Hex(hash); !ok {
			return accountTxLedgerSelection{}, rpcerrors.RpcErrorInvalidParams("ledgerHashMalformed")
		}
		spec, _ := json.Marshal(types.LedgerSpecifier{LedgerHash: hash})
		return accountTxLedgerSelection{spec: spec}, nil
	} else if indexRaw, ok := fields["ledger_index"]; ok {
		index, err := accountTxLedgerIndex(indexRaw)
		if err != nil {
			return accountTxLedgerSelection{}, err
		}
		spec, _ := json.Marshal(map[string]any{"ledger_index": index})
		return accountTxLedgerSelection{spec: spec}, nil
	} else {
		return accountTxLedgerSelection{}, nil
	}
}

func resolveAccountTxLedgerSelection(ctx *types.RpcContext, selection accountTxLedgerSelection, completeLedgers string) (int64, int64, *rpcerrors.RpcError) {
	validatedMin, validatedMax, ok := accountTxValidatedRange(completeLedgers)
	if !ok {
		if ctx.ApiVersion == types.ApiVersion1 {
			return 0, 0, rpcerrors.NewRpcError(rpcerrors.RpcLGR_IDXS_INVALID, "lgrIdxsInvalid", "lgrIdxsInvalid", "Ledger indexes invalid.")
		}
		return 0, 0, rpcerrors.NewRpcError(rpcerrors.RpcNOT_SYNCED, "notSynced", "notSynced", "Not synced to the network.")
	}

	if selection.hasRange {
		if ctx.ApiVersion > 1 &&
			((selection.max > validatedMax && selection.max != math.MaxUint32) ||
				(selection.min < validatedMin && selection.min != 0)) {
			return 0, 0, rpcerrors.NewRpcError(rpcerrors.RpcLGR_IDX_MALFORMED, "lgrIdxMalformed", "lgrIdxMalformed", "Ledger index malformed.")
		}
		min, max := validatedMin, validatedMax
		if selection.min > min {
			min = selection.min
		}
		if selection.max < max {
			max = selection.max
		}
		if max < min {
			if ctx.ApiVersion == types.ApiVersion1 {
				return 0, 0, rpcerrors.NewRpcError(rpcerrors.RpcLGR_IDXS_INVALID, "lgrIdxsInvalid", "lgrIdxsInvalid", "Ledger indexes invalid.")
			}
			return 0, 0, rpcerrors.RpcErrorInvalidLgrRange()
		}
		return int64(min), int64(max), nil
	}

	if selection.spec == nil {
		return int64(validatedMin), int64(validatedMax), nil
	}
	ledger, validated, err := lookupLedger(ctx, selection.spec)
	if err != nil {
		return 0, 0, err
	}
	if !validated || !ledger.IsValidated() || ledger.Sequence() < validatedMin || ledger.Sequence() > validatedMax {
		return 0, 0, rpcerrors.NewRpcError(rpcerrors.RpcLGR_NOT_VALIDATED, "lgrNotValidated", "lgrNotValidated", "Ledger not validated.")
	}
	return int64(ledger.Sequence()), int64(ledger.Sequence()), nil
}

func accountTxValidatedRange(complete string) (uint32, uint32, bool) {
	parts := strings.Split(complete, ",")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		return 0, 0, false
	}
	bounds := strings.Split(strings.TrimSpace(parts[len(parts)-1]), "-")
	minParsed, minErr := strconv.ParseUint(bounds[0], 10, 32)
	maxParsed := minParsed
	var maxErr error
	if len(bounds) > 1 {
		maxParsed, maxErr = strconv.ParseUint(bounds[len(bounds)-1], 10, 32)
	}
	min, max := uint32(minParsed), uint32(maxParsed)
	minOK, maxOK := minErr == nil, maxErr == nil
	return min, max, minOK && maxOK && min <= max
}

func accountTxRangeBound(raw json.RawMessage, negativeDefault uint32) (uint32, *rpcerrors.RpcError) {
	signed, ok := jsonCppIntRaw(raw)
	if !ok {
		return 0, rpcerrors.RpcErrorHandlerException()
	}
	if signed < 0 {
		return negativeDefault, nil
	}
	bound, ok := jsonCppUInt32Raw(raw)
	if !ok {
		return 0, rpcerrors.RpcErrorHandlerException()
	}
	return bound, nil
}

func accountTxLedgerIndex(raw json.RawMessage) (types.LedgerIndex, *rpcerrors.RpcError) {
	value, err := decodeAccountTxValue(raw)
	if err != nil {
		return "", rpcerrors.RpcErrorInvalidParams("ledger_index string malformed")
	}
	switch value.(type) {
	case bool, json.Number:
		index, ok := jsonCppUInt32Raw(raw)
		if !ok {
			return "", rpcerrors.RpcErrorHandlerException()
		}
		return types.LedgerIndex(strconv.FormatUint(uint64(index), 10)), nil
	}
	index, rpcErr := jsonCppStringValue(raw)
	if rpcErr != nil {
		return "", rpcErr
	}
	switch index {
	case "", "current":
		return "current", nil
	case "closed", "validated":
		return types.LedgerIndex(index), nil
	default:
		return "", rpcerrors.RpcErrorInvalidParams("ledger_index string malformed")
	}
}

func parseAccountTxMarker(raw json.RawMessage) (*types.AccountTxMarker, bool, *rpcerrors.RpcError) {
	invalid := func() *rpcerrors.RpcError {
		return rpcerrors.RpcErrorInvalidParams("invalid marker. Provide ledger index via ledger field, and transaction sequence number via seq field")
	}
	value, err := decodeAccountTxValue(raw)
	if err != nil {
		return nil, false, invalid()
	}
	markerMap, ok := value.(map[string]any)
	if !ok {
		return nil, false, invalid()
	}
	ledgerValue, hasLedger := markerMap["ledger"]
	seqValue, hasSeq := markerMap["seq"]
	if !hasLedger || !hasSeq {
		return nil, false, invalid()
	}
	ledger, ok := accountTxUint32(ledgerValue)
	if !ok {
		return nil, false, invalid()
	}
	seq, ok := accountTxUint32(seqValue)
	if !ok {
		return nil, false, invalid()
	}
	fromDelegate, _ := markerMap["delegate"].(bool)
	return &types.AccountTxMarker{LedgerSeq: ledger, TxnSeq: seq}, fromDelegate, nil
}

func parseAccountTxDelegate(raw json.RawMessage) (*types.AccountTxDelegateFilter, *rpcerrors.RpcError) {
	var delegate map[string]json.RawMessage
	if err := json.Unmarshal(raw, &delegate); err != nil || delegate == nil {
		return nil, rpcerrors.RpcErrorInvalidField("delegate")
	}
	filterValue, ok := strictJsonCppString(delegate["delegate_filter"])
	if !ok {
		return nil, rpcerrors.RpcErrorInvalidField("delegate_filter")
	}

	result := &types.AccountTxDelegateFilter{}
	switch filterValue {
	case "actor":
		result.Role = types.AccountTxDelegateActor
	case "authorizer":
		result.Role = types.AccountTxDelegateAuthorizer
	default:
		return nil, rpcerrors.RpcErrorInvalidField("delegate_filter")
	}

	if counterpartyValue, present := delegate["counter_party"]; present {
		counterparty, ok := strictJsonCppString(counterpartyValue)
		if !ok {
			return nil, rpcerrors.RpcErrorInvalidField("counter_party")
		}
		if !types.IsValidClassicAddress(counterparty) {
			return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
		}
		result.Counterparty = counterparty
	}
	return result, nil
}

func accountTxUint32(value any) (uint32, bool) {
	switch value := value.(type) {
	case nil:
		return 0, true
	case bool:
		if value {
			return 1, true
		}
		return 0, true
	case json.Number:
		number, err := value.Float64()
		if err != nil || number < 0 || number > math.MaxUint32 || math.Round(number) != number {
			return 0, false
		}
		return uint32(number), true
	default:
		return 0, false
	}
}
