package replaytool

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/shamap"
)

func TestDefaultFees(t *testing.T) {
	f := drops.DefaultFees()
	if f.Base != 10 || f.Reserve != 10_000_000 || f.Increment != 2_000_000 {
		t.Errorf("defaultFees = %+v", f)
	}
}

func TestExtractFeesFromSHAMap_Default(t *testing.T) {
	sm := shamap.New(shamap.TypeState)
	// No FeeSettings entry → defaults.
	f, err := feesFromStateMap(context.Background(), sm, drops.DefaultFees())
	if err != nil {
		t.Fatal(err)
	}
	if f != drops.DefaultFees() {
		t.Errorf("extractFeesFromSHAMap (empty) = %+v want defaults", f)
	}
}

func TestExtractFeesFromSHAMap_Modern(t *testing.T) {
	sm := fullFeeState(t, drops.Fees{Base: 20, Reserve: 7_500_000, Increment: 1_500_000}, true)
	f, err := feesFromStateMap(context.Background(), sm, drops.DefaultFees())
	if err != nil {
		t.Fatal(err)
	}
	if f.Base != 20 || f.Reserve != 7_500_000 || f.Increment != 1_500_000 {
		t.Errorf("extractFeesFromSHAMap (modern) = %+v", f)
	}
}

func TestExtractFeesFromSHAMapAppliesInheritedFields(t *testing.T) {
	sm := partialFeeState(t, [32]byte{}, 0, true)
	inherited := drops.Fees{Base: 31, Reserve: 42, Increment: 53}
	got, err := feesFromStateMap(context.Background(), sm, inherited)
	if err != nil {
		t.Fatal(err)
	}
	want := drops.Fees{Base: 0, Reserve: 42, Increment: 53}
	if got != want {
		t.Fatalf("feesFromStateMap(partial) = %+v, want %+v", got, want)
	}
}

func TestFindingsPath(t *testing.T) {
	// Explicit --findings-out wins verbatim.
	explicit := filepath.Join(t.TempDir(), "custom.jsonl")
	r := &replayRangeRunner{findingsOut: explicit}
	if got := r.findingsPath(); got != explicit {
		t.Errorf("explicit findings path = %q want %q", got, explicit)
	}

	// Otherwise it falls back to <dump-dir>/findings.jsonl, creating the dir.
	dumpDir := filepath.Join(t.TempDir(), "debug")
	r = &replayRangeRunner{dumpDir: dumpDir}
	want := filepath.Join(dumpDir, "findings.jsonl")
	if got := r.findingsPath(); got != want {
		t.Errorf("derived findings path = %q want %q", got, want)
	}
}
