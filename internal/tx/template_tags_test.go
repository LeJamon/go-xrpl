package tx_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/stretchr/testify/require"
)

func TestTransactionTemplateTagsMatchFormats(t *testing.T) {
	all.RegisterAll()
	formats := tx.FormatTemplates()
	common := tx.FormatCommonFields()
	// LoanSet promotes its signature from Common. PaymentChannelCreate
	// declares a second SourceTag over the common one.
	commonNames := make([]string, 1, len(common)+1)
	commonNames[0] = "CounterpartySignature"
	for _, field := range common {
		commonNames = append(commonNames, field.Name)
		if field.Name == "SourceTag" {
			formats["PaymentChannelCreate"] = append(formats["PaymentChannelCreate"], field)
		}
	}
	var names []string
	typ := reflect.TypeFor[tx.Common]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.IsExported() && name != "-" {
			names = append(names, name)
		}
	}
	require.ElementsMatch(t, commonNames, names)

	// These fields use custom presence checks or non-pointer values.
	omitEmpty := map[string]bool{
		"TrustSet.LimitAmount":                      false,
		"PermissionedDomainSet.AcceptedCredentials": true,
		"DelegateSet.Authorize":                     true,
		"DelegateSet.Permissions":                   true,
		"EnableAmendment.Amendment":                 true,
		"EnableAmendment.LedgerSequence":            true,
		"UNLModify.UNLModifyDisabling":              true,
		"UNLModify.LedgerSequence":                  true,
		"UNLModify.UNLModifyValidator":              true,
	}
	for _, code := range tx.SupportedTypes() {
		name := code.String()
		t.Run(name, func(t *testing.T) {
			require.Contains(t, formats, name)
			want := make(map[string]bool)
			for _, field := range formats[name] {
				omit := field.Style != 0
				key := name + "." + field.Name
				if override, ok := omitEmpty[key]; ok {
					require.NotEqual(t, override, omit, "redundant omitempty exception for %s", key)
					omit = override
					delete(omitEmpty, key)
				}
				require.NotContains(t, want, field.Name)
				want[field.Name] = omit
			}
			if code == tx.TypeLoanSet {
				require.Contains(t, want, "CounterpartySignature")
				delete(want, "CounterpartySignature")
			}
			instance, err := tx.NewFromType(code)
			require.NoError(t, err)
			checkTemplateTags(t, reflect.Indirect(reflect.ValueOf(instance)).Type(), want)
		})
	}
	require.Empty(t, omitEmpty, "unused omitempty exceptions")
}

func checkTemplateTags(t *testing.T, typ reflect.Type, want map[string]bool) {
	for i := range typ.NumField() {
		field := typ.Field(i)
		if field.Anonymous || !field.IsExported() {
			continue
		}
		jsonName, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		parts := strings.Split(field.Tag.Get("xrpl"), ",")
		name, options := parts[0], parts[1:]
		require.Equal(t, jsonName, name, "%s JSON and xrpl names differ", field.Name)
		if name == "-" {
			require.Empty(t, options, "%s", field.Name)
			continue
		}
		omit, ok := want[name]
		require.True(t, ok, "unexpected or repeated tag %q on %s", name, field.Name)
		delete(want, name)

		var expected []string
		fieldType := field.Type
		for fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}
		switch fieldType {
		case reflect.TypeFor[tx.Amount]():
			expected = append(expected, "amount")
		case reflect.TypeFor[tx.Asset]():
			expected = append(expected, "asset")
		}
		if omit {
			expected = append(expected, "omitempty")
		}
		require.ElementsMatch(t, expected, options, "%s tag options", name)
	}
	require.Empty(t, want, "template fields with no matching xrpl tag")
}
