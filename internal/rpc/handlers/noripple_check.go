package handlers

import (
	"encoding/json"
	"errors"
	"strconv"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// NoRippleCheckMethod handles the noripple_check RPC method
// Reference: rippled/src/xrpld/rpc/handlers/NoRippleCheck.cpp
type NoRippleCheckMethod struct{ baseHandler }

func (m *NoRippleCheckMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	rawFields, fieldsErr := rawJSONFields(params)
	if fieldsErr != nil {
		return nil, fieldsErr
	}
	accountRaw, hasAccount := rawFields["account"]
	if !hasAccount {
		return nil, rpcerrors.RpcErrorMissingField("account")
	}
	account, validAccount := rawJSONString(accountRaw)
	if !validAccount {
		return nil, rpcerrors.RpcErrorInvalidField("account")
	}
	if !types.IsValidClassicAddress(account) {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
	}
	roleRaw, hasRole := rawFields["role"]
	if !hasRole {
		return nil, rpcerrors.RpcErrorMissingField("role")
	}
	role, validRole := rawJSONString(roleRaw)
	if !validRole {
		return nil, rpcerrors.RpcErrorExpectedField("role", "string")
	}
	if role != "gateway" && role != "user" {
		return nil, rpcerrors.RpcErrorInvalidField("role")
	}
	marker, markerErr := markerString(rawFields["marker"])
	if markerErr != nil {
		return nil, markerErr
	}
	if _, present := rawFields["marker"]; present && !validAccountMarker(marker) {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}

	limit, limitErr := readLimitField(params, limitNoRippleCheck, ctx.Role.IsUnlimited())
	if limitErr != nil {
		return nil, limitErr
	}

	transactions := false
	if transactionsRaw, ok := rawFields["transactions"]; ok {
		if ctx.ApiVersion > 1 {
			var valid bool
			transactions, valid = rawJSONBool(transactionsRaw)
			if !valid {
				return nil, rpcerrors.RpcErrorInvalidField("transactions")
			}
		} else {
			transactions = jsonCppBoolRaw(transactionsRaw)
		}
	}

	if err := requireLedgerService(ctx.Services); err != nil {
		return nil, err
	}

	// Determine ledger index to use. rippled's lookupLedger defaults to the
	// open ("current") ledger in the absence of ledger_index/ledger_hash.
	parsedLedgerSpec, _, ledgerSpecErr := parseLedgerSpecifier(params)
	if ledgerSpecErr != nil {
		return nil, ledgerSpecErr
	}
	ledger, validated, lookupErr := lookupLedger(ctx, parsedLedgerSpec)
	if lookupErr != nil {
		return nil, lookupErr
	}
	ledgerIndex := strconv.FormatUint(uint64(ledger.Sequence()), 10)
	response := ledgerEntryResponseFields(ledger, validated)

	var result *types.NoRippleCheckResult
	var err error
	if pager, ok := ctx.Services.Ledger().(types.NoRippleCheckPager); ok {
		result, err = pager.GetNoRippleCheckPage(ctx.Context, account, role, ledgerIndex, limit, marker, transactions)
	} else {
		if marker != "" {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		result, err = ctx.Services.Ledger().GetNoRippleCheck(ctx.Context, account, role, ledgerIndex, limit, transactions)
	}
	if err != nil {
		if errors.Is(err, svcerr.ErrAccountMalformed) {
			return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
		}
		if errors.Is(err, svcerr.ErrLedgerNotFound) {
			return nil, rpcerrors.RpcErrorLgrNotFound("ledgerNotFound")
		}
		if errors.Is(err, svcerr.ErrInvalidMarker) {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		return nil, mapAccountQueryErr(err, "noripple_check: ledger query failed")
	}

	// Build response matching rippled's NoRippleCheck.cpp format
	// Problems is always present (may be empty array)
	// Reference: NoRippleCheck.cpp line 123: result["problems"] = Json::arrayValue
	if result.Problems != nil {
		response["problems"] = result.Problems
	} else {
		response["problems"] = []string{}
	}

	// A successful request with transactions=true always carries the array,
	// even when empty.
	if transactions {
		if len(result.Transactions) > 0 {
			transactions := make([]map[string]any, len(result.Transactions))
			for i, tx := range result.Transactions {
				fee, feeErr := strconv.ParseUint(tx.Fee, 10, 64)
				if feeErr != nil {
					return nil, rpcInternalError("noripple_check: suggested transaction fee conversion failed", feeErr)
				}
				txMap := map[string]any{
					"TransactionType": tx.TransactionType,
					"Account":         tx.Account,
					"Fee":             fee,
					"Sequence":        tx.Sequence,
				}
				if tx.SetFlag != 0 {
					txMap["SetFlag"] = tx.SetFlag
				}
				if tx.Flags != 0 {
					txMap["Flags"] = tx.Flags
				}
				if tx.LimitAmount != nil {
					txMap["LimitAmount"] = tx.LimitAmount
				}
				transactions[i] = txMap
			}
			response["transactions"] = transactions
		} else {
			response["transactions"] = []map[string]any{}
		}
	}
	if result.Marker != "" {
		response["limit"] = limit
		response["marker"] = result.Marker
	}
	setLoadOwnerDirectory(ctx, result.Inspected)

	return response, nil
}
