package adaptor

import (
	"fmt"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/shamap"
)

const (
	// Keep the stage record and a conservative transaction payload allowance
	// charged from admission through publication. The allowance is trimmed to
	// the measured unbacked map size once the map is handed to the pipeline;
	// larger maps must obtain an explicit top-up before they can be retained.
	standardReplayEntryMetadataBytes          = 8 << 10
	standardReplayPreparedPayloadReserveBytes = 8 << 20
	standardReplayProcessingBytes             = 4 << 20
)

const standardReplayUnknownMapBytes = ^uint64(0)

type standardReplayMemoryKind uint8

const (
	standardReplayMemoryFuture standardReplayMemoryKind = iota + 1
	standardReplayMemoryHead
)

type standardReplayMemoryWaitKind uint8

const (
	standardReplayMemoryWaitHead standardReplayMemoryWaitKind = iota + 1
	standardReplayMemoryWaitProcessing
	standardReplayMemoryWaitFuture
)

type standardReplayMemoryReservation struct {
	account      *shamap.AcquisitionBudget
	bytes        uint64
	payloadBytes uint64
	kind         standardReplayMemoryKind
}

func reserveStandardReplayMemory(account *shamap.AcquisitionBudget, kind standardReplayMemoryKind, bytes uint64) bool {
	if account == nil || bytes == 0 {
		return true
	}
	switch kind {
	case standardReplayMemoryHead:
		return account.TryReserveReplayHead(bytes)
	case standardReplayMemoryFuture:
		return account.TryReserveReplay(bytes)
	}
	return false
}

func releaseStandardReplayMemory(account *shamap.AcquisitionBudget, kind standardReplayMemoryKind, bytes uint64) {
	if account == nil || bytes == 0 {
		return
	}
	switch kind {
	case standardReplayMemoryHead:
		account.ReleaseReplayHead(bytes)
		return
	case standardReplayMemoryFuture:
		account.ReleaseReplay(bytes)
		return
	}
}

func reserveStandardReplayProcessing(account *shamap.AcquisitionBudget, bytes uint64) bool {
	if account == nil || bytes == 0 {
		return true
	}
	return account.TryReserveReplayProcessing(bytes)
}

func releaseStandardReplayProcessing(account *shamap.AcquisitionBudget, bytes uint64) {
	if account == nil || bytes == 0 {
		return
	}
	account.ReleaseReplayProcessing(bytes)
}

func (a *acquisitionAdmission) reserveReplayEntry(head bool) (standardReplayMemoryReservation, bool) {
	account := a.budget
	kind := standardReplayMemoryFuture
	if head {
		kind = standardReplayMemoryHead
	}
	reservation := standardReplayMemoryReservation{account: account, kind: kind}
	initialBytes := uint64(standardReplayEntryMetadataBytes) + uint64(standardReplayPreparedPayloadReserveBytes)
	if account == nil || reserveStandardReplayMemory(account, kind, initialBytes) {
		reservation.bytes = initialBytes
		reservation.payloadBytes = standardReplayPreparedPayloadReserveBytes
		return reservation, true
	}
	return standardReplayMemoryReservation{}, false
}

func (r *standardReplayMemoryReservation) add(account *shamap.AcquisitionBudget, bytes uint64) bool {
	if r == nil || bytes == 0 {
		return true
	}
	if r.account == nil {
		return true
	}
	if account != nil && account != r.account {
		return false
	}
	if bytes > ^uint64(0)-r.bytes {
		return false
	}
	if !reserveStandardReplayMemory(r.account, r.kind, bytes) {
		return false
	}
	r.bytes += bytes
	return true
}

func (r *standardReplayMemoryReservation) trimPayload(bytes uint64) {
	if r == nil || bytes >= r.payloadBytes {
		return
	}
	r.releaseBytes(r.payloadBytes - bytes)
	r.payloadBytes = bytes
}

func (r *standardReplayMemoryReservation) releaseBytes(bytes uint64) {
	if r == nil || bytes == 0 {
		return
	}
	if bytes > r.bytes {
		bytes = r.bytes
	}
	if r.account != nil {
		releaseStandardReplayMemory(r.account, r.kind, bytes)
	}
	r.bytes -= bytes
}

func (r *standardReplayMemoryReservation) releasePayload() {
	if r == nil {
		return
	}
	r.releaseBytes(r.payloadBytes)
	r.payloadBytes = 0
}

func (r *standardReplayMemoryReservation) release() {
	if r == nil {
		return
	}
	if r.account == nil || r.bytes == 0 {
		r.account = nil
		r.bytes = 0
		r.payloadBytes = 0
		return
	}
	releaseStandardReplayMemory(r.account, r.kind, r.bytes)
	r.account = nil
	r.bytes = 0
	r.payloadBytes = 0
}

func (p *replayPipeline) promoteHeadLocked(entry *standardReplayEntry) bool {
	if entry == nil || entry.replayMemory.kind == standardReplayMemoryHead {
		return true
	}
	if entry.replayMemory.account == nil {
		entry.replayMemory.kind = standardReplayMemoryHead
		return true
	}
	if !entry.replayMemory.account.PromoteReplayHead(entry.replayMemory.bytes) {
		return false
	}
	entry.replayMemory.kind = standardReplayMemoryHead
	return true
}

func standardReplayTransactionMapBytes(txMap *shamap.SHAMap) uint64 {
	if txMap == nil {
		return 0
	}
	bytes, err := txMap.RetainedMemoryBytes()
	if err != nil || bytes == standardReplayUnknownMapBytes {
		// A map that cannot be walked must never become an uncharged retained
		// object. The caller treats this as a local admission failure and keeps
		// the peer out of the failure path.
		return standardReplayUnknownMapBytes
	}
	return bytes
}

func (p *replayPipeline) installMemoryWake() {
	p.memoryWake.Store(true)
}

func (p *replayPipeline) retryMemory() {
	account := p.admission.budget
	p.acquisitionMu.Lock()
	if p.stoppedForShutdown() {
		p.acquisitionMu.Unlock()
		return
	}
	if p.phase.isActive() && p.memoryWaitKind != 0 {
		if !probeStandardReplayMemory(account, p.memoryWaitKind, p.memoryWaitBytes) {
			p.acquisitionMu.Unlock()
			return
		}
		p.memoryWaitKind = 0
		p.memoryWaitBytes = 0
	}
	if p.phase.isActive() && (p.phase.isApplying() || p.scheduleReadyDrainLocked()) {
		p.acquisitionMu.Unlock()
		return
	}
	if len(p.legacyMemoryWait) != 0 {
		candidate := p.legacyMemoryWait[0]
		if probeStandardReplayMemory(account, standardReplayMemoryWaitProcessing, candidate.required) {
			queue := p.legacyMemoryWait
			copy(queue, queue[1:])
			queue[len(queue)-1] = nil
			queue = queue[:len(queue)-1]
			if len(queue) == 0 {
				queue = nil
			}
			p.legacyMemoryWait = queue
			p.acquisitionMu.Unlock()
			p.retryStandardReplayLegacyMemory(candidate.ledger)
			return
		}
		p.acquisitionMu.Unlock()
		return
	}
	var retired []*inbound.Ledger
	if p.phase.isActive() && p.memoryFutureWait {
		retired = p.retryMemoryEntriesLocked()
	}
	ready := p.scheduleReadyDrainLocked()
	collectorRetry := p.phase.isActive() && p.memoryCollectorBlocked && !ready
	if head := p.entries[p.anchorSeq+1]; p.phase.isPivotReady() && head != nil && head.replayMemoryPending {
		collectorRetry = false
	}
	collectorPeer := p.memoryCollectorPeerHint
	p.acquisitionMu.Unlock()
	for _, ledger := range retired {
		p.host.retireAcquisitionStore(p.lifecycleContext(), ledger)
	}
	if collectorRetry {
		p.refill(collectorPeer)
	}
}

func (p *replayPipeline) retainsStandardReplayLegacyLocked(il *inbound.Ledger) bool {
	for _, wait := range p.legacyMemoryWait {
		if wait.ledger == il {
			return true
		}
	}
	return false
}

func (p *replayPipeline) retryStandardReplayLegacyMemory(il *inbound.Ledger) {
	if il == nil || p.stoppedForShutdown() {
		if il != nil {
			p.host.retireAcquisitionStore(p.lifecycleContext(), il)
		}
		return
	}
	h, _, _, err := il.Result()
	if err == nil && h != nil {
		// Return the retained acquisition to the bounded completion lane. A
		// memory wake runs on Router.Run and must not do cold verification.
		p.acquisitionMu.Lock()
		current := p.registry.Find(il.Hash())
		if current == nil {
			p.registry.Track(il)
		}
		p.acquisitionMu.Unlock()
		if current == nil || current == il {
			p.host.completeInboundLedgerReady(il)
			return
		}
	}
	p.acquisitionMu.Lock()
	retained := p.retainsStandardReplayLegacyLocked(il)
	p.acquisitionMu.Unlock()
	if !retained {
		if err != nil && p.logger != nil {
			hash := il.Hash()
			p.logger.Warn("deferred standard transaction replay result is no longer available",
				"seq", il.Seq(),
				"hash", fmt.Sprintf("%x", hash[:8]),
				"error", err,
			)
		}
		p.host.retireAcquisitionStore(p.lifecycleContext(), il)
	}
}

func probeStandardReplayMemory(account *shamap.AcquisitionBudget, kind standardReplayMemoryWaitKind, bytes uint64) bool {
	if account == nil || bytes == 0 {
		return true
	}
	var reserved bool
	switch kind {
	case standardReplayMemoryWaitHead:
		reserved = account.TryReserveReplayHead(bytes)
		if reserved {
			account.ReleaseReplayHead(bytes)
		}
	case standardReplayMemoryWaitProcessing:
		reserved = account.TryReserveReplayProcessing(bytes)
		if reserved {
			account.ReleaseReplayProcessing(bytes)
		}
	case standardReplayMemoryWaitFuture:
		reserved = account.TryReserveReplay(bytes)
		if reserved {
			account.ReleaseReplay(bytes)
		}
	}
	return reserved
}

func (p *replayPipeline) markMemoryWaitLocked(kind standardReplayMemoryWaitKind, bytes uint64) {
	if kind == standardReplayMemoryWaitFuture {
		p.memoryFutureWait = true
		return
	}
	if p.memoryWaitKind == kind &&
		p.memoryWaitBytes >= bytes {
		return
	}
	p.memoryWaitKind = kind
	p.memoryWaitBytes = bytes
}

func (p *replayPipeline) releaseEntryMemoryLocked(entry *standardReplayEntry) {
	if entry == nil {
		return
	}
	if entry.replayMemoryReleasePending {
		return
	}
	entry.replayMemoryReleasePending = true
	entry.replayMemoryPending = false
	entry.replayPayloadBytes = 0
	if entry.replayMemoryActive != 0 {
		return
	}
	entry.replayMemory.release()
	entry.replayMemoryReleasePending = false
}

func (p *replayPipeline) retainEntryMemoryLocked(entry *standardReplayEntry) bool {
	if entry == nil || entry.replayMemoryReleasePending {
		return false
	}
	entry.replayMemoryActive++
	return true
}

func (p *replayPipeline) blockEntryForMemoryLocked(
	entry *standardReplayEntry,
	h *header.LedgerHeader,
	il *inbound.Ledger,
	txMap *shamap.SHAMap,
	peerID uint64,
	now time.Time,
) (bool, bool, bool) {
	if entry == nil || h == nil {
		return false, false, false
	}
	entry.header = *h
	entry.txMap = txMap
	entry.durable = false
	entry.peerID = peerID
	entry.acquisition = il
	entry.readyAt = time.Time{}
	entry.replayPayloadBytes = standardReplayUnknownMapBytes
	entry.replayMemoryPending = true
	entry.resetAvailability()
	if p.logger != nil {
		p.logger.Warn("standard transaction replay entry is waiting for a bounded local memory estimate",
			"seq", entry.seq,
			"hash", fmt.Sprintf("%x", entry.hash[:8]),
			"peer", peerID,
			"configured_bytes", entry.replayMemory.bytes,
		)
	}
	p.markMemoryWaitLocked(standardReplayMemoryWaitFuture, standardReplayPreparedPayloadReserveBytes)
	p.updateHeadBlockLocked(now)
	return true, false, true
}
