package entry

import (
	"reflect"
	"testing"
)

func TestLegacyPermissionMember(t *testing.T) {
	raw := []any{map[string]any{"TemplateEntry": map[string]any{"PermissionValue": "Payment", "Sequence": uint32(9)}}}
	if err := validateDecodedSTArray("Permissions", raw); err != nil {
		t.Fatal(err)
	}
	var grant Delegate
	grant.SetPermissions(raw)
	permissions, err := grant.GetPermissions()
	if err != nil || len(permissions) != 1 || permissions[0].PermissionValue != 1 {
		t.Fatalf("read permissions = %v, %v", permissions, err)
	}
	want := []any{map[string]any{"TemplateEntry": map[string]any{"PermissionValue": "Payment", "Sequence": uint32(9)}}}
	if !reflect.DeepEqual(grant.Permissions, want) {
		t.Fatalf("typed access changed Permission fields: %v", grant.Permissions)
	}
	if err := validateDecodedSTArray("SignerEntries", raw); err == nil {
		t.Fatal("accepted a legacy wrapper outside Permissions")
	}
	for _, invalid := range []map[string]any{
		{"TemplateEntry": map[string]any{"Sequence": uint32(9)}},
		{"TemplateEntry": map[string]any{"PermissionValue": true}},
		{"Account": map[string]any{"PermissionValue": "Payment"}},
		{"SignerEntry": map[string]any{"PermissionValue": "Payment"}},
		{"Permission": map[string]any{"PermissionValue": "Payment", "Sequence": uint32(9)}},
	} {
		if err := validateDecodedSTArray("Permissions", []any{invalid}); err == nil {
			t.Errorf("accepted invalid permission: %v", invalid)
		}
	}
}
