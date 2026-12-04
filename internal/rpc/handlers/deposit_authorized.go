package handlers

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// DepositAuthorizedMethod handles the deposit_authorized RPC method
type DepositAuthorizedMethod struct{ baseHandler }

func (m *DepositAuthorizedMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	rawFields, fieldsErr := rawJSONFields(params)
	if fieldsErr != nil {
		return nil, fieldsErr
	}
	sourceRaw, hasSource := rawFields["source_account"]
	if !hasSource {
		return nil, rpcerrors.RpcErrorMissingField("source_account")
	}
	sourceAccount, validSource := strictJsonCppString(sourceRaw)
	if !validSource {
		return nil, rpcerrors.RpcErrorExpectedField("source_account", "a string")
	}
	if !types.IsValidClassicAddress(sourceAccount) {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
	}
	destinationRaw, hasDestination := rawFields["destination_account"]
	if !hasDestination {
		return nil, rpcerrors.RpcErrorMissingField("destination_account")
	}
	destinationAccount, validDestination := strictJsonCppString(destinationRaw)
	if !validDestination {
		return nil, rpcerrors.RpcErrorExpectedField("destination_account", "a string")
	}
	if !types.IsValidClassicAddress(destinationAccount) {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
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
	response := ledgerEntryResponseFields(ledger, validated)
	reader, ok := ledger.(types.DepositAuthorizationReader)
	if !ok {
		return nil, rpcInternalInvariantError("deposit_authorized: ledger cannot query authorizations")
	}
	credentials := depositCredentialIDs(rawFields["credentials"])
	authorized, err := reader.DepositAuthorized(ctx.Context, sourceAccount, destinationAccount, credentials)
	if err != nil {
		switch {
		case errors.Is(err, svcerr.ErrSrcAccountNotFound):
			return nil, rpcerrors.RpcErrorSrcActNotFound("Source account not found.").WithExtra(response)
		case errors.Is(err, svcerr.ErrDstAccountNotFound):
			return nil, rpcerrors.RpcErrorDstActNotFound("Destination account not found.").WithExtra(response)
		case errors.Is(err, svcerr.ErrEmptyCredentials):
			return nil, rpcerrors.RpcErrorExpectedField("credentials", "is non-empty array of CredentialID(hash256)")
		case errors.Is(err, svcerr.ErrTooManyCredentials):
			return nil, rpcerrors.RpcErrorExpectedField("credentials", "array too long")
		case errors.Is(err, svcerr.ErrInvalidCredentialFormat):
			return nil, rpcerrors.RpcErrorExpectedField("credentials", "an array of CredentialID(hash256)")
		case errors.Is(err, svcerr.ErrBadCredentials):
			// Detail follows the sentinel as "bad credentials: <detail>";
			// strip the prefix so the wire message matches rippled's
			// DepositAuthorized.cpp emit ("credentials don't exist", etc.).
			detail := err.Error()
			if idx := strings.Index(detail, ": "); idx >= 0 {
				detail = detail[idx+2:]
			}
			return nil, rpcerrors.RpcErrorBadCredentials(detail).WithExtra(response)
		}
		return nil, rpcInternalError("deposit_authorized: ledger query failed", err)
	}

	response["source_account"] = sourceAccount
	response["destination_account"] = destinationAccount
	response["deposit_authorized"] = authorized

	// Echo credentials in response if provided (matches rippled)
	if len(credentials) > 0 {
		response["credentials"] = credentials
	}

	return response, nil
}

func depositCredentialIDs(raw json.RawMessage) []string {
	if raw == nil {
		return nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return []string{}
	}
	credentials := make([]string, len(entries))
	for i, entry := range entries {
		// A non-string becomes the same invalid ID as an empty string. The ledger
		// checks each ID in order, so an earlier missing credential takes precedence.
		credentials[i], _ = strictJsonCppString(entry)
	}
	return credentials
}

func (m *DepositAuthorizedMethod) RequiredCondition() types.Condition {
	return types.NeedsCurrentLedger
}
