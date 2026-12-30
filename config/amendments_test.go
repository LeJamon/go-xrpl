package config

import "testing"

func TestAmendmentsConfig_Validate(t *testing.T) {
	ok := AmendmentsConfig{Upvote: []string{"a", "b"}, Veto: []string{"c"}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("disjoint lists should validate, got %v", err)
	}

	clash := AmendmentsConfig{Upvote: []string{"a", "b"}, Veto: []string{"b"}}
	if err := clash.Validate(); err != nil {
		t.Fatalf("the vote store resolves overlapping preferences: %v", err)
	}
	for _, cfg := range []AmendmentsConfig{{Upvote: []string{""}}, {Veto: []string{"two names"}}} {
		if cfg.Validate() == nil {
			t.Fatalf("accepted malformed preference %+v", cfg)
		}
	}

	empty := AmendmentsConfig{}
	if !empty.IsEmpty() {
		t.Fatal("zero-value AmendmentsConfig should be empty")
	}
	if empty.Validate() != nil {
		t.Fatal("empty config should validate")
	}
}
