package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

func (s *Service) CleanerLedger(ctx context.Context, seq uint32) (*ledger.Ledger, error) {
	hash, ok, err := s.CanonicalLedgerHash(ctx, seq)
	if err != nil || !ok {
		return nil, err
	}
	canonical, err := s.storedLedgerByHash(ctx, hash)
	if errors.Is(err, svcerr.ErrLedgerNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if canonical.Sequence() != seq {
		return nil, fmt.Errorf("ledger_cleaner: canonical hash for ledger %d resolved to ledger %d", seq, canonical.Sequence())
	}
	return canonical, nil
}

func (s *Service) CleanerReacquireTarget(ctx context.Context, seq uint32) ([32]byte, uint32, bool, error) {
	canonical, ok, err := s.CanonicalLedgerHash(ctx, seq)
	if err != nil || ok {
		return canonical, seq, ok, err
	}

	s.mu.RLock()
	tip := s.validatedLedger
	s.mu.RUnlock()
	if tip == nil || seq == 0 || seq > tip.Sequence() {
		return [32]byte{}, 0, false, nil
	}
	if seq == tip.Sequence() {
		return tip.Hash(), seq, true, nil
	}

	hash, ok, err := tip.HashOfSeqContext(ctx, seq)
	if canonicalProofUnavailable(err) {
		return tip.Hash(), tip.Sequence(), true, nil
	}
	if err != nil || ok {
		return hash, seq, ok, err
	}
	if seq%256 == 0 {
		return [32]byte{}, 0, false, nil
	}
	anchor64 := uint64(seq) + uint64(256-seq%256)
	if anchor64 > uint64(tip.Sequence()) {
		return [32]byte{}, 0, false, nil
	}
	anchor := uint32(anchor64)
	hash, ok, err = tip.HashOfSeqContext(ctx, anchor)
	if canonicalProofUnavailable(err) {
		return tip.Hash(), tip.Sequence(), true, nil
	}
	return hash, anchor, ok, err
}

func (s *Service) CanonicalLedgerHash(ctx context.Context, seq uint32) ([32]byte, bool, error) {
	s.mu.RLock()
	tip := s.validatedLedger
	s.mu.RUnlock()
	return s.canonicalLedgerHashFromTip(ctx, tip, seq)
}

// canonicalLedgerHashFromTip resolves seq against the supplied validated
// frontier. Callers that publish a result can retain the frontier pointer and
// compare it again under Service.mu before committing the result. This keeps
// the proof tied to the exact tip used for the skip-list walk without holding
// Service.mu across storage I/O.
func (s *Service) canonicalLedgerHashFromTip(ctx context.Context, tip *ledger.Ledger, seq uint32) ([32]byte, bool, error) {
	return s.canonicalLedgerHashFromTipCached(ctx, tip, seq, nil)
}

type canonicalAnchorResult struct {
	ledger *ledger.Ledger
	err    error
}

func (s *Service) canonicalLedgerHashFromTipCached(
	ctx context.Context,
	tip *ledger.Ledger,
	seq uint32,
	anchors map[[32]byte]canonicalAnchorResult,
) ([32]byte, bool, error) {
	if tip == nil || seq > tip.Sequence() {
		return [32]byte{}, false, nil
	}
	if seq == tip.Sequence() {
		return tip.Hash(), true, nil
	}
	hash, ok, err := tip.HashOfSeqContext(ctx, seq)
	if canonicalProofUnavailable(err) {
		return [32]byte{}, false, nil
	}
	if err != nil || ok {
		return hash, ok, err
	}
	if seq%256 == 0 {
		return [32]byte{}, false, nil
	}
	anchor64 := uint64(seq) + uint64(256-seq%256)
	if anchor64 > uint64(tip.Sequence()) {
		return [32]byte{}, false, nil
	}
	anchorHash, ok, err := tip.HashOfSeqContext(ctx, uint32(anchor64))
	if canonicalProofUnavailable(err) {
		return [32]byte{}, false, nil
	}
	if err != nil || !ok {
		return [32]byte{}, false, err
	}
	var anchor *ledger.Ledger
	if result, cached := anchors[anchorHash]; cached {
		anchor, err = result.ledger, result.err
	} else {
		anchor, err = s.storedLedgerByHash(ctx, anchorHash)
		if anchors != nil {
			anchors[anchorHash] = canonicalAnchorResult{ledger: anchor, err: err}
		}
	}
	if errors.Is(err, svcerr.ErrLedgerNotFound) {
		return [32]byte{}, false, nil
	}
	if err != nil {
		return [32]byte{}, false, err
	}
	hash, ok, err = anchor.HashOfSeqContext(ctx, seq)
	if canonicalProofUnavailable(err) {
		return [32]byte{}, false, nil
	}
	return hash, ok, err
}

func (s *Service) storedLedgerByHash(ctx context.Context, hash [32]byte) (*ledger.Ledger, error) {
	s.historyComponent.mu.RLock()
	cached := s.persistedLedgers[hash]
	if cached == nil {
		if seq, ok := s.ledgerByHash[hash]; ok {
			cached = s.ledgerHistory[seq]
		}
	}
	s.historyComponent.mu.RUnlock()
	if cached != nil && cached.Hash() == hash {
		return cached, nil
	}

	s.mu.RLock()
	validated := s.validatedLedger
	closed := s.closedLedger
	s.mu.RUnlock()
	for _, candidate := range []*ledger.Ledger{validated, closed} {
		if candidate != nil && candidate.Hash() == hash {
			return candidate, nil
		}
	}

	if s.nodeStore != nil && s.shamapFamily != nil {
		loaded, err := s.loadStoredLedgerByHash(ctx, hash)
		if err == nil && loaded != nil {
			s.historyComponent.mu.Lock()
			s.cachePersistedLedgerLocked(loaded)
			s.historyComponent.mu.Unlock()
			return loaded, nil
		}
		if err != nil && !errors.Is(err, errStoredLedgerUnavailable) {
			return nil, err
		}
	}
	if s.nodeStore == nil || s.shamapFamily == nil {
		return nil, svcerr.ErrLedgerNotFound
	}
	loaded, err := s.loadPersistedLedgerByHash(ctx, hash)
	if err != nil {
		return nil, err
	}
	s.historyComponent.mu.Lock()
	s.cachePersistedLedgerLocked(loaded)
	s.historyComponent.mu.Unlock()
	return loaded, nil
}

func (s *Service) RepairCleanerLedgerIndex(
	ctx context.Context,
	seq uint32,
	hash, parentHash [32]byte,
) (bool, error) {
	repairTransactions := false

	if s.relationalDB != nil && s.relationalDB.Ledger() != nil {
		info, err := s.relationalDB.Ledger().GetLedgerInfoBySeq(
			ctx, relationaldb.LedgerIndex(seq),
		)
		switch {
		case errors.Is(err, relationaldb.ErrLedgerNotFound):
			repairTransactions = true
		case err != nil:
			return false, err
		case info == nil ||
			[32]byte(info.Hash) != hash ||
			[32]byte(info.ParentHash) != parentHash:
			repairTransactions = true
		}
	}

	tip := s.GetValidatedLedger()
	expected, known, err := s.canonicalLedgerHashFromTip(ctx, tip, seq)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if tip != s.validatedLedger || (known && expected != hash) {
		return false, fmt.Errorf("ledger_cleaner: ledger %d is no longer canonical", seq)
	}
	s.historyComponent.mu.Lock()
	defer s.historyComponent.mu.Unlock()
	indexed := s.ledgerHistory[seq]
	if indexed == nil || indexed.Hash() != hash || indexed.ParentHash() != parentHash {
		repairTransactions = true
		canonical := s.persistedLedgers[hash]
		if canonical == nil {
			switch {
			case s.validatedLedger != nil && s.validatedLedger.Hash() == hash:
				canonical = s.validatedLedger
			case s.closedLedger != nil && s.closedLedger.Hash() == hash:
				canonical = s.closedLedger
			}
		}
		if canonical != nil && canonical.Sequence() == seq && canonical.ParentHash() == parentHash {
			indexed = canonical
		}
	}
	if indexed == nil || indexed.Hash() != hash || indexed.ParentHash() != parentHash {
		return false, fmt.Errorf("ledger_cleaner: canonical ledger %d unavailable for index repair", seq)
	}
	if !indexed.IsValidated() {
		if !known {
			return false, fmt.Errorf("ledger_cleaner: missing validation proof for ledger %d", seq)
		}
		if err := indexed.SetValidated(); err != nil {
			return false, err
		}
	}
	if s.ledgerHistory[seq] != indexed {
		s.putHistoryLocked(indexed)
	}
	if indexedSeq, ok := s.ledgerByHash[hash]; !ok || indexedSeq != seq {
		s.heldMu.Lock()
		s.ledgerByHash[hash] = seq
		s.heldMu.Unlock()
		repairTransactions = true
	}
	for indexedHash, indexedSeq := range s.ledgerByHash {
		if indexedSeq == seq && indexedHash != hash {
			s.heldMu.Lock()
			delete(s.ledgerByHash, indexedHash)
			s.heldMu.Unlock()
			repairTransactions = true
		}
	}
	return repairTransactions, nil
}
