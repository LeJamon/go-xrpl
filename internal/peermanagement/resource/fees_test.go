package resource

import "testing"

func TestFeePathFindClampsSourceAssetCost(t *testing.T) {
	for _, test := range []struct {
		name  string
		count int
		want  int
	}{
		{name: "zero", count: 0, want: 50},
		{name: "one", count: 1, want: 50},
		{name: "four", count: 4, want: 50},
		{name: "five", count: 5, want: 59},
		{name: "nineteen", count: 19, want: 395},
		{name: "twenty", count: 20, want: 400},
		{name: "negative", count: -1, want: 50},
	} {
		t.Run(test.name, func(t *testing.T) {
			fee := FeePathFind(test.count)
			if fee.Cost() != test.want {
				t.Fatalf("cost = %d, want %d", fee.Cost(), test.want)
			}
			if fee.String() == "" {
				t.Fatal("path update fee has no label")
			}
		})
	}
}
