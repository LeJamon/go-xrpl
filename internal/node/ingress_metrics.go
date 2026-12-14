package node

import (
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/observability"
)

func observeTransactionIngress(ledger func() service.IngressMetricsSnapshot, router routerStatus) func() {
	return observability.SetTransactionIngressMetrics(func() observability.TransactionIngressMetricsSnapshot {
		work := ledger()
		result := observability.TransactionIngressMetricsSnapshot{
			PrivateAttempts:        work.PrivateAttempts,
			PrivateAttemptDuration: work.PrivateAttemptDuration,
			StaleRetries:           work.StaleRetries,
			StaleRetryDuration:     work.StaleRetryDuration,
			Reparses:               work.Reparses,
			ReparseDuration:        work.ReparseDuration,
		}
		if router != nil {
			s := router.TransactionIngressMetrics()
			result.Frames = s.Frames
			result.ParseWork = s.ParseWork
			result.ParseErrors = s.ParseErrors
			result.InputHits = s.InputHits
			result.InputMisses = s.InputMisses
			result.InputBypass = s.InputBypass
			result.Deduped = s.Deduped
			result.ParseWorkUs = s.ParseWorkUs
			result.QueueLatencyUs = s.QueueLatencyUs
			result.QueueLatencySamples = s.QueueLatencySamples
			result.MemoEvictions = s.MemoEvictions
			result.MemoEntries = s.MemoEntries
			result.MemoPayloadBytes = s.MemoPayloadBytes
		}
		return result
	})
}
