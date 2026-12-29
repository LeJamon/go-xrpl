package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/txprojection"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
)

// TxMethod handles the tx RPC method
type TxMethod struct{ baseHandler }

func (m *TxMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	// notEnabled takes precedence over any parameter validation, matching
	// rippled's useTxTables() gate as the first statement of doTxJson.
	if err := requireTxTables(ctx.Services); err != nil {
		return nil, err
	}

	var fields map[string]json.RawMessage
	if params != nil {
		if err := json.Unmarshal(params, &fields); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
	}
	transactionRaw, hasTransaction := fields["transaction"]
	ctidRaw, hasCTID := fields["ctid"]
	if hasTransaction && hasCTID {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}

	var transaction, ctid string
	var rpcErr *rpcerrors.RpcError
	switch {
	case hasTransaction:
		transaction, rpcErr = jsonCppStringValue(transactionRaw)
		if rpcErr != nil {
			return nil, rpcErr
		}
	case hasCTID:
		ctid, rpcErr = jsonCppStringValue(ctidRaw)
		if rpcErr != nil {
			return nil, rpcErr
		}
	default:
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}

	var txHash [32]byte
	var ctidLedgerSeq uint32
	var ctidTxIndex uint16
	if hasCTID {
		var ctidNetworkID uint16
		var err error
		ctidLedgerSeq, ctidTxIndex, ctidNetworkID, err = parseCTID(ctid)
		if err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		if nodeNet := ctx.Services.Ledger().GetServerInfo().NetworkID; uint32(ctidNetworkID) != nodeNet {
			return nil, rpcerrors.RpcErrorWrongNetwork(fmt.Sprintf(
				"Wrong network. You should submit this request to a node running on NetworkID: %d", ctidNetworkID))
		}
	} else {
		var ok bool
		if txHash, ok = parseUint256Hex(transaction); !ok {
			return nil, rpcerrors.RpcErrorNotImpl()
		}
	}

	binaryMode := false
	if binaryRaw, ok := fields["binary"]; ok {
		binaryMode = jsonCppBoolRaw(binaryRaw)
	}

	var rangeMin, rangeMax uint32
	hasLedgerRange := false
	if minRaw, hasMin := fields["min_ledger"]; hasMin {
		if maxRaw, hasMax := fields["max_ledger"]; hasMax {
			minLedger, minOK := jsonCppUInt32Raw(minRaw)
			maxLedger, maxOK := jsonCppUInt32Raw(maxRaw)
			if !minOK || !maxOK || maxLedger < minLedger {
				return nil, rpcerrors.RpcErrorInvalidLgrRange()
			}
			if maxLedger-minLedger > 1000 {
				return nil, rpcerrors.RpcErrorExcessiveLgrRange()
			}
			rangeMin, rangeMax, hasLedgerRange = minLedger, maxLedger, true
		}
	}

	if hasCTID {
		var found bool
		txHash, found = txHashByCTID(ctx, ctidLedgerSeq, ctidTxIndex)
		if !found {
			return nil, rpcerrors.RpcErrorTxnNotFound("Transaction not found.")
		}
		// With explicit bounds, a resolved CTID replaces the search interval.
		rangeMin, rangeMax = ctidLedgerSeq, uint32(ctidTxIndex)
	}

	var txInfo *types.TransactionInfo
	var searched types.TxSearchResult
	var err error
	if hasLedgerRange && rangeMin > rangeMax {
		// A reversed CTID interval has no rows. Only an adjacent pair
		// has a zero expected count in the unsigned range calculation.
		txInfo, err = ctx.Services.Ledger().GetTransaction(txHash)
		searched = types.TxSearchSome
		if rangeMin == rangeMax+1 {
			searched = types.TxSearchAll
		}
	} else if hasLedgerRange {
		if ranged, ok := ctx.Services.Ledger().(types.RangedTransactionLookup); ok {
			txInfo, searched, err = ranged.GetTransactionWithRange(ctx.Context, txHash, rangeMin, rangeMax)
		} else {
			txInfo, err = ctx.Services.Ledger().GetTransaction(txHash)
		}
	} else {
		txInfo, err = ctx.Services.Ledger().GetTransaction(txHash)
	}
	if err != nil && !errors.Is(err, svcerr.ErrTxnNotFound) {
		if errors.Is(err, svcerr.ErrTxnDataCorrupt) {
			return nil, rpcDBDeserializationError("tx: transaction lookup failed", err)
		}
		return nil, rpcInternalError("tx: transaction lookup failed", err)
	}
	if err != nil || txInfo == nil {
		return nil, txNotFoundForSearch(hasLedgerRange, searched)
	}
	storedTx, err := decodeTransactionInfo(txInfo)
	if err != nil {
		return nil, rpcDBDeserializationError("tx: transaction deserialization failed", err)
	}

	closeTimeSec := txInfo.CloseTime
	if txInfo.LedgerIndex > 0 && (txInfo.MetadataOnlyIndex || closeTimeSec == 0) {
		ledger, err := ctx.Services.Ledger().GetLedgerBySequence(txInfo.LedgerIndex)
		if txInfo.MetadataOnlyIndex {
			// SQL can retain the transaction and its index after the ledger is lost.
			row := *txInfo
			if err != nil || ledger == nil || !ledger.IsClosed() || ledger.Sequence() != row.LedgerIndex ||
				FormatLedgerHash(ledger.Hash()) != row.LedgerHash {
				row.Validated = false
				row.LedgerHash = ""
				storedTx.Meta = nil
			} else {
				row.Validated = row.Validated && ledger.IsValidated()
				closeTimeSec = ledger.CloseTime()
			}
			txInfo = &row
		} else if err == nil && ledger != nil && closeTimeSec == 0 {
			closeTimeSec = ledger.CloseTime()
		}
	}

	return m.buildResponse(ctx, storedTx, txInfo, protocol.Hash256Hex(txHash), closeTimeSec, binaryMode), nil
}

func txNotFoundForSearch(hasRange bool, searched types.TxSearchResult) *rpcerrors.RpcError {
	err := rpcerrors.RpcErrorTxnNotFound("Transaction not found.")
	if !hasRange || searched == types.TxSearchUnknown {
		return err
	}
	return err.WithExtra(map[string]any{
		"searched_all": searched == types.TxSearchAll,
	})
}

func jsonCppUInt32Raw(raw json.RawMessage) (uint32, bool) {
	value, err := decodeRawJSONValue(raw)
	if err != nil {
		return 0, false
	}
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
		if err != nil || number < 0 || number > math.MaxUint32 {
			return 0, false
		}
		return uint32(number), true
	case string:
		value, _, _ = strings.Cut(value, "\x00")
		if strings.HasPrefix(value, "+") {
			value = strings.TrimPrefix(value, "+")
		}
		number, err := strconv.ParseUint(value, 10, 32)
		return uint32(number), err == nil
	default:
		return 0, false
	}
}

// buildResponse constructs the tx response, choosing v1 or v2 format based on ctx.ApiVersion.
func (m *TxMethod) buildResponse(
	ctx *types.RpcContext,
	storedTx StoredTransaction,
	txInfo *types.TransactionInfo,
	hashStr string,
	closeTimeSec int64,
	binary bool,
) map[string]any {
	networkID := ctx.Services.Ledger().GetServerInfo().NetworkID
	if ctx.ApiVersion > 1 {
		return m.buildResponseV2(storedTx, txInfo, hashStr, closeTimeSec, binary, networkID)
	}
	return m.buildResponseV1(storedTx, txInfo, hashStr, closeTimeSec, binary, networkID)
}

// buildResponseV1 builds the legacy (API v1) response with flat tx fields on root.
func (m *TxMethod) buildResponseV1(
	storedTx StoredTransaction,
	txInfo *types.TransactionInfo,
	hashStr string,
	closeTimeSec int64,
	binary bool,
	networkID uint32,
) map[string]any {
	response := map[string]any{}

	if binary {
		txBlob, err := encodeCanonicalTransaction(storedTx.TxJSON)
		if err == nil {
			response["tx"] = txBlob
		}
		if storedTx.Meta != nil {
			metaBlob, err := binarycodec.EncodeBytesTrusted(storedTx.Meta)
			if err == nil {
				response["meta"] = protocol.UpperHex(metaBlob)
			}
		}
	} else {
		maps.Copy(response, txprojection.ProjectJSON(storedTx.TxJSON, "", 1))
		if storedTx.Meta != nil {
			InjectSyntheticFields(storedTx.TxJSON, storedTx.Meta, SyntheticMetadataContext{
				LedgerSequence: txInfo.LedgerIndex,
				CloseTime:      closeTimeSec,
			})
			response["meta"] = storedTx.Meta
		}
	}

	response["hash"] = hashStr
	if txInfo.LedgerIndex > 0 {
		response["inLedger"] = txInfo.LedgerIndex
		response["ledger_index"] = txInfo.LedgerIndex
	}
	response["validated"] = txInfo.Validated
	if ctid, ok := transactionJSONCTID(storedTx, txInfo, networkID); ok {
		response["ctid"] = ctid
	}
	if ctid, ok := txResultCTID(storedTx.Meta, txInfo, networkID); ok {
		response["ctid"] = ctid
	}

	if closeTimeSec > 0 {
		response["date"] = closeTimeSec
	}

	return response
}

// buildResponseV2 builds the API v2 response with tx_json wrapper and structured fields.
func (m *TxMethod) buildResponseV2(
	storedTx StoredTransaction,
	txInfo *types.TransactionInfo,
	hashStr string,
	closeTimeSec int64,
	binary bool,
	networkID uint32,
) map[string]any {
	response := map[string]any{}
	var txJSON map[string]any

	if binary {
		txBlob, err := encodeCanonicalTransaction(storedTx.TxJSON)
		if err == nil {
			response["tx_blob"] = txBlob
		}
		if storedTx.Meta != nil {
			metaBlob, err := binarycodec.EncodeBytesTrusted(storedTx.Meta)
			if err == nil {
				response["meta_blob"] = protocol.UpperHex(metaBlob)
			}
		}
	} else {
		txJSON = txprojection.ProjectJSON(storedTx.TxJSON, "", 2)
		// date and ledger_index go inside tx_json for v2
		if txInfo.LedgerIndex > 0 {
			txJSON["ledger_index"] = txInfo.LedgerIndex
			if closeTimeSec > 0 {
				txJSON["date"] = closeTimeSec
			}
			if ctid, ok := transactionJSONCTID(storedTx, txInfo, networkID); ok {
				txJSON["ctid"] = ctid
			}
		}
		response["tx_json"] = txJSON

		if storedTx.Meta != nil {
			InjectSyntheticFields(storedTx.TxJSON, storedTx.Meta, SyntheticMetadataContext{
				LedgerSequence: txInfo.LedgerIndex,
				CloseTime:      closeTimeSec,
			})
			response["meta"] = storedTx.Meta
		}
	}

	// Root-level fields
	response["hash"] = hashStr
	response["validated"] = txInfo.Validated
	if ctid, ok := txResultCTID(storedTx.Meta, txInfo, networkID); ok {
		response["ctid"] = ctid
	}

	if txInfo.LedgerHash != "" {
		response["ledger_hash"] = txInfo.LedgerHash
	}
	// ledger_index and close_time_iso only at root for validated txs
	if txInfo.Validated {
		response["ledger_index"] = txInfo.LedgerIndex
		if closeTimeSec > 0 {
			response["close_time_iso"] = protocol.FormatCloseTimeISO(protocol.FromRippleTime(uint32(closeTimeSec)))
		}
	}

	return response
}

func txHashByCTID(ctx *types.RpcContext, ledgerSeq uint32, txIndex uint16) ([32]byte, bool) {
	svc := ctx.Services.Ledger()
	info := svc.GetServerInfo()
	if !info.HaveValidatedRange || info.ValidatedRangeMax < ledgerSeq {
		return [32]byte{}, false
	}
	ledger, err := svc.GetLedgerBySequence(ledgerSeq)
	if err != nil || ledger == nil || !ledger.IsClosed() || !ledger.IsValidated() {
		return [32]byte{}, false
	}

	// SHAMap iteration order differs from the metadata's transaction order.
	var hash [32]byte
	var found bool
	err = ledger.ForEachTransaction(func(txHash [32]byte, txData []byte) bool {
		index, ok := txcore.TransactionIndexFromTxWithMetaBlob(txData)
		if ok && index == uint32(txIndex) {
			hash, found = txHash, true
			return false
		}
		return true
	})
	return hash, found && err == nil
}

func txResultCTID(meta map[string]any, txInfo *types.TransactionInfo, networkID uint32) (string, bool) {
	if txInfo.LedgerIndex == 0 || txInfo.LedgerIndex >= maxCTIDLedgerSequence ||
		networkID >= maxCTIDComponent {
		return "", false
	}
	transactionIndex, ok := jsonUint32(meta["TransactionIndex"])
	if !ok {
		return "", false
	}
	return encodeTxResponseCTID(txInfo.LedgerIndex, transactionIndex, networkID)
}

func transactionJSONCTID(storedTx StoredTransaction, txInfo *types.TransactionInfo, networkID uint32) (string, bool) {
	if txInfo.LedgerIndex == 0 || txInfo.MetadataOnlyIndex {
		return "", false
	}
	transactionIndex, ok := jsonUint32(storedTx.Meta["TransactionIndex"])
	if !ok {
		return "", false
	}
	return encodeCTID(txInfo.LedgerIndex, transactionIndex, transactionNetworkID(storedTx.TxJSON, networkID))
}

// StoredTransaction represents a transaction stored in the ledger
type StoredTransaction struct {
	TxJSON map[string]any `json:"tx_json"`
	Meta   map[string]any `json:"meta"`
}

func decodeTransactionInfo(txInfo *types.TransactionInfo) (StoredTransaction, error) {
	if txInfo.LedgerIndex == 0 {
		return decodeOpenTxBlob(txInfo.TxData)
	}
	return decodeTxBlobWithMetadataMode(txInfo.TxData, true, false, txInfo.DecodedMeta)
}

func (m *TxMethod) RequiredRole() types.Role {
	return types.RoleUser
}

func (m *TxMethod) RequiredCondition() types.Condition {
	return types.NeedsNetworkConnection
}
