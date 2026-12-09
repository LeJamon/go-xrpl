package definitions

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/testutil/rippled"
	"github.com/stretchr/testify/assert"
)

func TestFinalDefinitionsMatchRippled(t *testing.T) {
	types, err := parseOracleTypes(rippled.File(t, "include/xrpl/protocol/SField.h"))
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 31 {
		t.Fatalf("pinned rippled has %d type definitions, want 31", len(types))
	}

	fieldSpecs, err := parseOracleSFields(rippled.File(t, "include/xrpl/protocol/detail/sfields.macro"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fieldSpecs) != 368 {
		t.Fatalf("pinned rippled has %d active SFields, want 368", len(fieldSpecs))
	}
	expectedFields, err := buildExpectedFields(types, fieldSpecs)
	if err != nil {
		t.Fatal(err)
	}
	if len(expectedFields) != 376 {
		t.Fatalf("expected %d definitions fields, want 376", len(expectedFields))
	}

	transactionTypes, err := parseOracleIDs(rippled.File(t, "include/xrpl/protocol/detail/transactions.macro"), "TRANSACTION(", oracleTxLine)
	if err != nil {
		t.Fatal(err)
	}
	transactionTypes["Invalid"] = -1
	if len(transactionTypes) != 87 {
		t.Fatalf("pinned rippled has %d transaction definitions including Invalid, want 87", len(transactionTypes))
	}

	ledgerEntryTypes, err := parseOracleIDs(rippled.File(t, "include/xrpl/protocol/detail/ledger_entries.macro"), "LEDGER_ENTRY", oracleLELine)
	if err != nil {
		t.Fatal(err)
	}
	ledgerEntryTypes["Invalid"] = -1
	if len(ledgerEntryTypes) != 33 {
		t.Fatalf("pinned rippled has %d ledger-entry definitions including Invalid, want 33", len(ledgerEntryTypes))
	}

	transactionResults, err := parseOracleTransactionResults(rippled.File(t, "include/xrpl/protocol/TER.h"))
	if err != nil {
		t.Fatal(err)
	}
	if len(transactionResults) != 205 {
		t.Fatalf("pinned rippled has %d transaction results, want 205", len(transactionResults))
	}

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
