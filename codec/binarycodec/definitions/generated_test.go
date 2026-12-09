package definitions

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/testutil/rippled"
)

var updateDefinitions = flag.Bool("update", false, "regenerate definitions.json from the pinned rippled oracle")

// TestDefinitionsJSONGenerated requires definitions.json to be exactly what
// the pinned oracle's protocol sources generate. With -update it rewrites the
// file instead.
func TestDefinitionsJSONGenerated(t *testing.T) {
	if err := syncDefinitionsJSON("definitions.json", oracleDefinitions(t), *updateDefinitions); err != nil {
		t.Fatal(err)
	}
}

func TestRegenerateDefinitionsJSON(t *testing.T) {
	oracle := oracleDefinitionSet{types: map[string]int32{"First": 1, "Second": 2, "Third": 3}}
	for _, tc := range []struct {
		name     string
		previous string
		order    []string
	}{
		{"missing", "", []string{"First", "Second", "Third"}},
		{"truncated", `{"TYPES":`, []string{"First", "Second", "Third"}},
		{"upgrade", `{"TYPES":{"Third":99,"Removed":0,"First":1}}`, []string{"Third", "First", "Second"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "definitions.json")
			if tc.previous != "" {
				if err := os.WriteFile(path, []byte(tc.previous), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := syncDefinitionsJSON(path, oracle, false); err == nil {
				t.Fatal("expected drift before regeneration")
			}
			if err := syncDefinitionsJSON(path, oracle, true); err != nil {
				t.Fatal(err)
			}
			if err := syncDefinitionsJSON(path, oracle, false); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			order, err := parseLayout(data)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(order.entries["TYPES"], tc.order) {
				t.Errorf("type order = %v, want %v", order.entries["TYPES"], tc.order)
			}
			var doc struct {
				Types map[string]int32 `json:"TYPES"`
			}
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(doc.Types, oracle.types) {
				t.Errorf("TYPES = %v, want %v", doc.Types, oracle.types)
			}
		})
	}
}

func syncDefinitionsJSON(path string, oracle oracleDefinitionSet, update bool) error {
	previous, err := os.ReadFile(path)
	if err != nil && !(update && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	prev, err := parseLayout(previous)
	if err != nil && !update {
		return fmt.Errorf("%s: %w; regenerate with `go generate ./codec/binarycodec/definitions`", path, err)
	}
	generated, err := generateDefinitionsJSON(oracle, prev)
	if err != nil {
		return err
	}
	if bytes.Equal(previous, generated) {
		return nil
	}
	if update {
		return replaceDefinitionsJSON(path, generated)
	}
	committed, want := strings.Split(string(previous), "\n"), strings.Split(string(generated), "\n")
	for i := range max(len(committed), len(want)) {
		if lineAt(committed, i) != lineAt(want, i) {
			return fmt.Errorf("definitions.json differs from pinned rippled %s at line %d: committed %q, generated %q; regenerate with `go generate ./codec/binarycodec/definitions`",
				rippled.Pin.Tag, i+1, lineAt(committed, i), lineAt(want, i))
		}
	}
	return nil
}

func replaceDefinitionsJSON(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".definitions-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Chmod(0o644); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func lineAt(lines []string, i int) string {
	if i < len(lines) {
		return lines[i]
	}
	return "<EOF>"
}

type oracleDefinitionSet struct {
	fields             map[string]expectedField
	types              map[string]int32
	ledgerEntryTypes   map[string]int32
	transactionTypes   map[string]int32
	transactionResults map[string]int32
}

func oracleDefinitions(t *testing.T) oracleDefinitionSet {
	t.Helper()
	types, err := parseOracleTypes(rippled.File(t, "include/xrpl/protocol/SField.h"))
	if err != nil {
		t.Fatal(err)
	}
	specs, err := parseOracleSFields(rippled.File(t, "include/xrpl/protocol/detail/sfields.macro"))
	if err != nil {
		t.Fatal(err)
	}
	fields, err := buildExpectedFields(types, specs)
	if err != nil {
		t.Fatal(err)
	}
	transactionTypes, err := parseOracleIDs(rippled.File(t, "include/xrpl/protocol/detail/transactions.macro"), "TRANSACTION(", oracleTxLine)
	if err != nil {
		t.Fatal(err)
	}
	transactionTypes["Invalid"] = -1
	ledgerEntryTypes, err := parseOracleIDs(rippled.File(t, "include/xrpl/protocol/detail/ledger_entries.macro"), "LEDGER_ENTRY", oracleLELine)
	if err != nil {
		t.Fatal(err)
	}
	ledgerEntryTypes["Invalid"] = -1
	transactionResults, err := parseOracleTransactionResults(rippled.File(t, "include/xrpl/protocol/TER.h"))
	if err != nil {
		t.Fatal(err)
	}
	return oracleDefinitionSet{
		fields:             fields,
		types:              types,
		ledgerEntryTypes:   ledgerEntryTypes,
		transactionTypes:   transactionTypes,
		transactionResults: transactionResults,
	}
}

// generateDefinitionsJSON renders the oracle definitions. Order carries no
// meaning, so every entry and field key keeps its position in the previous
// document to keep upgrade diffs minimal; new ones follow in code order.
func generateDefinitionsJSON(oracle oracleDefinitionSet, prev layout) ([]byte, error) {
	byOrdinal := func(a, b string) int { return cmp.Compare(oracle.fields[a].ordinal, oracle.fields[b].ordinal) }
	fieldNames := stableOrder(prev.entries["FIELDS"], oracle.fields, byOrdinal)
	fields := make([][2]any, 0, len(fieldNames))
	for _, name := range fieldNames {
		info := oracle.fields[name].info
		values := map[string]any{
			"isSerialized":   info.IsSerialized,
			"isSigningField": info.IsSigningField,
			"isVLEncoded":    info.IsVLEncoded,
			"nth":            info.Nth,
			"type":           info.Type,
		}
		fields = append(fields, [2]any{name, orderedObject[any]{values, stableOrder(prev.fieldKeys[name], values, strings.Compare)}})
	}

	codes := func(section string, entries map[string]int32) orderedObject[int32] {
		byCode := func(a, b string) int { return cmp.Compare(entries[a], entries[b]) }
		return orderedObject[int32]{entries, stableOrder(prev.entries[section], entries, byCode)}
	}
	out, err := json.MarshalIndent(struct {
		Fields             [][2]any             `json:"FIELDS"`
		LedgerEntryTypes   orderedObject[int32] `json:"LEDGER_ENTRY_TYPES"`
		TransactionResults orderedObject[int32] `json:"TRANSACTION_RESULTS"`
		TransactionTypes   orderedObject[int32] `json:"TRANSACTION_TYPES"`
		Types              orderedObject[int32] `json:"TYPES"`
	}{
		fields,
		codes("LEDGER_ENTRY_TYPES", oracle.ledgerEntryTypes),
		codes("TRANSACTION_RESULTS", oracle.transactionResults),
		codes("TRANSACTION_TYPES", oracle.transactionTypes),
		codes("TYPES", oracle.types),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// stableOrder lists the keys of values: those in previous keep that order,
// the rest follow sorted by compare, then name.
func stableOrder[V any](previous []string, values map[string]V, compare func(a, b string) int) []string {
	keys := make([]string, 0, len(values))
	kept := make(map[string]bool, len(previous))
	for _, key := range previous {
		if _, ok := values[key]; ok && !kept[key] {
			keys = append(keys, key)
			kept[key] = true
		}
	}
	added := slices.DeleteFunc(slices.Collect(maps.Keys(values)), func(key string) bool { return kept[key] })
	slices.SortFunc(added, func(a, b string) int { return cmp.Or(compare(a, b), strings.Compare(a, b)) })
	return append(keys, added...)
}

type layout struct {
	entries   map[string][]string // section -> entry names
	fieldKeys map[string][]string // field name -> info keys
}

// parseLayout records the order of every entry and field key in a
// definitions document.
func parseLayout(doc []byte) (layout, error) {
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(doc, &sections); err != nil {
		return layout{}, err
	}
	out := layout{entries: make(map[string][]string, len(sections)), fieldKeys: make(map[string][]string)}
	for section, body := range sections {
		if section != "FIELDS" {
			keys, err := objectKeys(body)
			if err != nil {
				return layout{}, fmt.Errorf("%s: %w", section, err)
			}
			out.entries[section] = keys
			continue
		}
		var pairs [][2]json.RawMessage
		if err := json.Unmarshal(body, &pairs); err != nil {
			return layout{}, fmt.Errorf("FIELDS: %w", err)
		}
		for _, pair := range pairs {
			var name string
			if err := json.Unmarshal(pair[0], &name); err != nil {
				return layout{}, fmt.Errorf("FIELDS: %w", err)
			}
			keys, err := objectKeys(pair[1])
			if err != nil {
				return layout{}, fmt.Errorf("FIELDS %s: %w", name, err)
			}
			out.entries[section] = append(out.entries[section], name)
			out.fieldKeys[name] = keys
		}
	}
	return out, nil
}

func objectKeys(object json.RawMessage) ([]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(object))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("want object, got %v (%v)", token, err)
	}
	var keys []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		keys = append(keys, key.(string))
	}
	return keys, nil
}

type orderedObject[V any] struct {
	values map[string]V
	keys   []string
}

func (o orderedObject[V]) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, key := range o.keys {
		if i > 0 {
			out.WriteByte(',')
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(o.values[key])
		if err != nil {
			return nil, err
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(value)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}
