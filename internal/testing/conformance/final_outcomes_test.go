package conformance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/testutil/rippled"
)

func TestFinalOutcomeRegressionSnapshots(t *testing.T) {
	cases := map[string]string{
		"batch-inner-loanset-counterparty.json":                "28d88b8f682b8a33c5bbc149dab1cd99a0be394173add8fe97da32a51c6b6991",
		"loan-broker-cover-withdraw-legacy-freeze.json":        "a82527af5a5fc77d337a705930a78a6372bd579992e38150a825721e562b329b",
		"amm-withdraw-reversed-owner-directory-boundary.json":  "8a9da9e30e5b9ddb4b00080b5c9f1039dc6376424d3a62a761790a8c0f1104f5",
		"amm-create-two-iou-directory-boundary.json":           "98f6eff734ca6ba609a1d07de65b273b878f93eff3121f37db591beb5feb0b6f",
		"amm-deposit-freeze-before-auth.json":                  "457076673a27fb86553188eb1fe4af087c7e9753151d0516c2599671b2371b67",
		"amm-withdraw-canonical-asset-precedence.json":         "71f064c8ed18ab94ad108004aa6a3a71401c7b62b6992de37c5c3ad27bdbb78c",
		"permissioned-domain-ticket-prefx.fixture.json":        "2548fb94d0d667c6928877fe5176b3ce824b803315e756769ab4445d70ba7b03",
		"permissioned-domain-ticket-second-prefx.fixture.json": "3d56d726578a6caf91f6e8c88f80a022590e3e5ba354b16f46357e7c923cc394",
	}
	dir := filepath.Join(conformanceRepositoryRoot(), rippled.Pin.FinalOutcomes)
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != len(cases) {
		t.Fatalf("found %d final-outcome fixtures, want %d", len(paths), len(cases))
	}
	for name, digest := range cases {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if sha256Hex(data) != digest {
				t.Fatal("oracle fixture digest mismatch")
			}
			fixture, err := decodeSnapshotFixture(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := runSnapshotFixture(fixture); err != nil {
				t.Fatal(err)
			}
		})
	}
}
