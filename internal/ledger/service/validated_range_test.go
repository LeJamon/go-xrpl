package service

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/stretchr/testify/require"
)

func TestTrimPendingValidatedRangeUsesLargestInteriorSide(t *testing.T) {
	for _, test := range []struct {
		name             string
		pending          []uint32
		wantMin, wantMax uint32
	}{
		{name: "lower interior gap", pending: []uint32{75}, wantMin: 76, wantMax: 100},
		{name: "upper interior gap", pending: []uint32{90}, wantMin: 60, wantMax: 89},
		{name: "multiple interior gaps", pending: []uint32{90, 75}, wantMin: 76, wantMax: 89},
		{name: "ascending interior saves", pending: []uint32{84, 76}, wantMin: 85, wantMax: 100},
		{name: "pending endpoints", pending: []uint32{60, 61, 100}, wantMin: 62, wantMax: 99},
	} {
		t.Run(test.name, func(t *testing.T) {
			min, max := trimPendingValidatedRange(60, 100, test.pending)
			require.Equal(t, test.wantMin, min)
			require.Equal(t, test.wantMax, max)
		})
	}
}

func TestValidatedRangePendingSaveWrap(t *testing.T) {
	const high = 1 << 31
	const last = math.MaxUint32
	for _, tc := range []struct {
		name             string
		first, published uint32
		pending          []uint32
		wantMin, wantMax uint32
	}{
		{"midpoint sum wraps", high, high + 4, []uint32{high + 1}, high, high},
		{"both endpoints pending", 20, 21, []uint32{20, 21}, 0, 0},
		{"terminal endpoint", last, last, []uint32{last}, 0, last - 1},
		{"terminal endpoints", last - 1, last, []uint32{last - 1, last}, 0, last - 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := New(DefaultConfig())
			require.NoError(t, err)
			svc.havePublished = true
			svc.publishedLedgerSeq = tc.published
			seedCompleteLedgers(t, svc, tc.first, tc.published)
			for _, seq := range tc.pending {
				svc.beginValidatedPersistence(seq, [32]byte{byte(seq)})
			}
			info := svc.GetServerInfo()
			require.True(t, info.HaveValidatedRange)
			require.Equal(t, tc.wantMin, info.ValidatedRangeMin)
			require.Equal(t, tc.wantMax, info.ValidatedRangeMax)
		})
	}
}

func TestValidatedLedgerRangeExcludesPendingTipUntilPersistenceCompletes(t *testing.T) {
	svc, err := New(DefaultConfig())
	require.NoError(t, err)

	svc.mu.Lock()
	svc.publishedLedgerSeq = 100
	svc.havePublished = true
	svc.mu.Unlock()
	svc.completeMu.Lock()
	svc.completedLedgers.addRange(60, 100)
	svc.completeMu.Unlock()

	token := svc.beginValidatedPersistence(100, [32]byte{1})
	min, max, ok := svc.AvailableLedgerRange()
	require.True(t, ok)
	require.Equal(t, uint32(60), min)
	require.Equal(t, uint32(100), max)

	info := svc.GetServerInfo()
	require.True(t, info.HaveValidatedRange)
	require.Equal(t, uint32(60), info.ValidatedRangeMin)
	require.Equal(t, uint32(99), info.ValidatedRangeMax)

	svc.recordValidatedPersistence(100, token, true)
	min, max, ok = svc.AvailableLedgerRange()
	require.True(t, ok)
	require.Equal(t, uint32(60), min)
	require.Equal(t, uint32(100), max)
	info = svc.GetServerInfo()
	require.True(t, info.HaveValidatedRange)
	require.Equal(t, uint32(60), info.ValidatedRangeMin)
	require.Equal(t, uint32(100), info.ValidatedRangeMax)
}

func TestPublishedRangeAfterFailedSave(t *testing.T) {
	const published = 513
	for _, tc := range []struct {
		name        string
		previous    uint32
		wantMin     uint32
		wantHistory string
	}{
		{"empty", 0, published, "empty"},
		{"gap", 511, published, "511"},
		{"contiguous", 512, 512, "512"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := New(DefaultConfig())
			require.NoError(t, err)
			svc.havePublished = true
			svc.publishedLedgerSeq = published
			if tc.previous != 0 {
				seedCompleteLedgers(t, svc, tc.previous, tc.previous)
			}
			token := svc.beginValidatedPersistence(published, [32]byte{1})
			if tc.previous != published-1 {
				info := svc.GetServerInfo()
				require.True(t, info.HaveValidatedRange)
				require.Zero(t, info.ValidatedRangeMin)
				require.Zero(t, info.ValidatedRangeMax)
			}
			svc.recordValidatedPersistence(published, token, false)
			first, last, ok := svc.AvailableLedgerRange()
			require.True(t, ok)
			require.Equal(t, tc.wantMin, first)
			require.EqualValues(t, published, last)
			info := svc.GetServerInfo()
			require.Equal(t, tc.wantHistory, info.CompleteLedgers)
			require.True(t, info.HaveValidatedRange)
			require.Equal(t, first, info.ValidatedRangeMin)
			require.Equal(t, last, info.ValidatedRangeMax)
		})
	}
}

func TestValidatedLedgerRangeTracksSetValidatedLedgerPersistence(t *testing.T) {
	base := newTestNodeStore(t, 100)
	t.Cleanup(func() { require.NoError(t, base.Close()) })
	db := &gatedTipDatabase{
		Database: base,
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	db.blockSeq.Store(^uint32(0))
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(db.release) }) }
	defer unblock()

	cfg := DefaultConfig()
	cfg.NodeStore = db
	cfg.SHAMapFamily = backend.New(db)
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	svc.FlushPersists()

	parent := svc.GetClosedLedger()
	db.blockSeq.Store(parent.Sequence() + 1)
	blob, txID := startupPaymentBlob(t, "ctid-pending-save", 1)
	_, err = svc.AcceptConsensusResult(
		t.Context(),
		parent,
		[][]byte{blob},
		nil,
		parent.CloseTime().Add(time.Second),
		true,
	)
	require.NoError(t, err)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	require.Equal(t, db.blockSeq.Load(), closed.Sequence())

	svc.SetValidatedLedger(closed.Sequence(), closed.Hash())
	select {
	case <-db.entered:
	case <-time.After(progressTimeout):
		t.Fatal("validated persistence did not reach the tip store")
	}

	got, err := svc.GetLedgerBySequence(closed.Sequence())
	require.NoError(t, err)
	require.Equal(t, closed.Hash(), got.Hash())
	require.True(t, got.IsValidated())
	data, found, err := got.GetTransaction(txID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, data)
	require.Eventually(t, func() bool {
		info := svc.GetServerInfo()
		return info.HavePublished && info.PublishedLedgerSeq == closed.Sequence()
	}, progressTimeout, time.Millisecond)
	info := svc.GetServerInfo()
	require.True(t, info.HaveValidatedRange)
	availableMin, availableMax, ok := svc.AvailableLedgerRange()
	require.True(t, ok)
	require.Equal(t, closed.Sequence()-1, availableMin)
	require.Equal(t, closed.Sequence(), availableMax)
	require.Equal(t, closed.Sequence()-1, info.ValidatedRangeMin)
	require.Equal(t, closed.Sequence()-1, info.ValidatedRangeMax)

	unblock()
	require.Eventually(t, func() bool {
		return svc.GetServerInfo().ValidatedRangeMax == closed.Sequence()
	}, progressTimeout, time.Millisecond)
}
