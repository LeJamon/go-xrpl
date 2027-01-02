package service

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

const historyFillBatch = 500

// FillStoredHistory completes the stored ledgers from seq down and reports whether a fill covers seq.
func (s *Service) FillStoredHistory(ctx context.Context, seq uint32) bool {
	if s.relationalDB == nil || s.belowRetentionFloor(seq) {
		return false
	}
	s.completeMu.Lock()
	filling, child := s.historyFillSeq, s.completeLedgerHashes[seq+1]
	if filling == 0 {
		s.historyFillSeq = seq
	}
	s.completeMu.Unlock()
	if filling != 0 {
		return seq <= filling
	}
	if err := s.startHistoryFill(ctx, seq, child); err != nil {
		s.endHistoryFill()
		s.logger.Debug("No stored history to complete", "seq", seq, "err", err)
		return false
	}
	return true
}

func (s *Service) startHistoryFill(ctx context.Context, seq uint32, child [32]byte) error {
	release, err := s.acquireReplayPreparationWork(ctx)
	if err != nil {
		return err
	}
	newest, err := s.completeStoredParent(ctx, seq, child)
	if err != nil {
		release()
		return err
	}
	go func() {
		defer release()
		defer s.endHistoryFill()
		workCtx := s.lifecycleContext()
		oldest, err := s.fillStoredHistory(workCtx, seq, newest)
		if err == nil {
			s.logger.Info("Completed stored history", "first", oldest, "last", seq)
		} else if workCtx.Err() == nil {
			s.logger.Warn("Stored history fill stopped early", "first", oldest, "last", seq, "err", err)
		}
	}()
	return nil
}

func (s *Service) endHistoryFill() {
	s.completeMu.Lock()
	s.historyFillSeq = 0
	s.completeMu.Unlock()
}

func (s *Service) completeStoredParent(ctx context.Context, seq uint32, child [32]byte) (relationaldb.LedgerHashPair, error) {
	var none relationaldb.LedgerHashPair
	release, err := s.AcquireStateAdmission(ctx)
	if err != nil {
		return none, err
	}
	defer release()
	oldest, err := s.relationalDB.Ledger().GetMinLedgerSeq(ctx)
	if err != nil {
		return none, err
	}
	if oldest == nil || seq < uint32(*oldest) {
		return none, svcerr.ErrLedgerNotFound
	}
	h, err := s.loadStoredLedgerHeaderByHash(ctx, child)
	if err != nil {
		return none, err
	}
	if h == nil {
		return none, svcerr.ErrLedgerNotFound
	}
	stored, err := s.loadStoredLedgerByHash(ctx, h.ParentHash)
	if err != nil {
		return none, err
	}
	if stored == nil || stored.Sequence() != seq {
		return none, svcerr.ErrLedgerNotFound
	}
	if err := stored.SetValidated(); err != nil {
		return none, err
	}
	// Its index row may be missing.
	s.enqueueValidatedHistoryPersist(stored)
	if !s.HasCompleteLedgerHash(seq, h.ParentHash) {
		return none, svcerr.ErrLedgerNotFound
	}
	return relationaldb.LedgerHashPair{LedgerHash: h.ParentHash, ParentHash: relationaldb.Hash(stored.ParentHash())}, nil
}

func (s *Service) fillStoredHistory(ctx context.Context, seq uint32, row relationaldb.LedgerHashPair) (uint32, error) {
	for {
		run, err := s.completeStoredRunBelow(ctx, seq, row)
		if err != nil || len(run) == 0 {
			return seq, err
		}
		seq -= uint32(len(run))
		row = run[len(run)-1]
	}
}

func (s *Service) completeStoredRunBelow(ctx context.Context, seq uint32, child relationaldb.LedgerHashPair) ([]relationaldb.LedgerHashPair, error) {
	release, err := s.AcquireStateAdmission(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	s.completeMu.RLock()
	floor := s.completeLedgerFloor
	s.completeMu.RUnlock()
	oldest := max(floor, seq-min(seq, historyFillBatch), 1)
	if seq == floor && s.rotatedTo(floor) {
		// Online delete also keeps the ledger just below its floor.
		oldest = floor - 1
	}
	if seq <= oldest {
		return nil, nil
	}
	rows, err := s.relationalDB.Ledger().GetHashesByRange(ctx, relationaldb.LedgerIndex(oldest), relationaldb.LedgerIndex(seq-1))
	if err != nil {
		return nil, err
	}
	run := chainedRows(rows, seq, child.ParentHash)
	if len(run) == 0 {
		return nil, nil
	}
	first := slices.Min(slices.Collect(maps.Keys(rows)))
	h, err := s.loadStoredLedgerHeaderByHash(ctx, rows[first].LedgerHash)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, fmt.Errorf("indexed ledger %d is not in the node store", first)
	}

	s.completeMu.Lock()
	defer s.completeMu.Unlock()
	if s.completeLedgerFloor != floor || !s.completedLedgers.contains(seq) || s.completeLedgerHashes[seq] != child.LedgerHash {
		return nil, nil
	}
	for i, row := range run {
		below := seq - 1 - uint32(i)
		if s.completedLedgers.contains(below) || s.historyOnlyLedgers.contains(below) {
			run = run[:i]
			break
		}
		s.completeLedgerHashes[below] = row.LedgerHash
	}
	if len(run) != 0 {
		s.completedLedgers.addRange(seq-uint32(len(run)), seq-1)
	}
	return run, nil
}

func (s *Service) rotatedTo(floor uint32) bool {
	generations := s.nodeStore.capabilities().generations
	if generations == nil {
		return false
	}
	_, minimum := generations.GenerationState()
	return minimum == floor
}

func chainedRows(rows map[relationaldb.LedgerIndex]relationaldb.LedgerHashPair, seq uint32, parent relationaldb.Hash) []relationaldb.LedgerHashPair {
	var run []relationaldb.LedgerHashPair
	for next := relationaldb.LedgerIndex(seq - 1); ; next-- {
		row, indexed := rows[next]
		if !indexed || row.LedgerHash != parent {
			return run
		}
		run = append(run, row)
		parent = row.ParentHash
	}
}
