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
		if typed != nil {
			scope.chargeListEntries(len(typed))
		}
		return typed != nil, typed, nil
	}
	present, isArray, elements, rpcErr := wireArrayElements(raw, scope)
	if isArray {
		scope.chargeListEntries(len(typed))
	}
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

func resolveBooksForSubscribe(wireDecoded bool, raw json.RawMessage, typed []types.BookRequest, subscriptionCap int) (bool, []types.BookRequest, *rpcerrors.RpcError) {
	if !wireDecoded {
		if tooManySubscribeBookEntries(len(typed), subscriptionCap) {
			return true, nil, rpcerrors.RpcErrorInvalidParams("Too many book entries in one request.")
		}
		return typed != nil, typed, nil
	}
	if raw == nil {
		return false, nil, nil
	}
	if !jsonIsArray(raw) {
		return true, nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	entryCount := 0
	present, _, elements, rpcErr := decodeWireArrayElements(raw, func() *rpcerrors.RpcError {
		entryCount++
		if tooManySubscribeBookEntries(entryCount, subscriptionCap) {
			return rpcerrors.RpcErrorInvalidParams("Too many book entries in one request.")
		}
		return nil
	})
	if rpcErr != nil {
		return present, nil, rpcErr
	}
	books := make([]types.BookRequest, 0, len(elements))
	for _, element := range elements {
		var book types.BookRequest
		if json.Unmarshal(element, &book) != nil {
			return true, books, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		books = append(books, book)
	}
	return true, books, nil
}

func tooManySubscribeBookEntries(entryCount, subscriptionCap int) bool {
	if subscriptionCap < 0 {
		return entryCount > MaxSubscribeBookSnapshots
	}
	return entryCount > subscriptionCap && entryCount-subscriptionCap > MaxSubscribeBookSnapshots
}

// resolveMPTIssuances returns the requested MPT issuance IDs, upper-case and
// deduplicated. A present field that is not a non-empty array of 192-bit hex
// IDs is invalidParams.
func resolveMPTIssuances(wireDecoded bool, raw json.RawMessage, typed []string, scope *RequestScope) (bool, []string, *rpcerrors.RpcError) {
	var values []string
	if wireDecoded {
		present, isArray, elements, rpcErr := wireArrayElements(raw, scope)
		if isArray {
			scope.chargeListEntries(len(typed))
		}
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
		scope.chargeListEntries(len(typed))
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
