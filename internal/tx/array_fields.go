package tx

import (
	"fmt"
	"reflect"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
)

var arrayElements = map[string]string{
	"Signers":                         "Signer",
	"SignerEntries":                   "SignerEntry",
	"Template":                        "TemplateEntry",
	"Memos":                           "Memo",
	"NFTokens":                        "NFToken",
	"VoteSlots":                       "VoteEntry",
	"AdditionalBooks":                 "Book",
	"Majorities":                      "Majority",
	"DisabledValidators":              "DisabledValidator",
	"XChainClaimAttestations":         "XChainClaimProofSig",
	"XChainCreateAccountAttestations": "XChainCreateAccountProofSig",
	"PriceDataSeries":                 "PriceData",
	"AuthAccounts":                    "AuthAccount",
	"AuthorizeCredentials":            "Credential",
	"UnauthorizeCredentials":          "Credential",
	"AcceptedCredentials":             "Credential",
	"Permissions":                     "Permission",
	"RawTransactions":                 "RawTransaction",
	"BatchSigners":                    "BatchSigner",
}

// Preserve signed wrappers and Memo members that the typed projection
// cannot represent, but only until that projection changes.
type legacyArrayField struct {
	wire      any
	projected any
}

func (f legacyArrayField) matches(current any) bool {
	return reflect.DeepEqual(f.projected, current)
}

func isMemoField(name string) bool {
	return name == "MemoType" || name == "MemoData" || name == "MemoFormat"
}

func hasExtraMemoFields(memos []MemoWrapper) bool {
	for _, entry := range memos {
		for name := range entry.Memo.presentFields {
			if !isMemoField(name) {
				return true
			}
		}
	}
	return false
}

func saveLegacyArrayFields(transaction Transaction, fields map[string]any) error {
	var projected map[string]any
	for name, value := range fields {
		extraMemo := name == "Memos" && hasExtraMemoFields(transaction.GetCommon().Memos)
		if !extraMemo && arrayFieldFailure(name, value) == "" {
			continue
		}
		if projected == nil {
			var err error
			projected, err = transaction.Flatten()
			if err != nil {
				return err
			}
			transaction.GetCommon().legacyArrayFields = make(map[string]legacyArrayField)
		}
		transaction.GetCommon().legacyArrayFields[name] = legacyArrayField{
			wire: cloneTransactionFieldValue(value), projected: cloneTransactionFieldValue(projected[name]),
		}
	}
	return nil
}

// Historical transactions address fields by their contents when an array uses a different wrapper.
func projectLegacyArrayFields(fields map[string]any) map[string]any {
	var projected map[string]any
	for name, raw := range fields {
		if arrayFieldFailure(name, raw) == "" {
			continue
		}
		if projected == nil {
			projected = cloneFields(fields)
		}
		switch v := raw.(type) {
		case map[string]any:
			projected[name] = projectLegacyArrayFields(v)
		case []any:
			items := make([]any, len(v))
			for i, item := range v {
				entry, ok := item.(map[string]any)
				if !ok || len(entry) != 1 {
					items[i] = item
					continue
				}
				for actual, value := range entry {
					wrapper := actual
					// Batch keeps its original wrapper for its own amendment gate.
					if expected := arrayElements[name]; expected != "" && name != "RawTransactions" {
						wrapper = expected
					}
					if object, ok := value.(map[string]any); ok {
						value = projectLegacyArrayFields(object)
					}
					items[i] = map[string]any{wrapper: value}
				}
			}
			projected[name] = items
		}
	}
	if projected != nil {
		return projected
	}
	return fields
}

func (c *Common) restoreArrayFields(fields map[string]any) {
	for name, saved := range c.legacyArrayFields {
		if saved.matches(fields[name]) {
			fields[name] = cloneTransactionFieldValue(saved.wire)
		}
	}
}

func arrayFieldFailure(name string, value any) string {
	switch v := value.(type) {
	case map[string]any:
		return arrayElementsFailure(v)
	case []any:
		for _, raw := range v {
			entry, _ := raw.(map[string]any)
			if reason := arrayEntryFailure(name, entry); reason != "" {
				return reason
			}
		}
	case []map[string]any:
		for _, entry := range v {
			if reason := arrayEntryFailure(name, entry); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func arrayEntryFailure(name string, entry map[string]any) string {
	for actual, raw := range entry {
		if expected := arrayElements[name]; expected != "" && actual != expected {
			return fmt.Sprintf("%s element is %s.", name, actual)
		}
		if fields, ok := raw.(map[string]any); ok {
			return arrayElementsFailure(fields)
		}
	}
	return ""
}

func arrayElementsFailure(fields map[string]any) string {
	var first string
	var ordinal int32
	for name, value := range fields {
		switch value.(type) {
		case map[string]any, []any, []map[string]any:
		default:
			continue
		}
		field, err := definitions.Get().FieldInstanceByName(name)
		if err != nil || (field.Type != "STObject" && field.Type != "STArray") || first != "" && field.Ordinal >= ordinal {
			continue
		}
		if reason := arrayFieldFailure(name, value); reason != "" {
			first, ordinal = reason, field.Ordinal
		}
	}
	return first
}

func ArrayElementsValid(tx Transaction) bool {
	fields, err := CurrentTransactionFields(tx)
	return err == nil && arrayElementsFailure(fields) == ""
}
