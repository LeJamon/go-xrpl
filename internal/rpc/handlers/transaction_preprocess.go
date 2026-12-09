package handlers

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	binarycodecdefs "github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
)

type transactionPreprocessMode uint8

const (
	transactionPreprocessSign transactionPreprocessMode = iota
	transactionPreprocessSignFor
	transactionPreprocessSubmitMultisigned
	transactionPreprocessSimulate
)

type transactionPreprocessOptions struct {
	mode               transactionPreprocessMode
	rejectTxnSignature bool
	signingPubKey      string
	signatureTarget    string
}

func decodeTransactionJSON(raw json.RawMessage) (map[string]any, *rpcerrors.RpcError) {
	value, _, err := types.ParseJSONValue(raw)
	fields, ok := value.(map[string]any)
	if err != nil || !ok {
		return nil, rpcerrors.RpcErrorExpectedField("tx_json", "object")
	}
	return fields, nil
}

// A malformed fee estimate uses the reference fee. The request itself is validated after autofill.
func parseFeeEstimate(request map[string]any) tx.Transaction {
	raw, err := json.Marshal(request)
	if err != nil {
		return nil
	}
	fields, rpcErr := decodeTransactionJSON(raw)
	if rpcErr != nil {
		return nil
	}
	if _, ok := fields["Fee"]; !ok {
		fields["Fee"] = "0"
	}
	if _, ok := fields["Sequence"]; !ok {
		fields["Sequence"] = "0"
	}
	if rpcErr := autofillSignatureObject(fields, "tx", false); rpcErr != nil {
		return nil
	}
	transaction, _ := preprocessTransaction(fields, transactionPreprocessOptions{mode: transactionPreprocessSign})
	return transaction
}

// preprocessTransaction performs the serialized-field validation and returns
// the parsed transaction that the caller subsequently mutates. Callers must
// flatten the object after mutation; the parser's raw bytes are retained only
// for signing preimages and are never used for the final response/submit blob.
func preprocessTransaction(
	txMap map[string]any,
	options transactionPreprocessOptions,
) (tx.Transaction, *rpcerrors.RpcError) {
	if message := serializedFieldParseMessage(txMap, "tx_json", binarycodecdefs.Get()); message != "" {
		return nil, rpcerrors.RpcErrorInvalidParams(message)
	}
	delete(txMap, "hash")
	delete(txMap, "index")

	if options.signatureTarget != "" {
		var target map[string]any
		value, exists := txMap[options.signatureTarget]
		if !exists {
			target = make(map[string]any)
			txMap[options.signatureTarget] = target
		} else {
			var ok bool
			target, ok = value.(map[string]any)
			if !ok {
				return nil, rpcerrors.RpcErrorInvalidParams(
					"Field 'tx_json." + options.signatureTarget + "' is not a JSON object.")
			}
		}
		if options.mode == transactionPreprocessSignFor {
			delete(target, "SigningPubKey")
		} else {
			target["SigningPubKey"] = options.signingPubKey
		}
	} else if options.signingPubKey != "" {
		txMap["SigningPubKey"] = options.signingPubKey
	}

	transactionTypeCode, rpcErr := parseTransactionTypeCode(txMap["TransactionType"])
	if rpcErr != nil {
		return nil, rpcErr
	}
	transactionTypeName, err := binarycodecdefs.Get().TransactionTypeName(int32(transactionTypeCode))
	if err != nil {
		if options.mode == transactionPreprocessSimulate {
			return nil, rpcerrors.RpcErrorInvalidTransaction(fmt.Sprintf("Invalid transaction type %d", transactionTypeCode))
		}
		if options.mode != transactionPreprocessSubmitMultisigned {
			return nil, rpcerrors.RpcErrorTransactionConstruction()
		}
		return nil, rpcerrors.RpcErrorInvalidTransactionType(transactionTypeCode)
	}
	txMap["TransactionType"] = transactionTypeName
	txType, _ := tx.TypeFromName(transactionTypeName)

	if err := tx.ValidateTemplateFields(txType, txMap); err != nil {
		if options.mode == transactionPreprocessSimulate {
			return nil, rpcerrors.RpcErrorInvalidTransaction(err.Error())
		}
		return nil, rpcerrors.RpcErrorInvalidParams(err.Error())
	}
	if options.mode != transactionPreprocessSimulate {
		if reason := tx.TransactionMapLocalChecksFailureReason(txType, txMap); reason != "" {
			return nil, rpcerrors.RpcErrorInvalidParams(reason)
		}
	}

	transaction, rpcErr := parseTransactionForSigning(txMap)
	if rpcErr != nil {
		if options.mode == transactionPreprocessSimulate {
			return nil, rpcerrors.RpcErrorInvalidTransaction(rpcErr.Message)
		}
		return nil, rpcErr
	}
	if options.mode == transactionPreprocessSubmitMultisigned && transaction.GetCommon().SigningPubKey != "" {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid  SigningPubKey field.  Field must be empty when multi-signing.")
	}
	if options.rejectTxnSignature {
		if _, present := txMap["TxnSignature"]; present {
			return nil, rpcerrors.RpcErrorSigningMalformed()
		}
	}
	return transaction, nil
}

func parseTransactionTypeCode(value any) (uint16, *rpcerrors.RpcError) {
	switch value := value.(type) {
	case string:
		code, err := binarycodecdefs.Get().TransactionTypeCode(value)
		if err != nil {
			return 0, rpcerrors.RpcErrorInvalidParams("Field 'tx_json.TransactionType' has invalid data.")
		}
		return uint16(code), nil
	case uint16:
		return value, nil
	case uint8:
		return uint16(value), nil
	case uint32:
		if value > math.MaxUint16 {
			return 0, rpcerrors.RpcErrorInvalidParams("Field 'tx_json.TransactionType' has invalid data.")
		}
		return uint16(value), nil
	case int:
		if value < 0 || value > math.MaxUint16 {
			return 0, rpcerrors.RpcErrorInvalidParams("Field 'tx_json.TransactionType' has invalid data.")
		}
		return uint16(value), nil
	case int64:
		if value < 0 || value > math.MaxUint16 {
			return 0, rpcerrors.RpcErrorInvalidParams("Field 'tx_json.TransactionType' has invalid data.")
		}
		return uint16(value), nil
	case float64:
		if value < 0 || value > math.MaxUint16 || value != math.Trunc(value) {
			return 0, rpcerrors.RpcErrorInvalidParams("Field 'tx_json.TransactionType' has invalid data.")
		}
		return uint16(value), nil
	case json.Number:
		parsed, err := value.Int64()
		if err != nil || parsed < 0 || parsed > math.MaxUint16 {
			return 0, rpcerrors.RpcErrorInvalidParams("Field 'tx_json.TransactionType' has invalid data.")
		}
		return uint16(parsed), nil
	default:
		return 0, rpcerrors.RpcErrorInvalidParams("Field 'tx_json.TransactionType' has invalid data.")
	}
}

func canonicalAccountID(value string) (string, error) {
	if _, _, err := addresscodec.DecodeClassicAddressToAccountID(value); err == nil {
		return value, nil
	}
	if len(value) != 40 {
		return "", addresscodec.ErrInvalidClassicAddress
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != 20 {
		return "", addresscodec.ErrInvalidClassicAddress
	}
	return addresscodec.EncodeAccountIDToClassicAddress(decoded)
}

func flattenCanonicalTransaction(transaction tx.Transaction, source map[string]any) (map[string]any, error) {
	flat, err := tx.CurrentTransactionFields(transaction)
	if err != nil {
		return nil, err
	}
	mergeExplicitEmptyFields(flat, source)
	flat = canonicalTransactionJSON(flat).(map[string]any)
	return flat, nil
}

func encodeCanonicalTransaction(fields map[string]any) (string, error) {
	encoded, err := binarycodec.EncodeDecodedFields(fields)
	if err != nil {
		return "", err
	}
	return protocol.UpperHex(encoded), nil
}

func canonicalTransactionJSON(value any) any {
	switch value := value.(type) {
	case map[string]any:
		if currency, ok := value["currency"].(string); ok && len(currency) == 40 {
			if raw, err := hex.DecodeString(currency); err == nil {
				value["currency"], _ = binarytypes.DecodeCurrencyCode(raw)
			}
		}
		if code, ok := value["PermissionValue"].(uint32); ok {
			if name, err := binarycodecdefs.Get().DelegatablePermissionName(int32(code)); err == nil {
				value["PermissionValue"] = name
			}
		}
		for field, child := range value {
			value[field] = canonicalTransactionJSON(child)
		}
		return value
	case []any:
		for i, child := range value {
			value[i] = canonicalTransactionJSON(child)
		}
		return value
	case []map[string]any:
		result := make([]any, len(value))
		for i, child := range value {
			result[i] = canonicalTransactionJSON(child)
		}
		return result
	default:
		return value
	}
}

func normalizeSignerResponseContainers(transactionMap map[string]any) {
	normalizeSignerResponseContainer(transactionMap)
	for _, target := range []string{counterpartySignatureField, sponsorSignatureField} {
		if nested, ok := transactionMap[target].(map[string]any); ok {
			normalizeSignerResponseContainer(nested)
		}
	}
}

func normalizeSignerResponseContainer(fields map[string]any) {
	signers, ok := fields["Signers"].([]any)
	if !ok {
		return
	}
	result := make([]map[string]any, len(signers))
	for i, signer := range signers {
		wrapper, ok := signer.(map[string]any)
		if !ok {
			return
		}
		result[i] = wrapper
	}
	fields["Signers"] = result
}

func mergeExplicitEmptyFields(destination, source map[string]any) {
	for field, sourceValue := range source {
		destinationValue, present := destination[field]
		if !present {
			if isEmptyJSONValue(sourceValue) {
				destination[field] = sourceValue
			}
			continue
		}
		mergeExplicitEmptyValue(destinationValue, sourceValue)
	}
}

func mergeExplicitEmptyValue(destination, source any) {
	sourceMap, sourceIsMap := source.(map[string]any)
	if sourceIsMap {
		if destinationMap, ok := destination.(map[string]any); ok {
			mergeExplicitEmptyFields(destinationMap, sourceMap)
		}
		return
	}
	sourceSlice, sourceIsSlice := source.([]any)
	if !sourceIsSlice {
		return
	}
	switch destinationSlice := destination.(type) {
	case []any:
		for i := 0; i < len(sourceSlice) && i < len(destinationSlice); i++ {
			mergeExplicitEmptyValue(destinationSlice[i], sourceSlice[i])
		}
	case []map[string]any:
		for i := 0; i < len(sourceSlice) && i < len(destinationSlice); i++ {
			if sourceMap, ok := sourceSlice[i].(map[string]any); ok {
				mergeExplicitEmptyFields(destinationSlice[i], sourceMap)
			}
		}
	}
}

func isEmptyJSONValue(value any) bool {
	switch value := value.(type) {
	case nil:
		return true
	case string:
		return value == ""
	case []any:
		return len(value) == 0
	case map[string]any:
		return len(value) == 0
	default:
		return false
	}
}
