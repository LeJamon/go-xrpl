package handlers

import (
	"encoding/hex"
	"encoding/json"
	"errors"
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

// deletionBlockerTypes lists SLE types that block account deletion.
// Matches rippled's deletionBlockers[] in doAccountObjects (AccountObjects.cpp).
// These are types for which nonObligationDeleter() returns nullptr in DeleteAccount.cpp.
var deletionBlockerTypes = map[string]bool{
	"check":                                true,
	"escrow":                               true,
	"nft_page":                             true,
	"payment_channel":                      true,
	"state":                                true,
	"xchain_owned_claim_id":                true,
	"xchain_owned_create_account_claim_id": true,
	"bridge":                               true,
	"mpt_issuance":                         true,
	"mptoken":                              true,
	"permissioned_domain":                  true,
	"vault":                                true,
	"sponsorship":                          true,
}

var nonAccountObjectTypes = map[string]bool{
	"Amendments":    true,
	"DirectoryNode": true,
	"FeeSettings":   true,
	"LedgerHashes":  true,
	"NegativeUNL":   true,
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

	typeRaw, typePresent := fields["type"]
	effectiveType := ""
	forceEmptyResults := false
	deletionBlockerType := ""

	if deletionBlockersOnly {
		if typePresent {
			var ok bool
			deletionBlockerType, ok = strictJsonCppString(typeRaw)
			if !ok || !deletionBlockerTypes[deletionBlockerType] {
				deletionBlockerType = ""
				forceEmptyResults = true
			} else {
				effectiveType = deletionBlockerType
			}
		}
	} else {
		ledgerType, typeErr := parseLedgerEntryTypeFilter(typeRaw)
		if typeErr != nil {
			return nil, typeErr
		}
		if nonAccountObjectTypes[ledgerType.Name] {
			return nil, rpcerrors.RpcErrorInvalidField("type")
		}
		effectiveType = ledgerType.RPCName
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

	result, err := ctx.Services.Ledger().GetAccountObjects(ctx.Context, account, ledgerIndex, effectiveType, limit, markerStr)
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

	// Build account_objects array with deserialized fields. When
	// forceEmptyResults is set (deletion_blockers_only intersected with a
	// non-blocker type), skip enumeration entirely and keep the ledger
	// metadata from the service response.
	objects := make([]map[string]any, 0, len(result.AccountObjects))
	if forceEmptyResults {
		result.AccountObjects = nil
	}
	for _, obj := range result.AccountObjects {
		if deletionBlockersOnly {
			objTypeLower := sleTypeToRPCName(obj.LedgerEntryType)
			if deletionBlockerType != "" && objTypeLower != deletionBlockerType {
				continue
			}
			if deletionBlockerType == "" && !deletionBlockerTypes[objTypeLower] {
				continue
			}
		}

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

// sleTypeToRPCName converts a PascalCase SLE type name to the rippled RPC name
// (lowercase/snake_case) used in the deletionBlockerTypes map.
func sleTypeToRPCName(sleType string) string {
	if info, ok := protocol.LedgerEntryTypeByName(sleType); ok && !info.Deprecated && info.RPCName != "" {
		return info.RPCName
	}
	return strings.ToLower(sleType)
}
