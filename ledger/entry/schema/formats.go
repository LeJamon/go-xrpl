package schema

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

// Formats maps each ledger-entry type name to its unique fields (common fields
// excluded) in ledger_entries.macro order, derived from Specs.
func Formats() map[string][]FormatField {
	out := make(map[string][]FormatField, len(Specs))
	for _, entry := range Specs {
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
