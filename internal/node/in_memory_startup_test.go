package node

import (
	"testing"

	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/observability"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestInMemoryStartupReleasesMetricsOnRPCFailure(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		t.Run(map[bool]string{true: "standalone", false: "network"}[standalone], func(t *testing.T) {
			cfg := &config.Config{
				NetworkID:          config.NetworkID{Set: true, Name: "testnet"},
				Resources:          config.ResourcesConfig{MemoryMB: 2048},
				DisabledPublicRPCs: map[string]bool{"unknown_method": true},
			}
			if !standalone {
				cfg.DatabasePath = t.TempDir() // Validator manifests need a directory even with an in-memory node store.
				cfg.Validators.Validators = []string{"n949f75evCHwgyP4fPVgaHqNHxUVN15PsJEZ3B3HnXPcPjcZAoy7"}
			}
			r := newNodeRuntime(t.Context(), cfg, "", standalone, service.StartupConfig{}, xrpllog.Discard(), xrpllog.Discard(), RunOptions{})
			require.ErrorContains(t, r.run(), "unknown RPC methods in disabled_public_rpcs")
			require.Nil(t, r.nodeFamily)
			require.NotNil(t, r.stopTransactionIngressMetrics)
			if standalone {
				require.Nil(t, r.stopLedgerServeMetrics)
			} else {
				require.NotNil(t, r.stopLedgerServeMetrics)
			}

			registry := prometheus.NewPedanticRegistry()
			registry.MustRegister(observability.NewLedgerServeCollector(), observability.NewTransactionIngressCollector())
			families, err := registry.Gather()
			require.NoError(t, err)
			require.Empty(t, families)
		})
	}
}
