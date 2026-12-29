package service

import (
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/stretchr/testify/require"
)

type hookedLedgerIndex struct {
	relationaldb.RepositoryManager
	read func(ctx context.Context, rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) error
}

func (i hookedLedgerIndex) Ledger() relationaldb.LedgerRepository {
	return hookedLedgerRows{LedgerRepository: i.RepositoryManager.Ledger(), read: i.read}
}

type hookedLedgerRows struct {
	relationaldb.LedgerRepository
	read func(ctx context.Context, rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) error
}

func (r hookedLedgerRows) GetHashesByRange(ctx context.Context, first, last relationaldb.LedgerIndex) (map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair, error) {
	rows, err := r.LedgerRepository.GetHashesByRange(ctx, first, last)
	if err == nil && r.read != nil {
		err = r.read(ctx, rows)
	}
	return rows, err
}

func writeStoredHistory(t *testing.T, tip uint32) (nodestore.Database, relationaldb.RepositoryManager) {
	t.Helper()
	db := newTestNodeStore(t, 10_000)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repositories := newTestRepositories(t, t.Context())
	writer, err := New(Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  repositories,
	})
	require.NoError(t, err)
	require.NoError(t, writer.Start())
	for writer.GetValidatedLedgerIndex() < tip {
		_, err := writer.AcceptLedger(t.Context())
		require.NoError(t, err)
	}
	writer.Stop()
	return db, repositories
}

func restartOnStoredHistory(t *testing.T, db nodestore.Database, index hookedLedgerIndex) *Service {
	t.Helper()
	svc, err := New(Config{
		GenesisConfig: genesis.DefaultConfig(),
		NodeStore:     db,
		SHAMapFamily:  backend.New(db),
		RelationalDB:  index,
		FastLoad:      true,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	return svc
}

func TestFillStoredHistoryStopsWhereTheStoredChainEnds(t *testing.T) {
	const tip = 1100
	db, repositories := writeStoredHistory(t, tip)
	unknown := relationaldb.Hash{0xFF}

	for _, tc := range []struct {
		name    string
		read    func(rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair)
		prepare func(svc *Service)
		filled  bool
		want    string
		resumed string
	}{
		{name: "whole index", filled: true, want: "2-1100"},
		{
			name: "missing row",
			read: func(rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) {
				delete(rows, 300)
			},
			filled: true, want: "301-1100", resumed: "2-1100",
		},
		{
			name: "row of another chain",
			read: func(rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) {
				if row, ok := rows[300]; ok {
					row.LedgerHash = unknown
					rows[300] = row
				}
			},
			filled: true, want: "301-1100",
		},
		{
			name: "oldest row of a batch without its node",
			read: func(rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) {
				if row, ok := rows[99]; ok {
					row.LedgerHash = unknown
					rows[99] = row
				}
			},
			filled: true, want: "599-1100",
		},
		{
			name: "retention floor above rows without nodes",
			read: func(rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) {
				for seq, row := range rows {
					if seq < 200 {
						row.LedgerHash = unknown
						rows[seq] = row
					}
				}
			},
			prepare: func(svc *Service) { svc.AdvanceMinimumOnlineFloor(200) },
			filled:  true, want: "200-1100",
		},
		{
			name: "ledger already complete",
			prepare: func(svc *Service) {
				l, err := repositories.Ledger().GetLedgerInfoBySeq(t.Context(), 700)
				require.NoError(t, err)
				svc.recordValidatedPersistence(700, svc.beginValidatedPersistence(700, l.Hash), true)
			},
			filled: true, want: "700-1100",
		},
		{
			name: "ledger saved without its state",
			prepare: func(svc *Service) {
				l, err := repositories.Ledger().GetLedgerInfoBySeq(t.Context(), 700)
				require.NoError(t, err)
				svc.recordValidatedPersistence(700, svc.trackValidatedPersistence(700, l.Hash, false), true)
				t.Cleanup(func() { require.False(t, svc.HasCompleteLedger(700)) })
			},
			filled: true, want: "700-1100", resumed: "2-1100",
		},
		{
			name: "stored parent of the loaded ledger without a row",
			read: func(rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) {
				delete(rows, tip-1)
			},
			filled: true, want: "2-1100",
		},
		{
			name:    "retention floor at the loaded ledger",
			prepare: func(svc *Service) { svc.AdvanceMinimumOnlineFloor(tip) },
			want:    "1100",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := restartOnStoredHistory(t, db, hookedLedgerIndex{
				RepositoryManager: repositories,
				read: func(_ context.Context, rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) error {
					if tc.read != nil {
						tc.read(rows)
					}
					return nil
				},
			})
			require.Equal(t, "1100", svc.GetServerInfo().CompleteLedgers)
			if tc.prepare != nil {
				tc.prepare(svc)
			}

			require.Equal(t, tc.filled, svc.FillStoredHistory(t.Context(), tip-1))
			svc.ledgerWorkWG.Wait()
			require.Equal(t, tc.want, svc.GetServerInfo().CompleteLedgers)
			if tc.resumed != "" {
				missing, ok := svc.NewestMissingLedger(tip)
				require.True(t, ok)
				require.True(t, svc.FillStoredHistory(t.Context(), missing))
				svc.ledgerWorkWG.Wait()
				require.Equal(t, tc.resumed, svc.GetServerInfo().CompleteLedgers)
			}
		})
	}
}

func TestFillStoredHistoryServesFilledLedgersBySequence(t *testing.T) {
	db, repositories := writeStoredHistory(t, 20)
	svc := restartOnStoredHistory(t, db, hookedLedgerIndex{RepositoryManager: repositories})

	require.True(t, svc.FillStoredHistory(t.Context(), 19))
	svc.ledgerWorkWG.Wait()

	for seq := uint32(2); seq <= 20; seq++ {
		info, err := repositories.Ledger().GetLedgerInfoBySeq(t.Context(), relationaldb.LedgerIndex(seq))
		require.NoError(t, err)
		l, err := svc.GetLedgerBySequence(seq)
		require.NoError(t, err)
		require.Equal(t, [32]byte(info.Hash), l.Hash())
		require.True(t, l.IsValidated())
	}
	first, last, ok := svc.AvailableLedgerRange()
	require.True(t, ok)
	require.Equal(t, []uint32{2, 20}, []uint32{first, last})
}

func TestFillStoredHistorySavesMissingIndexRows(t *testing.T) {
	db, repositories := writeStoredHistory(t, 20)
	want, err := repositories.Ledger().GetHashesByRange(t.Context(), 2, 20)
	require.NoError(t, err)
	oldest, err := repositories.Ledger().GetLedgerInfoBySeq(t.Context(), 2)
	require.NoError(t, err)
	require.NoError(t, repositories.Ledger().DeleteLedgersBySeq(t.Context(), 19))
	svc := restartOnStoredHistory(t, db, hookedLedgerIndex{RepositoryManager: repositories})

	require.False(t, svc.FillStoredHistory(t.Context(), 19), "below the oldest indexed ledger")
	require.NoError(t, repositories.Ledger().SaveValidatedLedger(t.Context(), *oldest))
	for seq := uint32(19); seq >= 2; seq-- {
		require.True(t, svc.FillStoredHistory(t.Context(), seq))
		svc.ledgerWorkWG.Wait()
	}
	require.Equal(t, "2-20", svc.GetServerInfo().CompleteLedgers)
	svc.FlushPersists()
	got, err := repositories.Ledger().GetHashesByRange(t.Context(), 2, 20)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestFillStoredHistoryReadsUnlockedAndStopsWithTheService(t *testing.T) {
	db, repositories := writeStoredHistory(t, 20)
	reading := make(chan struct{})
	svc := restartOnStoredHistory(t, db, hookedLedgerIndex{
		RepositoryManager: repositories,
		read: func(ctx context.Context, rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair) error {
			close(reading)
			<-ctx.Done()
			return ctx.Err()
		},
	})

	require.True(t, svc.FillStoredHistory(t.Context(), 19))
	<-reading
	require.Equal(t, uint32(20), svc.GetValidatedLedgerIndex())
	require.Equal(t, "19-20", svc.GetServerInfo().CompleteLedgers)
	require.True(t, svc.FillStoredHistory(t.Context(), 18), "the running fill covers older gaps")
	require.False(t, svc.FillStoredHistory(t.Context(), 25), "the running fill does not cover newer gaps")

	svc.Stop()
	require.Equal(t, "19-20", svc.GetServerInfo().CompleteLedgers)
	require.False(t, svc.FillStoredHistory(t.Context(), 18))
}
