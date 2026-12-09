package schema

import "slices"

// FormatField is one entry in a ledger-entry SOTemplate for the
// server_definitions LEDGER_ENTRY_FORMATS section. Style is the rippled
// SOEStyle int (0=required, 1=optional, 2=default).
type FormatField struct {
	Name  string
	Style int
}

var commonFormatFields = []FormatField{
	{"LedgerIndex", 1},
	{"LedgerEntryType", 0},
	{"Flags", 0},
	{"Sponsor", 1},
}

// CommonFields returns the fields shared by all ledger-entry formats.
func CommonFields() []FormatField {
	return append([]FormatField(nil), commonFormatFields...)
}

var canonicalFormats = formatsFromSpecs(Specs)

func formatsFromSpecs(specs []Entry) map[string][]FormatField {
	out := make(map[string][]FormatField, len(specs))
	for _, entry := range specs {
		fields := make([]FormatField, 0, len(entry.Fields))
		for _, field := range entry.Fields {
			if field.Name == "Flags" || field.DecodeOnly {
				continue
			}
			fields = append(fields, FormatField{Name: field.Name, Style: int(field.Style) - 1})
		}
		out[entry.Name] = fields
	}
	return out
}

// Formats returns a copy of the entry-specific fields in ledger_entries.macro order.
func Formats() map[string][]FormatField {
	out := make(map[string][]FormatField, len(canonicalFormats))
	for name, fields := range canonicalFormats {
		out[name] = slices.Clone(fields)
	}
	return out
}
