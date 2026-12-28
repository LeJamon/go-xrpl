package service

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func queuedSubmissions(svc *Service) int {
	svc.detachedIngress.mu.Lock()
	defer svc.detachedIngress.mu.Unlock()
	return len(svc.detachedIngress.waiters)
}

func TestSubmissionBurstIsQueuedAndApplied(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	const burst = 30
	release, err := svc.detachedIngress.acquire()
	require.NoError(t, err)
	defer release()
	results := make(chan error, burst)
	for sequence := uint32(1); sequence <= burst; sequence++ {
		blob, _ := startupPaymentBlob(t, "submission-burst", sequence)
		transaction, err := tx.ParseFromBinary(blob)
		require.NoError(t, err)
		go func() {
			_, err := svc.SubmitTransaction(transaction, blob, false)
			results <- err
		}()
	}
	require.Eventually(t, func() bool {
		return queuedSubmissions(svc)+len(results) == burst
	}, progressTimeout, time.Millisecond)
	release()
	for range burst {
		require.NoError(t, <-results)
	}
	require.Len(t, svc.OpenLedgerTxs(), burst)
}

func TestHeldRetryGoesAheadOfQueuedSubmissions(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	held, _ := startupPaymentBlob(t, "held-first", 2)
	outcome, err := svc.SubmitOpenLedgerTxDetailed(held, false)
	require.NoError(t, err)
	require.False(t, outcome.Applied)

	release, err := svc.detachedIngress.acquire()
	require.NoError(t, err)
	defer release()
	submitted := make(chan func(), 1)
	go func() {
		releaseQueued, _ := svc.detachedIngress.acquire()
		submitted <- releaseQueued
	}()
	require.Eventually(t, func() bool { return queuedSubmissions(svc) == 1 }, progressTimeout, time.Millisecond)

	retried := make(chan struct{})
	go func() {
		svc.RetryHeldTransactions()
		close(retried)
	}()
	require.Eventually(t, func() bool { return queuedSubmissions(svc) == 2 }, progressTimeout, time.Millisecond)
	release()
	releaseQueued := <-submitted
	defer releaseQueued()
	select {
	case <-retried:
	case <-time.After(progressTimeout):
		t.Fatal("the held retry waited behind a queued submission")
	}
}
