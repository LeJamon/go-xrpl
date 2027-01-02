package service

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/stretchr/testify/require"
)

const slowPublicationLimit = 8

func slowPublicationService(t *testing.T) *Service {
	t.Helper()
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	svc.eventPublisher.publicationLimit = slowPublicationLimit
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	return svc
}

func submitPayments(t *testing.T, svc *Service, count uint32) <-chan error {
	t.Helper()
	blobs := make([][]byte, count)
	for i := range blobs {
		blobs[i], _ = startupPaymentBlob(t, "slow-publication", uint32(i)+1)
	}
	results := make(chan error, count)
	go func() {
		for _, blob := range blobs {
			_, err := svc.SubmitOpenLedgerTxDetailed(blob, false)
			results <- err
		}
	}()
	return results
}

func awaitFullPublicationQueue(t *testing.T, svc *Service) {
	t.Helper()
	require.Eventually(t, func() bool {
		svc.eventPublisher.ledgerEventMu.Lock()
		defer svc.eventPublisher.ledgerEventMu.Unlock()
		return len(svc.eventPublisher.publicationQueue) > slowPublicationLimit/2
	}, progressTimeout, 20*time.Millisecond)
}

func TestSlowProposedSubscriberHoldsSubmissionsBack(t *testing.T) {
	svc := slowPublicationService(t)
	const payments = 3 * slowPublicationLimit
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	defer release()
	published := make(chan struct{}, payments)
	svc.SetSubmittedTxCallback(func(SubmittedTxEvent) {
		<-blocked
		published <- struct{}{}
	})
	results := submitPayments(t, svc, payments)
	awaitFullPublicationQueue(t, svc)
	require.Less(t, len(results), payments)
	release()

	for range payments {
		require.NoError(t, <-results)
	}
	for range payments {
		select {
		case <-published:
		case err := <-svc.Errors():
			t.Fatal(err)
		case <-time.After(progressTimeout):
			t.Fatal("a proposed transaction was not published")
		}
	}
	require.Len(t, svc.OpenLedgerTxs(), payments)
}

func TestFailedPublicationReleasesHeldBackSubmissions(t *testing.T) {
	svc := slowPublicationService(t)
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	defer release()
	svc.SetEventSink(EventSinkFunc(func(*LedgerAcceptedEvent) error {
		<-blocked
		return errors.New("sink failed")
	}))
	svc.SetSubmittedTxCallback(func(SubmittedTxEvent) {})
	svc.eventPublisher.dispatchLedgerEvent(&LedgerAcceptedEvent{})
	const payments = 2 * slowPublicationLimit
	results := submitPayments(t, svc, payments)
	awaitFullPublicationQueue(t, svc)
	release()

	for range payments {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-time.After(progressTimeout):
			t.Fatal("a submission stayed blocked after the publication failure")
		}
	}
	require.ErrorContains(t, <-svc.Errors(), "sink failed")
}

func TestStopReleasesHeldBackSubmissions(t *testing.T) {
	svc := slowPublicationService(t)
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	defer release()
	svc.SetSubmittedTxCallback(func(SubmittedTxEvent) { <-blocked })
	results := submitPayments(t, svc, slowPublicationLimit)
	awaitFullPublicationQueue(t, svc)

	stopped := make(chan struct{})
	go func() {
		svc.Stop()
		close(stopped)
	}()
	var refused bool
	for range slowPublicationLimit {
		select {
		case err := <-results:
			refused = refused || errors.Is(err, errServiceNotRunning)
		case <-time.After(progressTimeout):
			t.Fatal("a submission stayed blocked during the stop")
		}
	}
	require.True(t, refused)
	release()
	<-stopped
}

func TestHeldRetryEndsOnceTheSlowSubscriberDelivers(t *testing.T) {
	svc := slowPublicationService(t)
	held, _ := startupPaymentBlob(t, "slow-publication-held", 1000)
	_, err := svc.SubmitOpenLedgerTxDetailed(held, false)
	require.NoError(t, err)
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	defer release()
	svc.SetSubmittedTxCallback(func(SubmittedTxEvent) { <-blocked })
	const payments = 2 * slowPublicationLimit
	results := submitPayments(t, svc, payments)
	awaitFullPublicationQueue(t, svc)

	retried := make(chan struct{})
	go func() {
		svc.RetryHeldTransactions()
		close(retried)
	}()
	require.Eventually(t, func() bool { return queuedSubmissions(svc) == 1 }, progressTimeout, time.Millisecond)
	release()
	select {
	case <-retried:
	case <-time.After(progressTimeout):
		t.Fatal("the held retry did not end")
	}
	for range payments {
		require.NoError(t, <-results)
	}
	require.Empty(t, svc.Errors())
}

func TestProposedTransactionIsQueuedOnlyWhenWanted(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	published := make(chan [32]byte, 2)
	wanted := false
	svc.SetSubmittedTxCallback(func(event SubmittedTxEvent) { published <- event.TxHash })
	svc.SetSubmittedTxWanted(func() bool { return wanted })

	ignored, _ := startupPaymentBlob(t, "unwanted", 1)
	outcome, err := svc.SubmitOpenLedgerTxDetailed(ignored, false)
	require.NoError(t, err)
	require.Equal(t, openledger.ResultSuccess, outcome.Class)
	wanted = true
	blob, hash := startupPaymentBlob(t, "wanted", 2)
	_, err = svc.SubmitOpenLedgerTxDetailed(blob, false)
	require.NoError(t, err)
	select {
	case got := <-published:
		require.Equal(t, hash, got)
	case <-time.After(progressTimeout):
		t.Fatal("the wanted transaction was not published")
	}
}
