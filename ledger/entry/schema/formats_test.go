package schema

import (
	"slices"
	"testing"
)

func TestFormatsIndependentOfCallerChanges(t *testing.T) {
	spec := Specs[0]
	want := slices.Clone(Formats()[spec.Name])
	saved := spec.Fields[0]
	t.Cleanup(func() { spec.Fields[0] = saved })
	spec.Fields[0].Name = "ChangedField"

	formats := Formats()
	if got := formats[spec.Name]; !slices.Equal(got, want) {
		t.Fatalf("editing Specs changed the format for %s", spec.Name)
	}
	formats[spec.Name][0] = FormatField{}
	delete(formats, spec.Name)
	if got := Formats()[spec.Name]; !slices.Equal(got, want) {
		t.Fatalf("editing a returned format changed the canonical format for %s", spec.Name)
	}
}
