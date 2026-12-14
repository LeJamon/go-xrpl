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

var (
	oracleHeader = regexp.MustCompile(`^\w+,\s*(\d+),\s*(\w+),`)
	oracleField  = regexp.MustCompile(`\{\s*sf(\w+)\s*,\s*(Soe\w+)(?:\s*,\s*(Soe\w+))?\s*\}`)
	oracleEntry  = regexp.MustCompile(`\{\s*sf\w+\s*,`)
	oracleStyles = map[string]fieldStyle{"SoeRequired": soeREQUIRED, "SoeOptional": soeOPTIONAL, "SoeDefault": soeDEFAULT}
)

type oracleTemplate struct {
	code   Type
	name   string
	fields []templateField
}

// TestTemplatesMatchOracle pins transaction identity, field order, presence style,
// and MPT support to rippled's formats, including common fields.
func TestTemplatesMatchOracle(t *testing.T) {
	compareTemplateFields(t, "common", commonFields, readOracleSection(t, "src/libxrpl/protocol/TxFormats.cpp", "TxFormats::getCommonFields()", "TxFormats::TxFormats()"))
	wantTemplates := readOracleTemplates(t)
	byCode := make(map[Type]oracleTemplate, len(wantTemplates))
	totalFields, totalMPT := 0, 0
	for _, want := range wantTemplates {
		if previous, exists := byCode[want.code]; exists {
			t.Errorf("oracle repeats transaction code %d (%s and %s)", want.code, previous.name, want.name)
			continue
		}
		byCode[want.code] = want
		if gotName := want.code.String(); gotName != want.name {
			t.Errorf("transaction code %d is %q in Go, oracle %q", want.code, gotName, want.name)
		}
		totalFields += len(want.fields)
		wantMPT := make(map[string]bool)
		for _, field := range want.fields {
			if field.mptSupported {
				wantMPT[field.name] = true
			}
		}
		totalMPT += len(wantMPT)
		got, exists := txTemplates[want.code]
		if !exists {
			t.Errorf("oracle transaction %s (%d) is missing from Go templates", want.name, want.code)
			continue
		}
		compareTemplateFields(t, want.name, got, want.fields)
		if !maps.Equal(txTemplateMPTFields[want.code], wantMPT) {
			t.Errorf("%s MPT-supported fields = %v, oracle %v", want.name, txTemplateMPTFields[want.code], wantMPT)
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
	t.Logf("matched %d transaction templates, %d fields, and %d MPT marks", len(wantTemplates), totalFields, totalMPT)
}

func readOracleTemplates(t *testing.T) []oracleTemplate {
	source := readOracleFile(t, "include/xrpl/protocol/detail/transactions.macro")
	var templates []oracleTemplate
	for _, chunk := range strings.Split(source, "TRANSACTION(") {
		match := oracleHeader.FindStringSubmatch(chunk)
		if match == nil {
			continue
		}
		code, err := strconv.ParseUint(match[1], 10, 16)
		if err != nil {
			t.Fatalf("parse %s transaction code: %v", match[2], err)
		}
		templates = append(templates, oracleTemplate{Type(code), match[2], parseTemplateFields(t, match[2], chunk)})
	}
	if len(templates) == 0 {
		t.Fatal("oracle declares no transaction templates")
	}
	return templates
}

func readOracleSection(t *testing.T, relative, startMarker, endMarker string) []templateField {
	source := readOracleFile(t, relative)
	start := strings.Index(source, startMarker)
	if start < 0 {
		t.Fatalf("could not locate %s in %s", startMarker, relative)
	}
	end := strings.Index(source[start:], endMarker)
	if end < 0 {
		t.Fatalf("could not locate %s in %s", endMarker, relative)
	}
	return parseTemplateFields(t, "common", source[start:start+end])
}

func readOracleFile(t *testing.T, relative string) string {
	data, err := os.ReadFile(rippled.File(t, relative))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func parseTemplateFields(t *testing.T, context, source string) []templateField {
	matches := oracleField.FindAllStringSubmatch(source, -1)
	if entries := len(oracleEntry.FindAllString(source, -1)); entries != len(matches) {
		t.Fatalf("%s: parsed %d of %d field declarations", context, len(matches), entries)
	}
	fields := make([]templateField, 0, len(matches))
	for _, match := range matches {
		style, ok := oracleStyles[match[2]]
		if !ok {
			t.Fatalf("%s: unknown field style %q", context, match[2])
		}
		if match[3] != "" && match[3] != "SoeMptSupported" {
			t.Fatalf("%s: unknown field marker %q", context, match[3])
		}
		fields = append(fields, templateField{name: match[1], style: style, mptSupported: match[3] != ""})
	}
	return fields
}

func compareTemplateFields(t *testing.T, context string, got, want []templateField) {
	if len(got) != len(want) {
		t.Errorf("%s fields = %d, oracle %d", context, len(got), len(want))
	}
	for i := 0; i < len(want) && i < len(got); i++ {
		if got[i] != want[i] {
			t.Errorf("%s field %d = %#v, oracle %#v", context, i, got[i], want[i])
		}
	}
}
