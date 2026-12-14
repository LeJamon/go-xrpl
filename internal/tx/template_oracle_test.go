package tx

import (
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/testutil/rippled"
)

type oracleTemplateField struct {
	name         string
	style        string
	mptSupported bool
}

type oracleTemplate struct {
	code   Type
	name   string
	fields []oracleTemplateField
}

// TestTemplatesMatchOracle pins every transaction template's identity, field
// order, presence style, and MPT support to rippled's format declarations. It
// also checks the common fields, which rippled merges into every transaction.
func TestTemplatesMatchOracle(t *testing.T) {
	wantCommon := readOracleCommonFields(t)
	if len(commonFields) != len(wantCommon) {
		t.Errorf("common fields = %d, oracle %d", len(commonFields), len(wantCommon))
	}
	for i, want := range wantCommon {
		if i >= len(commonFields) {
			break
		}
		got := commonFields[i]
		if got.name != want.name || fieldStyleName(got.style) != want.style || got.mptSupported {
			t.Errorf("common field %d = {%s, %s, mpt=%t}, oracle {%s, %s}",
				i, got.name, fieldStyleName(got.style), got.mptSupported, want.name, want.style)
		}
	}

	wantTemplates := readOracleTemplates(t)
	byCode := make(map[Type]oracleTemplate, len(wantTemplates))
	for _, want := range wantTemplates {
		if previous, exists := byCode[want.code]; exists {
			t.Errorf("oracle repeats transaction code %d (%s and %s)", want.code, previous.name, want.name)
			continue
		}
		byCode[want.code] = want
		if gotName := want.code.String(); gotName != want.name {
			t.Errorf("transaction code %d is %q in Go, oracle %q", want.code, gotName, want.name)
		}

		got, exists := txTemplates[want.code]
		if !exists {
			t.Errorf("oracle transaction %s (%d) is missing from Go templates", want.name, want.code)
			continue
		}
		if len(got) != len(want.fields) {
			t.Errorf("%s fields = %d, oracle %d", want.name, len(got), len(want.fields))
		}
		for i, wantField := range want.fields {
			if i >= len(got) {
				break
			}
			gotField := got[i]
			if gotField.name != wantField.name || fieldStyleName(gotField.style) != wantField.style || gotField.mptSupported != wantField.mptSupported {
				t.Errorf("%s field %d = {%s, %s, mpt=%t}, oracle {%s, %s, mpt=%t}",
					want.name, i, gotField.name, fieldStyleName(gotField.style), gotField.mptSupported,
					wantField.name, wantField.style, wantField.mptSupported)
			}
		}

		wantMPT := make(map[string]bool)
		for _, field := range want.fields {
			if field.mptSupported {
				wantMPT[field.name] = true
			}
		}
		gotMPT := txTemplateMPTFields[want.code]
		if gotMPT == nil {
			gotMPT = map[string]bool{}
		}
		if !maps.Equal(gotMPT, wantMPT) {
			t.Errorf("%s MPT-supported fields = %v, oracle %v", want.name, gotMPT, wantMPT)
		}
	}

	if len(wantTemplates) != len(txTemplates) {
		t.Errorf("oracle declares %d transaction types, templates %d", len(wantTemplates), len(txTemplates))
	}
	for code := range txTemplates {
		if _, exists := byCode[code]; !exists {
			t.Errorf("Go template for transaction code %d is missing from oracle", code)
		}
	}
}

func readOracleTemplates(t *testing.T) []oracleTemplate {
	t.Helper()
	data, err := os.ReadFile(rippled.File(t, "include/xrpl/protocol/detail/transactions.macro"))
	if err != nil {
		t.Fatal(err)
	}
	header := regexp.MustCompile(`^\w+,\s*(\d+),\s*(\w+),`)
	field := regexp.MustCompile(`\{\s*sf(\w+)\s*,\s*(SoeRequired|SoeOptional|SoeDefault)(?:\s*,\s*(SoeMptSupported))?\s*\}`)
	var templates []oracleTemplate
	for _, chunk := range strings.Split(string(data), "TRANSACTION(") {
		match := header.FindStringSubmatch(chunk)
		if match == nil {
			continue
		}
		code, err := strconv.ParseUint(match[1], 10, 16)
		if err != nil {
			t.Fatalf("parse %s transaction code: %v", match[3], err)
		}
		matches := field.FindAllStringSubmatch(chunk, -1)
		fields := make([]oracleTemplateField, 0, len(matches))
		for _, match := range matches {
			fields = append(fields, oracleTemplateField{
				name:         match[1],
				style:        match[2],
				mptSupported: match[3] != "",
			})
		}
		templates = append(templates, oracleTemplate{
			code:   Type(code),
			name:   match[2],
			fields: fields,
		})
	}
	if len(templates) == 0 {
		t.Fatal("oracle declares no transaction templates")
	}
	return templates
}

func readOracleCommonFields(t *testing.T) []oracleTemplateField {
	t.Helper()
	data, err := os.ReadFile(rippled.File(t, "src/libxrpl/protocol/TxFormats.cpp"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(data)
	start := strings.Index(source, "TxFormats::getCommonFields()")
	if start < 0 {
		t.Fatal("could not locate rippled common transaction fields")
	}
	end := strings.Index(source[start:], "TxFormats::TxFormats()")
	if end < 0 {
		t.Fatal("could not locate end of rippled common transaction fields")
	}
	section := source[start : start+end]
	field := regexp.MustCompile(`\{\s*sf(\w+)\s*,\s*(SoeRequired|SoeOptional|SoeDefault)\s*\}`)
	matches := field.FindAllStringSubmatch(section, -1)
	common := make([]oracleTemplateField, 0, len(matches))
	for _, match := range matches {
		common = append(common, oracleTemplateField{name: match[1], style: match[2]})
	}
	if len(common) == 0 {
		t.Fatal("oracle declares no common transaction fields")
	}
	return common
}

func fieldStyleName(style fieldStyle) string {
	switch style {
	case soeREQUIRED:
		return "SoeRequired"
	case soeOPTIONAL:
		return "SoeOptional"
	case soeDEFAULT:
		return "SoeDefault"
	default:
		return "unknown"
	}
}
