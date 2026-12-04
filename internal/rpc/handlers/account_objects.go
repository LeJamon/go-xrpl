package handlers

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// AccountObjectsMethod handles account_objects: it enumerates the raw ledger
// entries owned by the account, with type and deletion_blockers_only filters.
type AccountObjectsMethod struct{ baseHandler }

// deletionBlockerFilter matches rippled's deletionBlockers[] in
// doAccountObjects (AccountObjects.cpp).
var deletionBlockerFilter = []entry.Type{
	entry.TypeCheck,
	entry.TypeEscrow,
	entry.TypeNFTokenPage,
	entry.TypePayChannel,
	entry.TypeRippleState,
	entry.TypeXChainOwnedClaimID,
	entry.TypeXChainOwnedCreateAccountClaimID,
	entry.TypeBridge,
	entry.TypeMPTokenIssuance,
	entry.TypeMPToken,
	entry.TypePermissionedDomain,
	entry.TypeVault,
	entry.TypeSponsorship,
}

var sponsorshipSupportedObjectTypes = map[string]bool{
	"Check":           true,
	"Credential":      true,
	"Delegate":        true,
	"DepositPreauth":  true,
	"Escrow":          true,
	"MPToken":         true,
	"MPTokenIssuance": true,
	"NFTokenPage":     true,
	"PayChannel":      true,
	"SignerList":      true,
}

func accountObjectTypeFilter(raw json.RawMessage, blockersOnly bool) ([]entry.Type, *rpcerrors.RpcError) {
	if blockersOnly {
		if raw == nil {
			return deletionBlockerFilter, nil
		}
		if name, ok := strictJsonCppString(raw); ok {
			if info, ok := protocol.LedgerEntryTypeByRPCName(name); ok && slices.Contains(deletionBlockerFilter, info.Type) {
				return []entry.Type{info.Type}, nil
			}
		}
		return []entry.Type{}, nil
	}

	info, err := parseLedgerEntryTypeFilter(raw)
	if err != nil {
		return nil, err
	}
	switch info.Type {
	case entry.TypeAny:
		return nil, nil
	case entry.TypeAmendments, entry.TypeDirectoryNode, entry.TypeFeeSettings, entry.TypeLedgerHashes, entry.TypeNegativeUNL:
		return nil, rpcerrors.RpcErrorInvalidField("type")
	default:
		return []entry.Type{info.Type}, nil
	}
}

func (m *AccountObjectsMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	if rpcErr := validateJsonCppIntegerRange(params); rpcErr != nil {
		return nil, rpcErr
	}
	fields, account, parseErr := accountPageParams(params)
	if parseErr != nil {
		return nil, parseErr
	}
	if err := requireLedgerService(ctx.Services); err != nil {
		return nil, err
	}
	ledgerIndex, ledgerFields, selErr := preflightAccountPage(ctx, params, account, "Failed to get account information", true)
	if selErr != nil {
		return nil, selErr
	}
	deletionBlockersOnly := false
	if raw, ok := fields["deletion_blockers_only"]; ok {
		deletionBlockersOnly = jsonCppBoolRaw(raw)
	}

	objectFilter, typeErr := accountObjectTypeFilter(fields["type"], deletionBlockersOnly)
	if typeErr != nil {
		return nil, typeErr
	}
	limit, limitErr := readLimitField(params, limitAccountObjects, ctx.Role.IsUnlimited())
	if limitErr != nil {
		return nil, limitErr
	}
	markerStr := ""
	var mErr *rpcerrors.RpcError
	if markerRaw, ok := fields["marker"]; ok {
		markerStr, mErr = markerString(markerRaw)
	}
	if mErr != nil {
		return nil, mErr
	}
	if _, present := fields["marker"]; present && !validAccountObjectsMarker(markerStr) {
		return nil, rpcerrors.RpcErrorInvalidField("marker")
	}

	var sponsoredFilter *bool
	if raw, ok := fields["sponsored"]; ok {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, rpcerrors.RpcErrorExpectedField("sponsored", "boolean")
		}
		sponsored, ok := value.(bool)
		if !ok {
			return nil, rpcerrors.RpcErrorExpectedField("sponsored", "boolean")
		}
		sponsoredFilter = &sponsored
	}

	result, err := ctx.Services.Ledger().GetAccountObjects(ctx.Context, account, ledgerIndex, objectFilter, limit, markerStr)
	if err != nil {
		if rerr := mapLedgerLookupErr(err); rerr != nil {
			return nil, rerr
		}
		if errors.Is(err, svcerr.ErrAccountNotFound) {
			return nil, rpcerrors.RpcErrorActNotFound("Account not found.")
		}
		if errors.Is(err, svcerr.ErrInvalidMarker) {
			return nil, rpcerrors.RpcErrorInvalidField("marker")
		}
		return nil, rpcInternalError("account_objects: ledger query failed", err)
	}

	// Build account_objects array with deserialized fields.
	objects := make([]map[string]any, 0, len(result.AccountObjects))
	for _, obj := range result.AccountObjects {
		decoded, err := deserializeLedgerEntry(obj.Data)
		if err != nil {
			// Fallback to raw data if decode fails
			objects = append(objects, map[string]any{
				"index":           strings.ToUpper(obj.Index),
				"LedgerEntryType": obj.LedgerEntryType,
				"data":            strings.ToUpper(hex.EncodeToString(obj.Data)),
			})
			continue
		}
		if sponsoredFilter != nil {
			sponsored, err := accountObjectIsSponsored(obj)
			if err != nil {
				return nil, rpcInternalError("account_objects: sponsorship decoding failed", err)
			}
			if sponsored != *sponsoredFilter {
				continue
			}
		}
		addLedgerEntryJSONFields(decoded, strings.ToUpper(obj.Index), obj.Data)
		objects = append(objects, decoded)
	}

	response := map[string]any{
		"account":         result.Account,
		"account_objects": objects,
	}
	mergeLedgerFields(response, ledgerFields)

	if result.Marker != "" {
		response["limit"] = limit
		response["marker"] = result.Marker
	}

	setLoadMedium(ctx)
	return response, nil
}

func validAccountObjectsMarker(marker string) bool {
	dirIndex, entryIndex, found := strings.Cut(marker, ",")
	if !found {
		return false
	}
	_, dirOK := parseUint256Hex(dirIndex)
	_, entryOK := parseUint256Hex(entryIndex)
	return dirOK && entryOK
}

func accountObjectIsSponsored(object types.AccountObjectItem) (bool, error) {
	if object.LedgerEntryType == "RippleState" {
		var line entry.RippleState
		if err := line.Decode(object.Data); err != nil {
			return false, err
		}
		return line.HasHighSponsor() || line.HasLowSponsor(), nil
	}
	if !sponsorshipSupportedObjectTypes[object.LedgerEntryType] {
		return false, nil
	}
	decoded := entry.NewByName(object.LedgerEntryType)
	if decoded == nil {
		return false, errors.New("unknown sponsored ledger entry type")
	}
	if err := decoded.Decode(object.Data); err != nil {
		return false, err
	}
	sponsored, ok := decoded.(interface{ HasSponsor() bool })
	return ok && sponsored.HasSponsor(), nil
}
