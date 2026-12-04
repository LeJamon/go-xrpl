package handlers

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	ledgerstate "github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/protocol"
)

// LedgerDataMethod handles the ledger_data RPC method
type LedgerDataMethod struct{ baseHandler }

func (m *LedgerDataMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	parsedLedgerSpec, _, ledgerSpecErr := parseLedgerSpecifier(params)
	if ledgerSpecErr != nil {
		return nil, ledgerSpecErr
	}
	targetLedger, lookupValidated, lookupErr := lookupLedger(ctx, parsedLedgerSpec)
	if lookupErr != nil {
		return nil, lookupErr
	}
	fields := make(map[string]json.RawMessage)
	if params != nil {
		if err := json.Unmarshal(params, &fields); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
	}
	markerStr := ""
	markerRaw, hasMarker := fields["marker"]
	if hasMarker {
		key, ok := tryParseHex256(markerRaw)
		if !ok {
			return nil, rpcerrors.RpcErrorExpectedField("marker", "valid")
		}
		markerStr = FormatLedgerHash(key)
	}

	binaryMode := false
	if raw, ok := fields["binary"]; ok {
		var valid bool
		binaryMode, valid = rawJSONBool(raw)
		if !valid {
			return nil, rpcerrors.RpcErrorExpectedField("binary", "boolean")
		}
	}

	limit, limitErr := ledgerDataLimit(fields, binaryMode, ctx.Role.IsUnlimited())
	if limitErr != nil {
		return nil, limitErr
	}

	entryType, typeErr := parseLedgerEntryTypeFilter(fields["type"])
	if typeErr != nil {
		return nil, typeErr
	}

	source, ok := targetLedger.(types.LedgerDataSource)
	if !ok {
		return nil, rpcInternalInvariantError("ledger_data: ledger cannot page state")
	}
	result, err := source.GetLedgerData(ctx.Context, limit, markerStr)
	if err != nil {
		if rerr := mapLedgerLookupErr(err); rerr != nil {
			return nil, rerr
		}
		// rippled's doLedgerData rejects a present-but-unparseable marker with
		// expected_field_error(jss::marker, "valid").
		if errors.Is(err, svcerr.ErrInvalidMarker) {
			return nil, rpcerrors.RpcErrorExpectedField("marker", "valid")
		}
		return nil, rpcInternalError("ledger_data: ledger query failed", err)
	}

	// Build state array based on binary flag
	state := make([]map[string]any, 0, len(result.State))
	for _, item := range result.State {
		if entryType.Type != 0 {
			itemType, err := ledgerstate.DecodeType(item.Data)
			if err != nil || itemType != entryType.Type {
				continue
			}
		}
		// Ensure index is uppercase hex (matching rippled's to_string(key))
		upperIndex := strings.ToUpper(item.Index)

		decodedMap, decodeErr := deserializeLedgerEntry(item.Data)

		if binaryMode {
			// Binary format: data as uppercase hex and index
			state = append(state, map[string]any{
				"data":  strings.ToUpper(hex.EncodeToString(item.Data)),
				"index": upperIndex,
			})
		} else {
			// JSON format: deserialize the ledger entry
			if decodeErr != nil {
				// Fallback to binary format if deserialization fails
				state = append(state, map[string]any{
					"data":  strings.ToUpper(hex.EncodeToString(item.Data)),
					"index": upperIndex,
				})
			} else {
				if decodedMap != nil {
					addLedgerEntryJSONFields(decodedMap, upperIndex, item.Data)
					state = append(state, decodedMap)
				} else {
					state = append(state, map[string]any{
						"data":  strings.ToUpper(hex.EncodeToString(item.Data)),
						"index": upperIndex,
					})
				}
			}
		}
	}

	response := map[string]any{
		"ledger_hash":  FormatLedgerHash(targetLedger.Hash()),
		"ledger_index": targetLedger.Sequence(),
		"state":        state,
		"validated":    result.Validated,
	}
	if !targetLedger.IsClosed() {
		response["ledger_current_index"] = targetLedger.Sequence()
	}
	response["validated"] = lookupValidated

	// Include ledger header info on first query (when no marker was provided)
	if !hasMarker {
		ledgerJSON, ledgerErr := buildLedgerJSON(targetLedger, binaryMode, false, ctx.ApiVersion)
		if ledgerErr != nil {
			return nil, rpcInternalError("ledger_data: map root lookup failed", ledgerErr)
		}
		response["ledger"] = ledgerJSON
	}

	if result.Marker != "" {
		response["marker"] = result.Marker
	}

	return response, nil
}

func ledgerDataLimit(params map[string]json.RawMessage, binary, unlimited bool) (uint32, *rpcerrors.RpcError) {
	maxLimit := uint64(limitLedgerData.Default)
	if binary {
		maxLimit = uint64(limitLedgerDataBinary.Default)
	}
	raw, ok := params["limit"]
	if !ok {
		return uint32(maxLimit), nil
	}

	value, err := decodeRawJSONValue(raw)
	if err != nil {
		return 0, rpcerrors.RpcErrorExpectedField("limit", "integer")
	}
	switch value := value.(type) {
	case bool:
	case json.Number:
		if strings.ContainsAny(value.String(), ".eE") {
			return 0, rpcerrors.RpcErrorExpectedField("limit", "integer")
		}
	default:
		return 0, rpcerrors.RpcErrorExpectedField("limit", "integer")
	}
	limit, ok := jsonCppIntRaw(raw)
	if !ok {
		return 0, rpcerrors.RpcErrorHandlerException()
	}
	if limit < 0 || (!unlimited && uint64(limit) > maxLimit) {
		return uint32(maxLimit), nil
	}
	return uint32(limit), nil
}

func parseLedgerEntryTypeFilter(raw json.RawMessage) (protocol.LedgerEntryTypeInfo, *rpcerrors.RpcError) {
	if raw == nil {
		return protocol.LedgerEntryTypeInfo{}, nil
	}
	value, ok := strictJsonCppString(raw)
	if !ok {
		return protocol.LedgerEntryTypeInfo{}, rpcerrors.RpcErrorExpectedField("type", "string")
	}
	for _, candidate := range protocol.LedgerEntryTypes() {
		if candidate.Deprecated || candidate.RPCName == "" {
			continue
		}
		// Canonical names are ASCII. A Unicode fold equivalent has a different byte length.
		if value == candidate.RPCName || (len(value) == len(candidate.Name) && strings.EqualFold(value, candidate.Name)) {
			return candidate, nil
		}
	}
	return protocol.LedgerEntryTypeInfo{}, rpcerrors.RpcErrorInvalidField("type")
}

// deserializeLedgerEntry converts binary ledger entry data to JSON format
func deserializeLedgerEntry(data []byte) (map[string]any, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty data")
	}

	// Use the binary codec's Decode function to convert binary to JSON
	return binarycodec.Decode(hex.EncodeToString(data))
}
