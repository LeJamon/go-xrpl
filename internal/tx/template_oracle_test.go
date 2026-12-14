package tx

import (
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/testutil/rippled"
	"github.com/stretchr/testify/require"
)

var (
	oracleHeader = regexp.MustCompile(`^\w+,\s*(\d+),\s*(\w+),`)
	oracleField  = regexp.MustCompile(`\{\s*sf(\w+)\s*,\s*(Soe\w+)(?:\s*,\s*(Soe\w+))?\s*\}`)
	oracleEntry  = regexp.MustCompile(`\{\s*sf\w+\s*,`)
	oracleStyles = map[string]fieldStyle{"SoeRequired": soeREQUIRED, "SoeOptional": soeOPTIONAL, "SoeDefault": soeDEFAULT}
)

func TestTemplatesMatchOracle(t *testing.T) {
	formats := readOracleFile(t, "src/libxrpl/protocol/TxFormats.cpp")
	_, common, ok := strings.Cut(formats, "TxFormats::getCommonFields()")
	require.True(t, ok, "missing common field declarations")
	common, _, ok = strings.Cut(common, "TxFormats::TxFormats()")
	require.True(t, ok, "missing transaction format constructor")
	compareTemplateFields(t, "common", commonFields, parseTemplateFields(t, "common", common))

	source := readOracleFile(t, "include/xrpl/protocol/detail/transactions.macro")
	seen := make(map[Type]string)
	totalFields, totalMPT := 0, 0
	for chunk := range strings.SplitSeq(source, "TRANSACTION(") {
		match := oracleHeader.FindStringSubmatch(chunk)
		if match == nil {
			continue
		}
		value, err := strconv.ParseUint(match[1], 10, 16)
		require.NoError(t, err)
		code, name := Type(value), match[2]
		if previous, exists := seen[code]; exists {
			t.Fatalf("oracle repeats transaction code %d (%s and %s)", code, previous, name)
		}
		seen[code] = name
		require.Equal(t, name, code.String(), "transaction code %d", code)
		got, exists := txTemplates[code]
		require.True(t, exists, "missing template for %s", name)
		want := parseTemplateFields(t, name, chunk)
		compareTemplateFields(t, name, got, want)

		mpt := make(map[string]bool)
		for _, field := range want {
			if field.mptSupported {
				mpt[field.name] = true
			}
		}
		if !maps.Equal(txTemplateMPTFields[code], mpt) {
			t.Errorf("%s MPT-supported fields = %v, oracle %v", name, txTemplateMPTFields[code], mpt)
		}
		totalFields += len(want)
		totalMPT += len(mpt)
	}
	require.NotEmpty(t, seen)
	require.Len(t, txTemplates, len(seen))
	t.Logf("matched %d transaction templates, %d fields, %d common fields and %d MPT marks", len(seen), totalFields, len(commonFields), totalMPT)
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
	for i := range min(len(want), len(got)) {
		if got[i] != want[i] {
			t.Errorf("%s field %d = %#v, oracle %#v", context, i, got[i], want[i])
		}
	}
}
