package manifest_test

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/manifest"
)

func TestCappedManifestProbationPromotionAndRelay(t *testing.T) {
	wire, master, signing := buildManifest(t, 1, false, 0xA1, 0xA2)
	m, err := manifest.Deserialize(wire)
	if err != nil {
		t.Fatal(err)
	}
	cache := manifest.NewCache(1)
	if got := cache.ApplyManifest(m, manifest.Capped); got != manifest.AcceptedProbation {
		t.Fatalf("initial disposition: got %s", got)
	}
	if got := cache.Sequence(); got != 0 {
		t.Fatalf("probation changed relay sequence: %d", got)
	}
	if got := cache.RelaySnapshot(); len(got) != 0 {
		t.Fatalf("probation manifest was relayed: %d entries", len(got))
	}
	if tier, ok := cache.UntrustedTier(master); !ok || tier != manifest.Probation {
		t.Fatalf("tier after admission: %v/%v", tier, ok)
	}

	relay := cache.NoteKeyUse(signing)
	if len(relay) == 0 {
		t.Fatal("promotion did not return a relay image")
	}
	if tier, ok := cache.UntrustedTier(master); !ok || tier != manifest.Live {
		t.Fatalf("tier after validation: %v/%v", tier, ok)
	}
	if got := cache.Sequence(); got != 1 {
		t.Fatalf("promotion sequence: %d", got)
	}
	if got := cache.RelaySnapshot(); len(got) != 1 || got[0].MasterKey() != master {
		t.Fatalf("live manifest relay snapshot: %+v", got)
	}
}

func TestCappedManifestRecentValidationAndUpdateThrottle(t *testing.T) {
	wire, master, signing := buildManifest(t, 1, false, 0xA3, 0xA4)
	m, err := manifest.Deserialize(wire)
	if err != nil {
		t.Fatal(err)
	}
	cache := manifest.NewCache(1)
	if cache.NoteKeyUse(signing) != nil {
		t.Fatal("unknown validation unexpectedly produced a relay image")
	}
	if got := cache.ApplyManifest(m, manifest.Capped); got != manifest.Accepted {
		t.Fatalf("recent validation disposition: got %s", got)
	}
	if tier, ok := cache.UntrustedTier(master); !ok || tier != manifest.Live {
		t.Fatalf("recent validation did not admit live: %v/%v", tier, ok)
	}

	rotationWire, _, _ := buildManifest(t, 2, false, 0xA3, 0xA5)
	rotation, err := manifest.Deserialize(rotationWire)
	if err != nil {
		t.Fatal(err)
	}
	if got := cache.ApplyManifest(rotation, manifest.Capped); got != manifest.UntrustedThrottled {
		t.Fatalf("live update disposition: got %s", got)
	}
	if got := cache.NoteKeyUse(signing); got != nil {
		t.Fatal("throttled update released before the minimum interval")
	}
}
