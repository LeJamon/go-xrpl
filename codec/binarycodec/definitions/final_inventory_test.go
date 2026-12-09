package definitions

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/testutil/rippled"
	"github.com/stretchr/testify/assert"
)

func TestFinalDefinitionsMatchRippled(t *testing.T) {
	sfieldHeader := rippled.File(t, "include/xrpl/protocol/SField.h")
	types, err := parseOracleTypes(sfieldHeader)
	if err != nil {
		t.Fatal(err)
	}
	// "Done" has no STYPE line.
	requireOracleCount(t, "type definitions", len(types)-1, sfieldHeader, `^STYPE\(`)

	sfieldMacro := rippled.File(t, "include/xrpl/protocol/detail/sfields.macro")
	fieldSpecs, err := parseOracleSFields(sfieldMacro)
	if err != nil {
		t.Fatal(err)
	}
	requireOracleCount(t, "SFields", len(fieldSpecs), sfieldMacro, `^(TYPED|UNTYPED|ARRAY)_SFIELD\(`)
	expectedFields, err := buildExpectedFields(types, fieldSpecs)
	if err != nil {
		t.Fatal(err)
	}

	transactionMacro := rippled.File(t, "include/xrpl/protocol/detail/transactions.macro")
	transactionTypes, err := parseOracleIDs(transactionMacro, "TRANSACTION(", oracleTxLine)
	if err != nil {
		t.Fatal(err)
	}
	requireOracleCount(t, "transaction definitions", len(transactionTypes), transactionMacro, `^TRANSACTION\(`)
	transactionTypes["Invalid"] = -1

	ledgerEntryMacro := rippled.File(t, "include/xrpl/protocol/detail/ledger_entries.macro")
	ledgerEntryTypes, err := parseOracleIDs(ledgerEntryMacro, "LEDGER_ENTRY", oracleLELine)
	if err != nil {
		t.Fatal(err)
	}
	requireOracleCount(t, "ledger-entry definitions", len(ledgerEntryTypes), ledgerEntryMacro, `^LEDGER_ENTRY(_DUPLICATE)?\(`)
	ledgerEntryTypes["Invalid"] = -1

	terHeader := rippled.File(t, "include/xrpl/protocol/TER.h")
	transactionResults, err := parseOracleTransactionResults(terHeader)
	if err != nil {
		t.Fatal(err)
	}
	requireOracleCount(t, "transaction results", len(transactionResults), terHeader, `^te[lmfrsc][A-Z]`)

	defs := Get()
	t.Run("FIELDS", func(t *testing.T) {
		compareFields(t, defs.Fields(), expectedFields)
	})
	t.Run("TYPES", func(t *testing.T) {
		compareIntMaps(t, "TYPES", defs.Types(), types)
	})
	t.Run("TRANSACTION_TYPES", func(t *testing.T) {
		compareIntMaps(t, "TRANSACTION_TYPES", defs.TransactionTypes(), transactionTypes)
	})
	t.Run("LEDGER_ENTRY_TYPES", func(t *testing.T) {
		compareIntMaps(t, "LEDGER_ENTRY_TYPES", defs.ledgerEntryTypes, ledgerEntryTypes)
	})
	t.Run("TRANSACTION_RESULTS", func(t *testing.T) {
		compareIntMaps(t, "TRANSACTION_RESULTS", defs.TransactionResults(), transactionResults)
	})
}

// requireOracleCount cross-checks a structured parser against a plain count of
// the oracle lines that start a definition, so a parser that merges or skips
// definitions fails here rather than shrinking both sides of the comparison.
func requireOracleCount(t *testing.T, what string, parsed int, path, definition string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	start := regexp.MustCompile(definition)
	lines := 0
	for _, line := range strings.Split(string(data), "\n") {
		if comment := strings.Index(line, "//"); comment >= 0 {
			line = line[:comment]
		}
		if start.MatchString(strings.TrimSpace(line)) {
			lines++
		}
	}
	if parsed != lines {
		t.Fatalf("parsed %d %s from %s, which has %d definition lines", parsed, what, path, lines)
	}
}

func compareFields(t *testing.T, got map[string]*FieldInstance, want map[string]expectedField) {
	t.Helper()
	actual := make(map[string]expectedField, len(got))
	for name, field := range got {
		if field == nil || field.FieldInfo == nil || field.FieldHeader == nil {
			t.Errorf("field %q is missing decoded metadata", name)
			continue
		}
		assert.Equal(t, name, field.FieldName)
		actual[name] = expectedField{info: *field.FieldInfo, header: *field.FieldHeader, ordinal: field.Ordinal}
	}
	assert.Equal(t, want, actual, "FIELDS")
}

func compareIntMaps(t *testing.T, label string, got, want map[string]int32) {
	t.Helper()
	assert.Equal(t, want, got, label)
}
