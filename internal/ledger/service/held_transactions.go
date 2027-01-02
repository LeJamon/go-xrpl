package service

import (
	"bytes"
	"container/list"
	"errors"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/tx"
	txengine "github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
)

type heldTransactions struct {
	mu       sync.Mutex
	accounts map[[20]byte]map[[32]byte]openledger.PendingTx
	salt     [32]byte
	once     map[[32]byte]*list.Element
	byAge    list.List
	ready    []openledger.PendingTx
	draining chan struct{}
}

type heldHash struct {
	id      [32]byte
	touched time.Time
}

type heldAdmission struct {
	local, onlyOnce bool
	limit           int
	stale           [][32]byte
}

func (s *Service) prepareHeld(view *ledger.Ledger, queue *txq.TxQ, cfg openledger.ApplyConfig, outcome openledger.SubmitOutcome, ptx openledger.PendingTx, local bool) *heldAdmission {
	result := outcome.Result
	if result == ter.TefPAST_SEQ || !(result.IsTer() || result.IsTel() || result.IsTef()) {
		return nil
	}
	if cfg.ApplyFlags&tx.TapFAIL_HARD != 0 && result != ter.TerQUEUED {
		return nil
	}
	expiresSoon := ptx.HasLastLedgerSequence && ptx.LastLedgerSequence >= view.Sequence() && ptx.LastLedgerSequence-view.Sequence() <= 5
	a := &heldAdmission{local: local, onlyOnce: !local && result != ter.TerQUEUED && !expiresSoon}
	if a.onlyOnce && s.heldTransactions.used(ptx.Hash) {
		return nil
	}
	engine := txengine.NewEngine(view, tx.EngineConfig{Rules: cfg.Rules, ParentCloseTime: cfg.ParentCloseTime})
	if engine.CheckSignerAuthorization(ptx.Parsed) != ter.TesSUCCESS {
		return nil
	}
	if local {
		return a
	}
	a.limit = int(txq.DefaultConfig().MaximumTxnPerAccount)
	if queue != nil {
		a.limit = int(max(queue.Config().MaximumTxnPerAccount, 1))
	}
	held := s.heldTransactions.atLimit(ptx.Account, a.limit)
	if len(held) == 0 {
		return a
	}
	adapter := openledger.NewTxqAdapter(view, cfg)
	seq, err := adapter.GetAccountSequence(ptx.Account)
	if err != nil {
		return nil
	}
	for _, candidate := range held {
		if candidate.Sequence >= seq {
			continue
		}
		if candidate.IsTicket {
			exists, err := adapter.TicketExists(ptx.Account, candidate.Sequence)
			if err != nil || exists {
				continue
			}
		}
		a.stale = append(a.stale, candidate.Hash)
	}
	return a
}

func (h *heldTransactions) used(id [32]byte) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.usedLocked(id, time.Now())
}

func (h *heldTransactions) usedLocked(id [32]byte, now time.Time) bool {
	if elem := h.once[id]; elem != nil {
		elem.Value = heldHash{id: id, touched: now}
		h.byAge.MoveToBack(elem)
		return true
	}
	// A lookup refreshes a known hash. Only a new hash expires older entries.
	for oldest := h.byAge.Front(); oldest != nil; oldest = h.byAge.Front() {
		entry := oldest.Value.(heldHash)
		if now.Sub(entry.touched) < 5*time.Minute {
			break
		}
		delete(h.once, entry.id)
		h.byAge.Remove(oldest)
	}
	return false
}

func (h *heldTransactions) atLimit(account [20]byte, limit int) []openledger.PendingTx {
	h.mu.Lock()
	defer h.mu.Unlock()
	entries := h.accounts[account]
	if len(entries) < limit {
		return nil
	}
	result := make([]openledger.PendingTx, 0, len(entries))
	for _, ptx := range entries {
		result = append(result, ptx)
	}
	return result
}

func (h *heldTransactions) insert(a *heldAdmission, ptx openledger.PendingTx) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if a.onlyOnce && h.usedLocked(ptx.Hash, now) {
		return
	}
	entries := h.accounts[ptx.Account]
	for _, id := range a.stale {
		delete(entries, id)
	}
	if !a.local && len(entries) >= a.limit {
		return
	}
	if h.accounts == nil {
		h.accounts = make(map[[20]byte]map[[32]byte]openledger.PendingTx)
	}
	if entries == nil {
		entries = make(map[[32]byte]openledger.PendingTx)
		h.accounts[ptx.Account] = entries
	}
	ptx.Parsed = nil
	ptx.Blob = bytes.Clone(ptx.Blob)
	entries[ptx.Hash] = ptx
	if a.onlyOnce {
		if h.once == nil {
			h.once = make(map[[32]byte]*list.Element)
		}
		h.once[ptx.Hash] = h.byAge.PushBack(heldHash{id: ptx.Hash, touched: now})
	}
}

func (h *heldTransactions) popNext(applied openledger.PendingTx) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entries := h.accounts[applied.Account]
	if len(entries) == 0 {
		return
	}
	candidates := make([]openledger.PendingTx, 0, len(entries))
	for _, item := range entries {
		if item.IsTicket == applied.IsTicket && item.Sequence < applied.Sequence || applied.IsTicket && !item.IsTicket {
			continue
		}
		candidates = append(candidates, item)
	}
	openledger.CanonicalSort(candidates, [32]byte{})
	const maxPoppedTransactions = 10
	for i, ptx := range candidates {
		if !ptx.IsTicket && ptx.Sequence != applied.Sequence+1 {
			break
		}
		delete(entries, ptx.Hash)
		// NetworkOPs pops the next eligible entry before testing its submission limit.
		if i == maxPoppedTransactions {
			break
		}
		h.ready = append(h.ready, ptx)
	}
	if len(entries) == 0 {
		delete(h.accounts, applied.Account)
	}
}

func (h *heldTransactions) scheduleClose(salt [32]byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var set []openledger.PendingTx
	for _, entries := range h.accounts {
		for _, ptx := range entries {
			set = append(set, ptx)
		}
	}
	clear(h.accounts)
	openledger.CanonicalSort(set, h.salt)
	h.salt = salt
	h.ready = append(h.ready, set...)
}

// RetryHeldTransactions revalidates the held set before consensus snapshots
// the open ledger. New admissions during this pass belong to the next close.
func (s *Service) RetryHeldTransactions() {
	view := s.GetOpenLedger()
	if view == nil {
		return
	}
	s.heldTransactions.scheduleClose(view.Header().ParentHash)
	s.drainHeld(true)
}

func (s *Service) retryReadyHeld() {
	s.drainHeld(false)
}

func (s *Service) drainHeld(wait bool) {
	h := &s.heldTransactions
	h.mu.Lock()
	if done := h.draining; done != nil {
		h.mu.Unlock()
		if wait {
			<-done
		}
		return
	}
	if len(h.ready) == 0 {
		h.mu.Unlock()
		return
	}
	h.draining = make(chan struct{})
	for len(h.ready) > 0 {
		batch := h.ready
		h.ready = nil
		h.mu.Unlock()
		for _, ptx := range batch {
			outcome, err := s.submitOpenLedgerTx(ptx.Blob, false, "held")
			if errors.Is(err, errDetachedIngressBusy) {
				// Admission may be busy during a close. Retain the already-authorized
				// transaction for the next close if it could not enter the apply path.
				h.restore(ptx)
			} else if err == nil && (outcome.Applied || outcome.Queued) {
				s.mu.RLock()
				router := s.txRouter
				s.mu.RUnlock()
				if router != nil {
					router.RelaySubmittedTransaction(ptx.Hash, ptx.Blob, outcome.Queued)
				}
			}
		}
		h.mu.Lock()
	}
	close(h.draining)
	h.draining = nil
	h.mu.Unlock()
}

func (h *heldTransactions) restore(ptx openledger.PendingTx) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.accounts == nil {
		h.accounts = make(map[[20]byte]map[[32]byte]openledger.PendingTx)
	}
	if h.accounts[ptx.Account] == nil {
		h.accounts[ptx.Account] = make(map[[32]byte]openledger.PendingTx)
	}
	h.accounts[ptx.Account][ptx.Hash] = ptx
}
