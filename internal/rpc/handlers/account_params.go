package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
)

func rawJSONFields(params json.RawMessage) (map[string]json.RawMessage, *rpcerrors.RpcError) {
	fields := make(map[string]json.RawMessage)
	if len(bytes.TrimSpace(params)) == 0 {
		return fields, nil
	}
	if err := json.Unmarshal(params, &fields); err != nil {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	return fields, nil
}

func rawJSONString(raw json.RawMessage) (string, bool) {
	if !isJSONString(raw) {
		return "", false
	}
	var value string
	err := json.Unmarshal(raw, &value)
	return value, err == nil
}

func rawJSONBool(raw json.RawMessage) (bool, bool) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	boolValue, ok := value.(bool)
	return boolValue, ok
}

// strictJsonCppString models isString() followed by asString().
func strictJsonCppString(raw json.RawMessage) (string, bool) {
	value, ok := rawJSONString(raw)
	value, _, _ = strings.Cut(value, "\x00")
	return value, ok
}

func requireAccountExists(ctx context.Context, svc types.AccountQuerier, account, ledgerIndex string) *rpcerrors.RpcError {
	_, err := svc.GetAccountInfo(ctx, account, ledgerIndex)
	if err == nil {
		return nil
	}
	if errors.Is(err, svcerr.ErrAccountNotFound) {
		return rpcerrors.RpcErrorActNotFound("Account not found.")
	}
	if rpcErr := mapLedgerLookupErr(err); rpcErr != nil {
		return rpcErr
	}
	return rpcInternalError("account query: account lookup failed", err)
}

func decodeRawJSONValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func jsonCppBoolRaw(raw json.RawMessage) bool {
	value, err := decodeRawJSONValue(raw)
	if err != nil {
		return false
	}
	switch value := value.(type) {
	case nil:
		return false
	case bool:
		return value
	case json.Number:
		number, err := value.Float64()
		return err == nil && number != 0
	case string:
		return value != "" && value[0] != 0
	case []any:
		return len(value) != 0
	case map[string]any:
		return len(value) != 0
	default:
		return false
	}
}

func jsonCppIntRaw(raw json.RawMessage) (int32, bool) {
	value, err := decodeRawJSONValue(raw)
	if err != nil {
		return 0, false
	}
	switch value := value.(type) {
	case nil:
		return 0, true
	case bool:
		if value {
			return 1, true
		}
		return 0, true
	case json.Number:
		number, err := value.Float64()
		if err != nil || number < math.MinInt32 || number > math.MaxInt32 {
			return 0, false
		}
		return int32(number), true
	case string:
		value, _, _ = strings.Cut(value, "\x00")
		value = strings.TrimPrefix(value, "+")
		if strings.HasPrefix(value, "+") {
			return 0, false
		}
		number, err := strconv.ParseInt(value, 10, 32)
		return int32(number), err == nil
	default:
		return 0, false
	}
}

func jsonCppStringRaw(raw json.RawMessage) (string, bool) {
	value, err := decodeRawJSONValue(raw)
	if err != nil {
		return "", false
	}
	switch value := value.(type) {
	case nil:
		return "", true
	case string:
		return value, true
	case bool:
		if value {
			return "true", true
		}
		return "false", true
	case json.Number:
		return value.String(), true
	default:
		return "", false
	}
}

func jsonCppStringValue(raw json.RawMessage) (string, *rpcerrors.RpcError) {
	value, err := decodeRawJSONValue(raw)
	if err != nil {
		return "", rpcerrors.RpcErrorInvalidParams("")
	}
	return jsonCppString(value)
}

func jsonCppString(value any) (string, *rpcerrors.RpcError) {
	switch value := value.(type) {
	case nil:
		return "", nil
	case string:
		value, _, _ = strings.Cut(value, "\x00")
		return value, nil
	case bool:
		return strconv.FormatBool(value), nil
	case json.Number:
		if strings.ContainsAny(value.String(), ".eE") {
			number, err := value.Float64()
			if err != nil {
				return "", rpcerrors.RpcErrorInvalidParams("")
			}
			return strconv.FormatFloat(number, 'f', 6, 64), nil
		}
		if strings.HasPrefix(value.String(), "-") {
			number, err := strconv.ParseInt(value.String(), 10, 32)
			if err == nil {
				return strconv.FormatInt(number, 10), nil
			}
		} else if number, err := strconv.ParseUint(value.String(), 10, 32); err == nil {
			return strconv.FormatUint(number, 10), nil
		}
		return "", rpcerrors.RpcErrorInvalidParams("")
	default:
		return "", rpcerrors.RpcErrorHandlerException()
	}
}
