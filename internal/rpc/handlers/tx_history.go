package handlers

import (
	"encoding/json"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/protocol"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// TxHistoryMethod handles the tx_history RPC method
type TxHistoryMethod struct{ baseHandler }

func (m *TxHistoryMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	// notEnabled takes precedence over any parameter validation, matching
	// rippled's useTxTables() gate as the first statement of doTxHistory.
	if err := requireTxTables(ctx.Services); err != nil {
		return nil, err
	}
	setLoadMedium(ctx)

	var request map[string]json.RawMessage
	if err := parseParams(params, &request); err != nil {
		return nil, err
	}
	rawStart, ok := request["start"]
	if !ok {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	start, ok := jsonCppUInt32Raw(rawStart)
	if !ok {
		return nil, rpcerrors.RpcErrorHandlerException()
	}
	if start > 10_000 && !ctx.Role.IsUnlimited() {
		return nil, rpcerrors.RpcErrorNoPermission("tx_history")
	}

	result, err := ctx.Services.Ledger().GetTransactionHistory(ctx.Context, start)
	if err != nil {
		if errors.Is(err, svcerr.ErrTxHistoryUnavailable) {
			return nil, rpcerrors.RpcErrorNotEnabled("")
		}
		return nil, rpcInternalError("tx_history: transaction query failed", err)
	}

	// An empty page is encoded as null.
	var txs []map[string]any
	if len(result.Transactions) > 0 {
		txs = make([]map[string]any, len(result.Transactions))
	}
	for i, tx := range result.Transactions {
		hashStr := protocol.UpperHex(tx.Hash[:])
		// Decode to full JSON
		decoded, err := decodeTransactionBinaryObject(tx.TxBlob)
		if err != nil {
			return nil, rpcInternalError("tx_history: transaction decoding failed", err)
		}

		decoded["hash"] = hashStr
		if tx.LedgerIndex != 0 {
			decoded["inLedger"] = tx.LedgerIndex
			decoded["ledger_index"] = tx.LedgerIndex
		}

		// Inject DeliverMax for Payment transactions
		if txType, ok := decoded["TransactionType"].(string); ok && txType == "Payment" {
			if amount, ok := decoded["Amount"]; ok {
				decoded["DeliverMax"] = amount
			}
		}

		txs[i] = decoded
	}

	return map[string]any{
		"index": result.Index,
		"txs":   txs,
	}, nil
}

func (m *TxHistoryMethod) RequiredRole() types.Role {
	return types.RoleUser
}

func (m *TxHistoryMethod) SupportedApiVersions() []int {
	return []int{types.ApiVersion1}
}
