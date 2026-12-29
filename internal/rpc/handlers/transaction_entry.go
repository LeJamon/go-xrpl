package handlers

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/rpc/txprojection"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
)

// TransactionEntryMethod handles the transaction_entry RPC method.
type TransactionEntryMethod struct{ baseHandler }

func (m *TransactionEntryMethod) RequiredRole() types.Role { return types.RoleUser }

func (m *TransactionEntryMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	parsedLedgerSpec, _, ledgerSpecErr := parseLedgerSpecifier(params)
	if ledgerSpecErr != nil {
		return nil, ledgerSpecErr
	}
	targetLedger, validated, lerr := lookupLedger(ctx, parsedLedgerSpec)
	if lerr != nil {
		return nil, lerr
	}
	fields := make(map[string]json.RawMessage)
	if len(params) != 0 {
		if err := json.Unmarshal(params, &fields); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
	}
	lookupExtra := make(map[string]any)
	if targetLedger.IsClosed() {
		lookupExtra["ledger_hash"] = FormatLedgerHash(targetLedger.Hash())
		lookupExtra["ledger_index"] = targetLedger.Sequence()
	} else {
		lookupExtra["ledger_current_index"] = targetLedger.Sequence()
	}
	lookupExtra["validated"] = validated
	txHashRaw, hasTxHash := fields["tx_hash"]
	if !hasTxHash {
		return nil, rpcerrors.RpcErrorFieldNotFoundTransaction().WithExtra(lookupExtra)
	}
	if !targetLedger.IsClosed() {
		return nil, rpcerrors.RpcErrorNotYetImplemented().WithExtra(lookupExtra)
	}

	// A non-string tx_hash is malformed, as the rpc-spec TxHashConverter reads it.
	txHashString, isString := strictJsonCppString(txHashRaw)
	txHash, ok := parseUint256Hex(txHashString)
	if !isString || !ok {
		return nil, rpcerrors.RpcErrorMalformedRequestBare().WithExtra(lookupExtra)
	}

	var txInfo *types.TransactionInfo
	var lookupErr error
	var txData []byte
	var found bool
	var readErr error
	hasSource := false
	if source, ok := targetLedger.(types.ContextLedgerTransactionSource); ok {
		hasSource = true
		txData, found, readErr = source.GetLedgerTransactionContext(ctx.Context, txHash)
	} else if source, ok := targetLedger.(types.LedgerTransactionSource); ok {
		hasSource = true
		txData, found, readErr = source.GetLedgerTransaction(txHash)
	}
	if readErr != nil {
		return nil, rpcInternalError("transaction_entry: transaction read failed", readErr)
	}
	if hasSource {
		if found {
			txIndex, hasIndex := txcore.TransactionIndexFromTxWithMetaBlob(txData)
			if !hasIndex {
				txIndex = ^uint32(0)
			}
			txInfo = &types.TransactionInfo{
				TxData:      txData,
				LedgerIndex: targetLedger.Sequence(),
				LedgerHash:  FormatLedgerHash(targetLedger.Hash()),
				Validated:   validated,
				TxIndex:     txIndex,
			}
		}
	} else {
		txInfo, lookupErr = ctx.Services.Ledger().GetTransaction(txHash)
	}
	if lookupErr != nil || txInfo == nil {
		return nil, rpcerrors.RpcErrorTransactionNotFound("Transaction not found.").WithExtra(lookupExtra)
	}
	targetSeq := targetLedger.Sequence()
	if txInfo.LedgerIndex != targetSeq {
		return nil, rpcerrors.RpcErrorTransactionNotFound(fmt.Sprintf("Transaction not found in ledger %d", targetSeq)).WithExtra(lookupExtra)
	}

	// Parse the stored transaction data (VL-encoded binary or JSON)
	storedTx, err := decodeTxBlobForTransactionEntry(txInfo.TxData)
	if err != nil {
		return nil, rpcInternalError("transaction_entry: transaction decoding failed", err)
	}

	hashString := strings.ToUpper(txHashString)
	response := lookupExtra
	response["tx_json"] = txprojection.ProjectJSON(storedTx.TxJSON, hashString, ctx.ApiVersion)

	if storedTx.Meta != nil {
		if ctx.ApiVersion > 1 {
			response["meta"] = storedTx.Meta
		} else {
			response["metadata"] = storedTx.Meta
		}
	}

	if ctx.ApiVersion > 1 {
		response["hash"] = hashString
		if !validated {
			response["ledger_hash"] = FormatLedgerHash(transactionEntryIndexedHash(ctx, targetSeq))
		} else if closeTimeSec := targetLedger.CloseTime(); closeTimeSec > 0 {
			response["close_time_iso"] = protocol.FormatCloseTimeISO(protocol.FromRippleTime(uint32(closeTimeSec)))
		}
	} else {
		response["validated"] = txInfo.Validated
	}

	return response, nil
}

// A closed candidate can be readable before its sequence has an indexed hash.
func transactionEntryIndexedHash(ctx *types.RpcContext, seq uint32) [32]byte {
	svc := ctx.Services.Ledger()
	if source, ok := svc.(types.LedgerContextReader); ok {
		if info, err := source.GetLedgerContext(ctx.Context, seq); err == nil && info != nil {
			return info.Hash
		}
	} else if reader, err := svc.GetLedgerBySequence(seq); err == nil && reader != nil && reader.IsClosed() {
		return reader.Hash()
	}
	return [32]byte{}
}
