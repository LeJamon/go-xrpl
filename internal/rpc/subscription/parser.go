package subscription

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strings"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

var validStreams = map[types.SubscriptionType]bool{
	types.SubLedger:               true,
	types.SubTransactions:         true,
	types.SubTransactionsProposed: true,
	"rt_transactions":             true,
	types.SubBookChanges:          true,
	types.SubValidations:          true,
	types.SubManifests:            true,
	types.SubPeerStatus:           true,
	types.SubServer:               true,
	types.SubConsensus:            true,
}

var validUnsubscribeStreams = func() map[types.SubscriptionType]bool {
	streams := make(map[types.SubscriptionType]bool, len(validStreams))
	for stream := range validStreams {
		streams[stream] = true
	}
	delete(streams, types.SubBookChanges)
	return streams
}()

var (
	xrpAccountID = [20]byte{}
	noAccountID  = [20]byte{19: 1}
)

func isValidXRPLAddress(address string) bool {
	return addresscodec.IsValidClassicAddress(address)
}

func jsonIsArray(raw json.RawMessage) bool {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\n', '\r':
			continue
		case '[':
			return true
		default:
			return false
		}
	}
	return false
}

func wireArrayElements(raw json.RawMessage, scope *RequestScope) (present, isArray bool, elements []json.RawMessage, rpcErr *rpcerrors.RpcError) {
	return decodeWireArrayElements(raw, func() *rpcerrors.RpcError {
		return scope.consumeRaw(1)
	})
}

func wireArrayElementsWithoutRawBudget(raw json.RawMessage) (present, isArray bool, elements []json.RawMessage, rpcErr *rpcerrors.RpcError) {
	return decodeWireArrayElements(raw, nil)
}

func decodeWireArrayElements(raw json.RawMessage, consumeRaw func() *rpcerrors.RpcError) (present, isArray bool, elements []json.RawMessage, rpcErr *rpcerrors.RpcError) {
	if raw == nil {
		return false, false, nil, nil
	}
	if !jsonIsArray(raw) {
		return true, false, nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return true, true, elements, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	for decoder.More() {
		var element json.RawMessage
		if err := decoder.Decode(&element); err != nil {
			return true, true, elements, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		if consumeRaw != nil {
			if rpcErr := consumeRaw(); rpcErr != nil {
				return true, true, elements, rpcErr
			}
		}
		elements = append(elements, element)
	}
	if _, err := decoder.Token(); err != nil {
		return true, true, elements, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	return true, true, elements, nil
}

func wireArrayLength(raw json.RawMessage) (present, isArray bool, length int, rpcErr *rpcerrors.RpcError) {
	if raw == nil {
		return false, false, 0, nil
	}
	if !jsonIsArray(raw) {
		return true, false, 0, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return true, true, 0, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	for decoder.More() {
		var element json.RawMessage
		if err := decoder.Decode(&element); err != nil {
			return true, true, length, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		length++
	}
	if _, err := decoder.Token(); err != nil {
		return true, true, length, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	return true, true, length, nil
}

func resolveStreams(wireDecoded bool, raw json.RawMessage, typed []types.SubscriptionType, scope *RequestScope) (bool, []types.SubscriptionType, *rpcerrors.RpcError) {
	if !wireDecoded {
		return typed != nil, typed, nil
	}
	present, isArray, elements, rpcErr := wireArrayElements(raw, scope)
	if !present {
		return false, nil, nil
	}
	if !isArray {
		return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	streams := make([]types.SubscriptionType, 0, len(elements))
	for _, element := range elements {
		var stream string
		if json.Unmarshal(element, &stream) != nil {
			return true, streams, rpcerrors.RpcErrorMalformedStream()
		}
		streams = append(streams, types.SubscriptionType(stream))
	}
	return true, streams, rpcErr
}

func resolveAccounts(wireDecoded bool, raw json.RawMessage, typed []string, scope *RequestScope) (bool, []string, *rpcerrors.RpcError) {
	if !wireDecoded {
		return typed != nil, typed, nil
	}
	present, isArray, elements, rpcErr := wireArrayElements(raw, scope)
	if rpcErr != nil {
		return present, nil, rpcErr
	}
	if !present {
		return false, nil, nil
	}
	if !isArray {
		return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	accounts := make([]string, 0, len(elements))
	for _, element := range elements {
		var account string
		if json.Unmarshal(element, &account) != nil {
			return true, nil, nil
		}
		accounts = append(accounts, account)
	}
	return true, accounts, nil
}

func resolveBooks(wireDecoded bool, raw json.RawMessage, typed []types.BookRequest, scope *RequestScope) (bool, []types.BookRequest, *rpcerrors.RpcError) {
	return resolveBooksWithRawBudget(wireDecoded, raw, typed, scope, true)
}

func resolveBooksWithoutRawBudget(wireDecoded bool, raw json.RawMessage, typed []types.BookRequest) (bool, []types.BookRequest, *rpcerrors.RpcError) {
	return resolveBooksWithRawBudget(wireDecoded, raw, typed, nil, false)
}

func resolveBooksWithRawBudget(wireDecoded bool, raw json.RawMessage, typed []types.BookRequest, scope *RequestScope, countRaw bool) (bool, []types.BookRequest, *rpcerrors.RpcError) {
	if !wireDecoded {
		return typed != nil, typed, nil
	}
	var elements []json.RawMessage
	var present, isArray bool
	var rpcErr *rpcerrors.RpcError
	if countRaw {
		present, isArray, elements, rpcErr = wireArrayElements(raw, scope)
	} else {
		present, isArray, elements, rpcErr = wireArrayElementsWithoutRawBudget(raw)
	}
	if !present {
		return false, nil, nil
	}
	if !isArray {
		return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	books := make([]types.BookRequest, 0, len(elements))
	for _, element := range elements {
		var book types.BookRequest
		if json.Unmarshal(element, &book) != nil {
			return true, books, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		books = append(books, book)
	}
	return true, books, rpcErr
}

// resolveMPTIssuances returns the requested MPT issuance IDs, upper-case and
// deduplicated. A present field that is not a non-empty array of 192-bit hex
// IDs is invalidParams.
func resolveMPTIssuances(wireDecoded bool, raw json.RawMessage, typed []string, scope *RequestScope) (bool, []string, *rpcerrors.RpcError) {
	var values []string
	if wireDecoded {
		present, isArray, elements, rpcErr := wireArrayElements(raw, scope)
		if rpcErr != nil {
			return present, nil, rpcErr
		}
		if !present {
			return false, nil, nil
		}
		if !isArray {
			return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		values = make([]string, 0, len(elements))
		for _, element := range elements {
			var value string
			if json.Unmarshal(element, &value) != nil {
				return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
			}
			values = append(values, value)
		}
	} else {
		if typed == nil {
			return false, nil, nil
		}
		values = typed
	}
	if len(values) == 0 {
		return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	ids := make([]string, 0, len(values))
	for _, value := range values {
		id, ok := parseMPTIssuanceID(value)
		if !ok {
			return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		ids = append(ids, id)
	}
	return true, uniqueStrings(ids), nil
}

// parseMPTIssuanceID accepts a 48-character hex MPT issuance ID, or "0" for
// the zero ID, and returns its upper-case form.
func parseMPTIssuanceID(value string) (string, bool) {
	if value == "0" {
		return strings.Repeat("0", 48), true
	}
	if len(value) != 48 {
		return "", false
	}
	if _, err := hex.DecodeString(value); err != nil {
		return "", false
	}
	return strings.ToUpper(value), true
}

func bookSideObject(raw json.RawMessage) (map[string]json.RawMessage, *rpcerrors.RpcError) {
	if raw == nil {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	var side map[string]json.RawMessage
	if json.Unmarshal(raw, &side) != nil {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	return side, nil
}
