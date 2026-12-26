package handlers

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// GatewayBalancesMethod handles the gateway_balances RPC method
type GatewayBalancesMethod struct{ baseHandler }

func (m *GatewayBalancesMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	if err := requireLedgerService(ctx.Services); err != nil {
		return nil, err
	}

	parsedLedgerSpec, _, ledgerSpecErr := parseLedgerSpecifier(params)
	if ledgerSpecErr != nil {
		return nil, ledgerSpecErr
	}
	ledgerIndex, selErr := resolveLedgerSelector(parsedLedgerSpec)
	if selErr != nil {
		return nil, selErr
	}
	ledger, validated, queryCtx, lookupErr := lookupLedgerWithContext(ctx, parsedLedgerSpec)
	if lookupErr != nil {
		return nil, lookupErr
	}

	rawFields, fieldsErr := rawJSONFields(params)
	if fieldsErr != nil {
		return nil, fieldsErr
	}
	accountValue, hasAccount := rawFields["account"]
	identValue, hasIdent := rawFields["ident"]
	if !hasAccount && !hasIdent {
		return nil, rpcerrors.RpcErrorMissingField("account")
	}
	account := ""
	if hasAccount {
		var valid bool
		account, valid = rawJSONString(accountValue)
		if !valid {
			return nil, rpcerrors.RpcErrorInvalidField("account")
		}
	}
	if hasIdent {
		ident, valid := rawJSONString(identValue)
		if !valid {
			return nil, rpcerrors.RpcErrorInvalidField("ident")
		}
		if !hasAccount {
			account = ident
		}
	}

	var request struct {
		HotWallet json.RawMessage `json:"hotwallet,omitempty"`
	}

	if err := parseParams(params, &request); err != nil {
		return nil, err
	}
	if !types.IsValidClassicAddress(account) {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
	}
	lookupExtra := ledgerEntryResponseFields(ledger, validated)
	lookupExtra["account"] = account
	if ctx.ApiVersion > 1 {
		if accountErr := requireAccountExists(queryCtx, ctx.Services.Ledger(), account, ledgerIndex); accountErr != nil {
			return nil, accountErr.WithExtra(lookupExtra)
		}
	}
	invalidHotWallet := func() *rpcerrors.RpcError {
		if ctx.ApiVersion < 2 {
			return rpcerrors.RpcErrorInvalidHotWallet().WithExtra(lookupExtra)
		}
		return rpcerrors.RpcErrorInvalidParams("Invalid parameters.").WithExtra(lookupExtra)
	}
	setLoadHeavy(ctx)

	// Parse hotwallet parameter - can be a string or array of strings
	var hotWallets []string
	if len(request.HotWallet) > 0 {
		// Try to parse as a single string first
		var singleWallet string
		if err := json.Unmarshal(request.HotWallet, &singleWallet); err == nil {
			// JSON null also unmarshals to ""; rippled treats null as a valid
			// empty hotwallet set but an empty-string hotwallet as an
			// unparseable address.
			if singleWallet != "" {
				hotWallets = []string{singleWallet}
			} else if string(bytes.TrimSpace(request.HotWallet)) != "null" {
				return nil, invalidHotWallet()
			}
		} else {
			// Try to parse as an array of strings
			var walletArray []string
			if err := json.Unmarshal(request.HotWallet, &walletArray); err == nil {
				hotWallets = walletArray
			} else {
				return nil, invalidHotWallet()
			}
		}
	}

	// Get gateway balances from the ledger service
	result, err := ctx.Services.Ledger().GetGatewayBalances(
		queryCtx,
		account,
		hotWallets,
		ledgerIndex,
	)
	if err != nil {
		if rerr := mapLedgerLookupErr(err); rerr != nil {
			setLoadReference(ctx)
			return nil, rerr
		}
		if errors.Is(err, svcerr.ErrAccountNotFound) {
			return nil, rpcerrors.RpcErrorActNotFound("Account not found.").WithExtra(lookupExtra)
		}
		if errors.Is(err, svcerr.ErrAccountMalformed) {
			return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
		}
		if errors.Is(err, svcerr.ErrInvalidHotWallet) {
			return nil, invalidHotWallet()
		}
		return nil, rpcInternalError("gateway_balances: ledger query failed", err)
	}

	// Build response matching rippled's GatewayBalances.cpp format: rippled only
	// emits obligations/balances/frozen_balances/assets/locked when non-empty
	// (GatewayBalances.cpp:241-288 `if (!...empty())`).
	response := ledgerEntryResponseFields(ledger, validated)
	response["account"] = result.Account

	// Helper to convert account->[]CurrencyBalance map to JSON-friendly structure
	convertBalanceMap := func(src map[string][]types.CurrencyBalance) map[string]any {
		out := make(map[string]any)
		for acct, bals := range src {
			balArray := make([]map[string]any, len(bals))
			for i, b := range bals {
				balArray[i] = map[string]any{
					"currency": b.Currency,
					"value":    b.Value,
				}
			}
			out[acct] = balArray
		}
		return out
	}

	if len(result.Obligations) > 0 {
		response["obligations"] = result.Obligations
	}
	if len(result.Balances) > 0 {
		response["balances"] = convertBalanceMap(result.Balances)
	}
	if len(result.Assets) > 0 {
		response["assets"] = convertBalanceMap(result.Assets)
	}
	if len(result.FrozenBalances) > 0 {
		response["frozen_balances"] = convertBalanceMap(result.FrozenBalances)
	}
	if len(result.Locked) > 0 {
		response["locked"] = result.Locked
	}

	return response, nil
}
