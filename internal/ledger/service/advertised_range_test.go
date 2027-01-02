package service

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/stretchr/testify/require"
)

func newRangeTestService(t *testing.T, lo, hi, published, closed, fetchDepth uint32) *Service {
	t.Helper()
	cfg := DefaultConfig()
	cfg.FetchDepth = fetchDepth
	svc, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc.completedLedgers.addRange(lo, hi)
	svc.publishedLedgerSeq = published
	svc.havePublished = published != 0
	svc.closedLedger = makeStubLedger(t, closed, [32]byte{0xA5}, [32]byte{})
	return svc
}

func requireAdvertisableRange(t *testing.T, svc *Service, wantFirst, wantLast uint32, wantOK bool) {
	t.Helper()
	first, last, ok := svc.AdvertisableLedgerRange()
	if first != wantFirst || last != wantLast || ok != wantOK {
		t.Fatalf("AdvertisableLedgerRange = (%d, %d, %v), want (%d, %d, %v)",
			first, last, ok, wantFirst, wantLast, wantOK)
	}
}

func TestAdvertisableLedgerRange_NoPublished(t *testing.T) {
	svc := newRangeTestService(t, 10, 100, 0, 100, 0)
	requireAdvertisableRange(t, svc, 0, 0, false)
}

func TestAdvertisableLedgerRange_EndsAtPublishedTip(t *testing.T) {
	svc := newRangeTestService(t, 10, 100, 80, 100, 0)
	requireAdvertisableRange(t, svc, 10, 80, true)
}

func TestAdvertisableLedgerRange_UsesContiguousSuffix(t *testing.T) {
	svc := newRangeTestService(t, 10, 100, 100, 100, 0)
	svc.completedLedgers.remove(60)
	requireAdvertisableRange(t, svc, 61, 100, true)
}

func TestAdvertisableLedgerRange_CoversLedgersEvictedFromMemory(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fetchDepth uint32
		wantFirst  uint32
	}{
		{name: "full depth", wantFirst: 2},
		{name: "fetch depth", fetchDepth: 7, wantFirst: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestNodeStore(t, 1000)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			svc, err := New(Config{
				Standalone:      true,
				GenesisConfig:   genesis.DefaultConfig(),
				NodeStore:       db,
				SHAMapFamily:    backend.New(db),
				RelationalDB:    newTestRepositories(t, t.Context()),
				LedgerCacheSize: 4,
				FetchDepth:      tc.fetchDepth,
			})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			for svc.GetValidatedLedgerIndex() < 12 {
				_, err := svc.AcceptLedger(t.Context())
				require.NoError(t, err)
				svc.FlushPersists()
			}
			require.Eventually(t, func() bool {
				_, published, ok := svc.AvailableLedgerRange()
				return ok && published == 12
			}, progressTimeout, time.Millisecond)
			require.Nil(t, svc.historyComponent.ledgerBySequence(tc.wantFirst))
			served, err := svc.GetLedgerBySequence(tc.wantFirst)
			require.NoError(t, err)
			require.Equal(t, tc.wantFirst, served.Sequence())
			requireAdvertisableRange(t, svc, tc.wantFirst, 12, true)
		})
	}
}

func TestAdvertisableLedgerRange_ClampsToConfiguredAndOnlineFloors(t *testing.T) {
	svc := newRangeTestService(t, 10, 100, 90, 100, 30)
	requireAdvertisableRange(t, svc, 70, 90, true)

	svc.SetMinimumOnlineFunc(func() uint32 { return 60 })
	requireAdvertisableRange(t, svc, 70, 90, true)

	svc.SetMinimumOnlineFunc(func() uint32 { return 80 })
	requireAdvertisableRange(t, svc, 80, 90, true)
}

func TestAdvertisableLedgerRange_FloorAboveTip(t *testing.T) {
	svc := newRangeTestService(t, 10, 100, 100, 100, 0)
	svc.SetMinimumOnlineFunc(func() uint32 { return 200 })
	requireAdvertisableRange(t, svc, 0, 0, false)
}

func TestAdvertisableLedgerRange_MinimumOnlineCallbackRunsUnlocked(t *testing.T) {
	svc := newRangeTestService(t, 10, 100, 100, 100, 0)
	svc.SetMinimumOnlineFunc(func() uint32 {
		done := make(chan struct{})
		go func() {
			svc.SetMinimumOnlineFunc(nil)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(progressTimeout):
			t.Fatal("minimum-online callback ran while Service.mu was held")
		}
		return 0
	})
	requireAdvertisableRange(t, svc, 10, 100, true)
}
