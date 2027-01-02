package node

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/observability"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestIngressMetricsReadLiveSourcesUntilCleanup(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(observability.NewTransactionIngressCollector())
	read := func() map[string]float64 {
		t.Helper()
		families, err := registry.Gather()
		require.NoError(t, err)
		values := make(map[string]float64)
		for _, f := range families {
			values[f.GetName()] = f.Metric[0].GetCounter().GetValue()
		}
		return values
	}

	ledger := service.IngressMetricsSnapshot{PrivateAttempts: 7}
	snapshot := func() service.IngressMetricsSnapshot { return ledger }
	stopOld := observeTransactionIngress(snapshot, nil)
	t.Cleanup(stopOld)
	require.Equal(t, float64(7), read()["goxrpl_transaction_ingress_private_attempts_total"])

	router := &routerProbe{}
	stop := observeTransactionIngress(snapshot, router)
	t.Cleanup(stop)
	stopOld()
	ledger.PrivateAttempts = 11
	router.frames = 13
	values := read()
	require.Equal(t, float64(11), values["goxrpl_transaction_ingress_private_attempts_total"])
	require.Equal(t, float64(13), values["goxrpl_transaction_ingress_frames_total"])
	stop()
	require.Empty(t, read())
}
