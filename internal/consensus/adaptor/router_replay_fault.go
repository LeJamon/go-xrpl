package adaptor

import (
	"fmt"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
)

func (c *acquisitionRuntime) replayFaultBlocked() bool {
	return c.ledgers != nil && c.ledgers.ReplayBlocked()
}

func (c *acquisitionRuntime) replayFaultStatus() (replayfault.Status, bool) {
	svc := c.ledgers
	if svc == nil {
		return replayfault.Status{}, false
	}
	status := svc.ReplayFaultStatus()
	return status, status.Blocked || svc.ReplayBlocked()
}

func (r *acquisitionRecovery) deferFrozenPivotForReplayFault(seq uint32, hash [32]byte) bool {
	if !r.replayFaultBlocked() {
		r.replayFaultBlockWarningID.Store("")
		return false
	}
	status, blocked := r.replayFaultStatus()
	if !blocked {
		r.replayFaultBlockWarningID.Store("")
		return false
	}

	faultID := ""
	warningID := "blocked"
	if status.Fault != nil {
		faultID = status.Fault.ID
		warningID = faultID
	}
	if status.PersistenceError != nil && faultID == "" {
		warningID = status.PersistenceError.Error()
	}
	if previous, _ := r.replayFaultBlockWarningID.Swap(warningID).(string); previous != warningID {
		action := "invoke admin replay_recover with fault_id"
		if faultID == "" {
			action = "restore readable replay fault journal before invoking admin replay_recover"
		}
		args := []any{
			"pivot_seq", seq,
			"pivot_hash", fmt.Sprintf("%x", hash[:8]),
			"fault_id", faultID,
			"action", action,
		}
		if status.Fault != nil {
			args = append(args,
				"fault_class", status.Fault.Class,
				"fault_sequence", status.Fault.Sequence,
				"acquisition_attempts", status.Fault.AcquisitionAttempts,
			)
		}
		if status.PersistenceError != nil {
			args = append(args, "persistence_error", status.PersistenceError)
		}
		r.logger.Warn("frozen recovery pivot admission deferred by replay fault", args...)
	}
	return true
}

func (p *replayPipeline) replayTargetAuthenticated(h header.LedgerHeader) bool {
	if _, result := p.adaptor.recheckFullyValidated(h.LedgerIndex, h.Hash); result == validationRecheckAccepted {
		return true
	}
	p.acquisitionMu.Lock()
	targetSeq, targetHash := p.targetSeq, p.targetHash
	p.acquisitionMu.Unlock()
	if targetSeq <= h.LedgerIndex {
		target := p.view.Target()
		targetSeq, targetHash = target.seq, target.hash
	}
	if targetSeq <= h.LedgerIndex {
		return false
	}
	if _, result := p.adaptor.recheckFullyValidated(targetSeq, targetHash); result != validationRecheckAccepted {
		return false
	}
	hash := h.Hash
	for seq := h.LedgerIndex + 1; seq != 0 && seq <= targetSeq; seq++ {
		entry, ok := p.view.SeqHash(seq)
		if !ok || !entry.haveParent || entry.parentHash != hash || entry.parentFrom == seqHashSourcePeer {
			return false
		}
		hash = entry.hash
	}
	return hash == targetHash
}
