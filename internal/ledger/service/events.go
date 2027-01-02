package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

const invalidTransactionIndex = ^uint32(0)

const maxLedgerPublicationGap uint32 = 100

const maxPublicationQueue = 1024

// LedgerAcceptedEvent contains information about an accepted ledger and its transactions
type LedgerAcceptedEvent struct {
	LedgerInfo         *LedgerInfo
	Ledger             *ledger.Ledger
	TransactionResults []TransactionResultEvent
}

// TransactionResultEvent contains transaction details for event broadcasting
type TransactionResultEvent struct {
	TxHash   [32]byte
	TxData   []byte
	Accepted *AcceptedTransaction

	// MetaData is the transaction metadata (nil if not available)
	MetaData []byte

	// Validated indicates if the transaction is in a validated ledger
	Validated bool

	LedgerIndex      uint32
	LedgerHash       [32]byte
	AffectedAccounts []string
}

type EventSink interface {
	// LedgerAccepted must not call Service.Stop synchronously.
	LedgerAccepted(event *LedgerAcceptedEvent) error
}

type EventSinkFunc func(event *LedgerAcceptedEvent) error

func (f EventSinkFunc) LedgerAccepted(event *LedgerAcceptedEvent) error {
	if f == nil {
		return nil
	}
	return f(event)
}

// SubmittedTxEvent carries the inputs the WebSocket transactions_proposed
// publisher needs from a SubmitTransaction call.
type SubmittedTxEvent struct {
	RawBlob          []byte
	TxHash           [32]byte
	AffectedAccounts []string
	CurrentLedger    uint32
	OwnerFunds       string
	Result           Result
}

// Result is a slim mirror of tx.ApplyResult — copied here so the RPC
// layer can consume the event without importing internal/tx.
type Result struct {
	Code    int
	Name    string
	Message string
	Applied bool
}

// SubmittedTxCallback runs on the publication worker. It must return promptly
// and must not call Service.Stop synchronously.
type SubmittedTxCallback func(SubmittedTxEvent)

// ServerStatusCallback runs on the publication worker. It must return promptly
// and must not call Service.Stop synchronously.
type ServerStatusCallback func(mode *string)

// ServerStatusPublication delivers a status snapshot captured when its
// triggering state changes.
type ServerStatusPublication func()

type publicationEvent struct {
	ledger         *LedgerAcceptedEvent
	submitted      *SubmittedTxEvent
	serverStatus   bool
	serverSnapshot ServerStatusPublication
}

// Errors reports fatal publication failures that require runtime shutdown.
func (s *Service) Errors() <-chan error {
	return s.eventPublisher.publicationErrors
}

func (s *Service) SetEventSink(sink EventSink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventPublisher.setEventSink(sink)
}

func (p *eventPublisher) setEventSink(sink EventSink) {
	p.subscriberMu.Lock()
	defer p.subscriberMu.Unlock()
	p.eventSink = sink
}

func (p *eventPublisher) hasEventSink() bool {
	p.subscriberMu.RLock()
	defer p.subscriberMu.RUnlock()
	return p.eventSink != nil
}

func (p *eventPublisher) setSubmittedTxCallback(fn SubmittedTxCallback) {
	p.subscriberMu.Lock()
	defer p.subscriberMu.Unlock()
	p.submittedTxCallback = fn
}

func (p *eventPublisher) setSubmittedTxWanted(wanted func() bool) {
	p.subscriberMu.Lock()
	defer p.subscriberMu.Unlock()
	p.submittedTxWanted = wanted
}

func (p *eventPublisher) wantsSubmittedTx() bool {
	p.subscriberMu.RLock()
	callback, wanted := p.submittedTxCallback, p.submittedTxWanted
	p.subscriberMu.RUnlock()
	return callback != nil && (wanted == nil || wanted())
}

func (p *eventPublisher) setServerStatusCallback(fn ServerStatusCallback) {
	p.subscriberMu.Lock()
	defer p.subscriberMu.Unlock()
	p.serverStatusCallback = fn
}

// dispatchLedgerEvent enqueues accepted ledgers for FIFO, single-threaded
// delivery. Admission is bounded and fails closed on overload.
func (s *Service) dispatchLedgerEvent(event *LedgerAcceptedEvent) {
	s.eventPublisher.dispatchLedgerEvent(event)
}

func (p *eventPublisher) dispatchLedgerEvent(event *LedgerAcceptedEvent) {
	if event == nil {
		return
	}
	p.ledgerEventMu.Lock()
	if p.ledgerEventStopping {
		p.ledgerEventMu.Unlock()
		return
	}
	startDispatcher := p.startLedgerEventDispatcherLocked()
	if startDispatcher {
		go p.runLedgerEventDispatcher()
	}
	ready := p.ledgerEventsReadyToQueueLocked(event)
	for _, ledgerEvent := range ready {
		if !p.enqueuePublicationLocked(publicationEvent{ledger: ledgerEvent}) {
			break
		}
	}
	p.ledgerEventMu.Unlock()
}

func (p *eventPublisher) dispatchSubmittedTxEvent(event SubmittedTxEvent) {
	p.ledgerEventMu.Lock()
	if p.ledgerEventStopping {
		p.ledgerEventMu.Unlock()
		return
	}
	startDispatcher := p.startLedgerEventDispatcherLocked()
	if startDispatcher {
		go p.runLedgerEventDispatcher()
	}
	copy := event
	p.enqueuePublicationLocked(publicationEvent{submitted: &copy})
	p.ledgerEventMu.Unlock()
}

func (p *eventPublisher) dispatchServerStatusEvent() bool {
	p.ledgerEventMu.Lock()
	defer p.ledgerEventMu.Unlock()
	if p.ledgerEventStopping || p.publicationFailed {
		return false
	}
	startDispatcher := p.startLedgerEventDispatcherLocked()
	if startDispatcher {
		go p.runLedgerEventDispatcher()
	}
	if p.serverStatusQueued {
		return true
	}
	if !p.enqueuePublicationLocked(publicationEvent{serverStatus: true}) {
		return false
	}
	p.serverStatusQueued = true
	return true
}

func (p *eventPublisher) dispatchServerStatusPublication(publication ServerStatusPublication) bool {
	p.ledgerEventMu.Lock()
	defer p.ledgerEventMu.Unlock()
	if p.ledgerEventStopping || p.publicationFailed {
		return false
	}
	if publication == nil {
		return true
	}
	startDispatcher := p.startLedgerEventDispatcherLocked()
	if startDispatcher {
		go p.runLedgerEventDispatcher()
	}
	return p.enqueuePublicationLocked(publicationEvent{serverSnapshot: publication})
}

func (p *eventPublisher) enqueuePublicationLocked(event publicationEvent) bool {
	p.ensurePublicationQueueLocked()
	if p.ledgerEventStopping || p.publicationFailed {
		return false
	}
	if len(p.publicationQueue) >= p.publicationLimit {
		p.failPublicationLocked(fmt.Errorf("publication queue exceeded capacity %d", p.publicationLimit))
		return false
	}
	p.publicationQueue = append(p.publicationQueue, event)
	select {
	case p.ledgerEventWake <- struct{}{}:
	default:
	}
	return true
}

// waitPublicationRoom holds a submission back while half of the queue is taken.
// The other half stays free for ledger and status events. A held retry can wait
// here under the consensus lock, so an event callback must never take that lock.
func (p *eventPublisher) waitPublicationRoom(ctx context.Context) error {
	for {
		p.ledgerEventMu.Lock()
		if p.publicationRoomLocked() {
			p.ledgerEventMu.Unlock()
			return nil
		}
		if p.publicationRoom == nil {
			p.publicationRoom = make(chan struct{})
		}
		room := p.publicationRoom
		p.ledgerEventMu.Unlock()
		select {
		case <-room:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *eventPublisher) publicationRoomLocked() bool {
	p.ensurePublicationQueueLocked()
	return p.publicationFailed || len(p.publicationQueue) <= p.publicationLimit/2
}

func (p *eventPublisher) signalPublicationRoomLocked() {
	if p.publicationRoom != nil && p.publicationRoomLocked() {
		close(p.publicationRoom)
		p.publicationRoom = nil
	}
}

func (p *eventPublisher) failPublicationLocked(err error) {
	p.publicationFailed = true
	p.signalPublicationRoomLocked()
	p.publicationFailureOnce.Do(func() {
		select {
		case p.publicationErrors <- err:
		default:
		}
	})
}

func (p *eventPublisher) ensurePublicationQueueLocked() {
	if p.publicationLimit <= 0 {
		p.publicationLimit = maxPublicationQueue
	}
	if p.publicationErrors == nil {
		p.publicationErrors = make(chan error, 1)
	}
}

func (p *eventPublisher) startLedgerEventDispatcherLocked() bool {
	if p.ledgerEventStarted || p.ledgerEventStopping {
		return false
	}
	p.ledgerEventWake = make(chan struct{}, 1)
	p.ensurePublicationQueueLocked()
	p.ledgerEventStarted = true
	p.ledgerEventWG.Add(1)
	return true
}

func (p *eventPublisher) start() {
	p.ledgerEventMu.Lock()
	startDispatcher := p.startLedgerEventDispatcherLocked()
	p.ledgerEventMu.Unlock()
	if startDispatcher {
		go p.runLedgerEventDispatcher()
	}
}

func (p *eventPublisher) stop() {
	p.ledgerEventMu.Lock()
	started := p.ledgerEventStarted
	if !p.ledgerEventStopping {
		p.ledgerEventStopping = true
		if started {
			select {
			case p.ledgerEventWake <- struct{}{}:
			default:
			}
		}
	}
	p.ledgerEventMu.Unlock()
	if started {
		p.ledgerEventWG.Wait()
	}
}

func (p *eventPublisher) ledgerEventsReadyToQueueLocked(event *LedgerAcceptedEvent) []*LedgerAcceptedEvent {
	if event.Ledger == nil || !event.Ledger.IsValidated() {
		return []*LedgerAcceptedEvent{event}
	}

	seq := event.Ledger.Sequence()
	hash := event.Ledger.Hash()
	if !p.ledgerEventHaveFrontier {
		p.ledgerEventHaveFrontier = true
		p.ledgerEventFrontierSeq = seq
		p.ledgerEventFrontierHash = hash
		p.pruneLedgerEventCandidatesLocked(seq)
		return []*LedgerAcceptedEvent{event}
	}
	if seq <= p.ledgerEventFrontierSeq {
		return nil
	}
	if seq-p.ledgerEventFrontierSeq > maxLedgerPublicationGap {
		p.ledgerEventFrontierSeq = seq
		p.ledgerEventFrontierHash = hash
		p.pruneLedgerEventCandidatesLocked(seq)
		return []*LedgerAcceptedEvent{event}
	}

	p.ledgerEventCandidates[seq] = event
	ready := make([]*LedgerAcceptedEvent, 0, len(p.ledgerEventCandidates))
	for p.ledgerEventFrontierSeq != ^uint32(0) {
		nextSeq := p.ledgerEventFrontierSeq + 1
		next, ok := p.ledgerEventCandidates[nextSeq]
		if !ok || next.Ledger.ParentHash() != p.ledgerEventFrontierHash {
			break
		}
		delete(p.ledgerEventCandidates, nextSeq)
		ready = append(ready, next)
		p.ledgerEventFrontierSeq = nextSeq
		p.ledgerEventFrontierHash = next.Ledger.Hash()
	}
	return ready
}

func (p *eventPublisher) nextLedgerEventSeq() (uint32, bool) {
	p.ledgerEventMu.Lock()
	defer p.ledgerEventMu.Unlock()
	return p.ledgerEventFrontierSeq + 1, p.ledgerEventHaveFrontier
}

func (s *Service) HasLedgerPublicationGap() bool {
	s.ledgerEventMu.Lock()
	defer s.ledgerEventMu.Unlock()
	return !s.ledgerEventStopping && !s.publicationFailed && len(s.ledgerEventCandidates) != 0
}

// RetryLedgerPublication resumes a walk interrupted after the history write
// committed. It returns the ledger needed to resume, or a zero sequence.
func (s *Service) RetryLedgerPublication(ctx context.Context) (uint32, [32]byte) {
	workCtx, cancel := s.ledgerWorkContext(ctx)
	defer cancel()
	release, err := s.acquireLedgerWork(workCtx)
	if err != nil {
		return 0, [32]byte{}
	}
	defer release()
	return s.publishHeldLedgers(workCtx)
}

func (s *Service) publishHeldLedgers(ctx context.Context) (uint32, [32]byte) {
	tip := s.GetValidatedLedger()
	var previous uint32
	for tip != nil && ctx.Err() == nil && !s.ReplayBlocked() {
		seq, ok := s.nextLedgerEventSeq()
		if !ok || seq <= previous || seq >= tip.Sequence() {
			break
		}
		previous = seq
		// The publication window fits in the tip's rolling skip list. If
		// its backing nodes are missing, repair the proof before the gap.
		hash, found, err := tip.HashOfSeqContext(ctx, seq)
		if canonicalProofUnavailable(err) {
			s.historyComponent.mu.RLock()
			repaired := s.persistedLedgers[tip.Hash()]
			s.historyComponent.mu.RUnlock()
			if repaired != nil && repaired != tip {
				hash, found, err = repaired.HashOfSeqContext(ctx, seq)
			}
		}
		if canonicalProofUnavailable(err) && s.GetValidatedLedger() == tip {
			return tip.Sequence(), tip.Hash()
		}
		if err == nil && found && hash != ([32]byte{}) {
			err = s.publishHeldLedger(ctx, tip, seq, hash)
			if errors.Is(err, svcerr.ErrLedgerNotFound) || isUnavailableSHAMapNode(err) {
				if next, ok := s.nextLedgerEventSeq(); ok && next == seq && s.GetValidatedLedger() == tip {
					return seq, hash
				}
				break
			}
		}
		if err != nil && ctx.Err() == nil {
			s.logger.Error("failed to publish held ledger", "seq", seq, "error", err)
		}
	}
	return 0, [32]byte{}
}

func (s *Service) publishHeldLedger(ctx context.Context, tip *ledger.Ledger, seq uint32, hash [32]byte) error {
	s.mu.RLock()
	s.historyComponent.mu.RLock()
	held := s.ledgerHistory[seq]
	if held == nil || held.Hash() != hash {
		held = s.validationCandidates[seq]
	}
	pending := s.pendingValidation[hash]
	s.historyComponent.mu.RUnlock()
	s.mu.RUnlock()

	// Generic acquisitions and evicted ledgers may only be indexed by hash.
	stored := held == nil || held.Hash() != hash
	var err error
	if stored {
		held, err = s.storedLedgerByHash(ctx, hash)
		if err != nil {
			return err
		}
		if held.Sequence() != seq || held.Hash() != hash {
			return fmt.Errorf("stored ledger does not match canonical ledger %d", seq)
		}
		if err := s.VerifyDetachedLedger(ctx, held); err != nil {
			return err
		}
	}
	var staged *stagedTransactionResults
	if stored || pending == nil {
		staged, err = stageTransactionResultsContext(ctx, held, seq, hash)
		if err != nil {
			return err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyComponent.mu.Lock()
	defer s.historyComponent.mu.Unlock()
	next, ok := s.nextLedgerEventSeq()
	if s.validatedLedger != tip || !ok || next != seq || s.ReplayBlocked() {
		return nil
	}
	if !held.IsValidated() {
		if err := held.SetValidated(); err != nil {
			return err
		}
	}
	if stored {
		if old := s.ledgerHistory[seq]; old != nil && old.Hash() != hash {
			s.unindexLedgerTxsLocked(seq)
			s.invalidateCompleteLedgerHash(seq, old.Hash())
		}
		s.putHistoryLocked(held)
		s.commitTransactionResultsLocked(staged)
	}
	event := s.validatedLedgerEventLocked(held)
	if staged != nil || event != pending {
		if staged != nil {
			event.TransactionResults = staged.results
		} else {
			event.TransactionResults = pending.TransactionResults
		}
		for i := range event.TransactionResults {
			event.TransactionResults[i].Validated = true
		}
	}
	s.enqueueValidatedHistoryPersist(held)
	s.dispatchLedgerEvent(event)
	return nil
}

func (p *eventPublisher) pruneLedgerEventCandidatesLocked(frontier uint32) {
	for seq := range p.ledgerEventCandidates {
		if seq <= frontier {
			delete(p.ledgerEventCandidates, seq)
		}
	}
}

// runLedgerEventDispatcher is the single consumer that delivers accepted-ledger
// events in FIFO order. It drains the queue on Stop before exiting so a shutdown
// doesn't drop already-queued stream events.
func (p *eventPublisher) runLedgerEventDispatcher() {
	defer p.ledgerEventWG.Done()
	for {
		<-p.ledgerEventWake
		for {
			p.ledgerEventMu.Lock()
			if len(p.publicationQueue) != 0 {
				ev := p.publicationQueue[0]
				p.publicationQueue[0] = publicationEvent{}
				p.publicationQueue = p.publicationQueue[1:]
				p.signalPublicationRoomLocked()
				if ev.serverStatus {
					p.serverStatusQueued = false
				}
				p.ledgerEventMu.Unlock()
				if err := p.deliverPublication(ev); err != nil {
					p.ledgerEventMu.Lock()
					p.publicationQueue = nil
					p.failPublicationLocked(err)
					p.ledgerEventMu.Unlock()
					return
				}
				continue
			}
			stopping := p.ledgerEventStopping
			p.ledgerEventMu.Unlock()
			if stopping {
				return
			}
			break
		}
	}
}

func (p *eventPublisher) deliverPublication(event publicationEvent) error {
	if event.submitted != nil {
		p.subscriberMu.RLock()
		callback := p.submittedTxCallback
		p.subscriberMu.RUnlock()
		if callback != nil {
			callback(*event.submitted)
		}
		return nil
	}
	if event.ledger != nil {
		return p.deliverLedgerEvent(event.ledger)
	}
	if event.serverSnapshot != nil {
		event.serverSnapshot()
		return nil
	}
	if event.serverStatus {
		p.subscriberMu.RLock()
		callback := p.serverStatusCallback
		p.subscriberMu.RUnlock()
		if callback != nil {
			callback(nil)
		}
	}
	return nil
}

// deliverLedgerEvent advances the published frontier at the ordered delivery
// boundary, then invokes the current callback outside the lock.
func (p *eventPublisher) deliverLedgerEvent(event *LedgerAcceptedEvent) error {
	s := p.service
	var (
		advanced     bool
		previousHave bool
		previousSeq  uint32
		sequence     uint32
	)
	s.mu.Lock()
	if event.Ledger != nil && event.Ledger.IsValidated() {
		sequence = event.Ledger.Sequence()
		if !s.havePublished || sequence > s.publishedLedgerSeq {
			advanced = true
			previousHave = s.havePublished
			previousSeq = s.publishedLedgerSeq
			s.publishedLedgerSeq = sequence
			s.havePublished = true
		}
	}
	s.mu.Unlock()
	p.subscriberMu.RLock()
	sink := p.eventSink
	p.subscriberMu.RUnlock()
	if sink == nil {
		return nil
	}
	if err := sink.LedgerAccepted(event); err != nil {
		if advanced {
			s.mu.Lock()
			if s.havePublished && s.publishedLedgerSeq == sequence {
				s.havePublished = previousHave
				s.publishedLedgerSeq = previousSeq
			}
			s.mu.Unlock()
		}
		return fmt.Errorf("publish ledger event: %w", err)
	}
	return nil
}

// SetSubmittedTxCallback registers the proposed-transaction sink. Pass nil to
// unwire. The callback contract is documented on SubmittedTxCallback.
func (s *Service) SetSubmittedTxCallback(fn SubmittedTxCallback) {
	s.eventPublisher.setSubmittedTxCallback(fn)
}

// SetSubmittedTxWanted registers a check that skips proposed transactions while
// nobody listens to them. Without it every one is published.
func (s *Service) SetSubmittedTxWanted(wanted func() bool) {
	s.eventPublisher.setSubmittedTxWanted(wanted)
}

// SetServerStatusCallback registers the callback used to sample and publish
// the current server status. Pass nil to unwire.
func (s *Service) SetServerStatusCallback(fn ServerStatusCallback) {
	s.eventPublisher.setServerStatusCallback(fn)
}

// SignalServerStatus samples status on the publication worker, so callers may
// signal while holding ledger locks. Pending signals coalesce.
func (s *Service) SignalServerStatus() bool {
	return s.eventPublisher.dispatchServerStatusEvent()
}

// SignalServerStatusPublication queues a captured status snapshot. Captured
// publications do not coalesce because subscribers must observe state changes
// in trigger order.
func (s *Service) SignalServerStatusPublication(publication ServerStatusPublication) bool {
	return s.eventPublisher.dispatchServerStatusPublication(publication)
}

type TransactionRouter interface {
	TransactionKnownBad(hash [32]byte) bool
	MarkTransactionBad(hash [32]byte)
	RelaySubmittedTransaction(hash [32]byte, blob []byte, queued bool) bool
}

func (s *Service) SetTransactionRouter(router TransactionRouter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txRouter = router
}

// SetTxRelay registers the per-tx broadcast handler invoked synchronously by
// ledger transitions. The handler must not block or call back into Service.
// Pass nil to unwire.
func (s *Service) SetTxRelay(fn func(hash [32]byte, blob []byte)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txRelay = fn
}

// SetOnValidatedLedger registers a handler invoked after the validated tip
// advances and the service lock has been released. Pass nil to unwire.
func (s *Service) SetOnValidatedLedger(handler func(seq uint32, hash, parentHash [32]byte)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onValidatedLedger = handler
}

// SetAmendmentCallbacks wires the validation-time UNL check and the
// post-publication notification for an amendment block.
func (s *Service) SetAmendmentCallbacks(isUNLBlocked func() bool, onBlocked func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.isUNLBlocked = isUNLBlocked
	s.onAmendmentBlocked = onBlocked
}

func (s *Service) amendmentUNLBlocked() bool {
	s.mu.RLock()
	check := s.isUNLBlocked
	s.mu.RUnlock()
	return s.amendmentTable != nil && check != nil && check()
}

type validatedLedgerNotification struct {
	handler    func(seq uint32, hash, parentHash [32]byte)
	seq        uint32
	hash       [32]byte
	parentHash [32]byte
}

// Caller must hold s.mu for writing and invoke notify only after unlocking.
func (s *Service) validatedLedgerNotificationLocked(previous *ledger.Ledger) validatedLedgerNotification {
	if s.onValidatedLedger == nil || s.validatedLedger == nil {
		return validatedLedgerNotification{}
	}
	if previous != nil && (s.validatedLedger.Sequence() < previous.Sequence() ||
		(s.validatedLedger.Sequence() == previous.Sequence() && s.validatedLedger.Hash() == previous.Hash())) {
		return validatedLedgerNotification{}
	}
	return validatedLedgerNotification{
		handler:    s.onValidatedLedger,
		seq:        s.validatedLedger.Sequence(),
		hash:       s.validatedLedger.Hash(),
		parentHash: s.validatedLedger.ParentHash(),
	}
}

func (n validatedLedgerNotification) notify() {
	if n.handler != nil {
		n.handler(n.seq, n.hash, n.parentHash)
	}
}

type transactionResultSource interface {
	IsValidated() bool
	ForEachTransactionContext(context.Context, func(txHash [32]byte, txData []byte) bool) error
}

func (s *Service) recordFeatureActivations(staged *stagedTransactionResults) func() {
	if s.amendmentTable == nil || staged == nil || len(staged.activations) == 0 {
		return nil
	}
	s.amendmentTable.RecordFeatureActivations(staged.activations)
	for _, id := range staged.activations {
		if !s.amendmentTable.IsSupported(id) {
			return s.onAmendmentBlocked
		}
	}
	return nil
}

type stagedTransactionResults struct {
	activations      [][32]byte
	results          []TransactionResultEvent
	positions        map[[32]byte]uint32
	missingPositions [][32]byte
	ledgerSeq        uint32
}

// collectTransactionResultsLocked gathers per-tx results and updates the
// history component's transaction indexes. Caller holds historyComponent.mu.
func (s *Service) collectTransactionResultsLocked(l transactionResultSource, ledgerSeq uint32, ledgerHash [32]byte) ([]TransactionResultEvent, error) {
	staged, err := stageTransactionResults(l, ledgerSeq, ledgerHash)
	if err != nil {
		return nil, err
	}
	s.commitTransactionResultsLocked(staged)
	return staged.results, nil
}

func stageTransactionResults(l transactionResultSource, ledgerSeq uint32, ledgerHash [32]byte) (*stagedTransactionResults, error) {
	return stageTransactionResultsContext(context.Background(), l, ledgerSeq, ledgerHash)
}

func stageTransactionResultsContext(ctx context.Context, l transactionResultSource, ledgerSeq uint32, ledgerHash [32]byte) (*stagedTransactionResults, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	staged := &stagedTransactionResults{
		positions: make(map[[32]byte]uint32),
		ledgerSeq: ledgerSeq,
	}
	var results []TransactionResultEvent
	validated := l.IsValidated()

	if err := l.ForEachTransactionContext(ctx, func(txHash [32]byte, txData []byte) bool {
		if err := ctx.Err(); err != nil {
			return false
		}
		accepted := ParseAcceptedTransaction(txData)
		if err := ctx.Err(); err != nil {
			return false
		}
		result := TransactionResultEvent{
			TxHash:      txHash,
			TxData:      accepted.Raw(),
			Accepted:    accepted,
			Validated:   validated,
			LedgerIndex: ledgerSeq,
			LedgerHash:  ledgerHash,
		}
		result.AffectedAccounts = accepted.AffectedAccounts()
		if err := ctx.Err(); err != nil {
			return false
		}

		if id, ok := accepted.amendmentActivation(); ok {
			staged.activations = append(staged.activations, id)
		}

		if txIndex, ok := accepted.TransactionIndex(); ok {
			staged.positions[txHash] = txIndex
		} else {
			staged.missingPositions = append(staged.missingPositions, txHash)
		}

		results = append(results, result)
		return true
	}); err != nil {
		return nil, fmt.Errorf("walk ledger transactions: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(results, func(i, j int) bool {
		left, leftOK := staged.positions[results[i].TxHash]
		right, rightOK := staged.positions[results[j].TxHash]
		switch {
		case leftOK && rightOK:
			return left < right
		case leftOK:
			return true
		default:
			return false
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	staged.results = results
	return staged, nil
}

func (s *Service) commitTransactionResultsLocked(staged *stagedTransactionResults) {
	if staged == nil {
		return
	}
	seq := staged.ledgerSeq
	if hashes := s.txHashesBySeq[seq]; hashes != nil {
		s.txHashesBySeq[seq] = slices.DeleteFunc(hashes, func(hash [32]byte) bool {
			owner, ok := s.txIndex[hash]
			return !ok || owner != seq
		})
	} else if len(staged.results) > 0 {
		s.txHashesBySeq[seq] = make([][32]byte, 0, len(staged.results))
	}
	for _, result := range staged.results {
		s.indexTxLocked(result.TxHash, seq)
	}
	for txHash, txIndex := range staged.positions {
		s.txPositionIndex[txHash] = txIndex
	}
	for _, txHash := range staged.missingPositions {
		delete(s.txPositionIndex, txHash)
	}
}

// extractAffectedAccounts returns the accounts named by the final state of each
// affected ledger node.
func affectedAccountsFromMetadata(metaJSON map[string]any) []string {
	seen := make(map[string]struct{})
	add := func(account string) {
		if account != "" {
			seen[account] = struct{}{}
		}
	}

	nodes, _ := metaJSON["AffectedNodes"].([]any)
	for _, rawNode := range nodes {
		node, _ := rawNode.(map[string]any)
		var fields map[string]any
		if created, ok := node["CreatedNode"].(map[string]any); ok {
			fields, _ = created["NewFields"].(map[string]any)
		} else if modified, ok := node["ModifiedNode"].(map[string]any); ok {
			fields, _ = modified["FinalFields"].(map[string]any)
		} else if deleted, ok := node["DeletedNode"].(map[string]any); ok {
			fields, _ = deleted["FinalFields"].(map[string]any)
		}
		for name, value := range fields {
			field, fieldErr := definitions.Get().FieldInstanceByName(name)
			if fieldErr == nil && field.Type == "AccountID" {
				account, _ := value.(string)
				add(account)
				continue
			}
			switch name {
			case "LowLimit", "HighLimit", "TakerPays", "TakerGets":
				amount, ok := value.(map[string]any)
				if !ok {
					continue
				}
				if idText, _ := amount["mpt_issuance_id"].(string); idText != "" {
					if id, decodeErr := mptutil.DecodeID(idText); decodeErr == nil {
						add(state.EncodeAccountIDSafe(mptutil.Issuer(id)))
					}
					continue
				}
				issuer, _ := amount["issuer"].(string)
				if issuer == "" {
					issuer, _ = amount["Issuer"].(string)
				}
				add(issuer)
			case "MPTokenIssuanceID":
				idText, _ := value.(string)
				id, decodeErr := mptutil.DecodeID(idText)
				if decodeErr == nil {
					add(state.EncodeAccountIDSafe(mptutil.Issuer(id)))
				}
			}
		}
	}

	accounts := make([]string, 0, len(seen))
	for acc := range seen {
		accounts = append(accounts, acc)
	}
	sort.Strings(accounts)
	return accounts
}

func extractMentionedAccounts(rawSTTx []byte) []string {
	if len(rawSTTx) == 0 {
		return nil
	}
	txJSON, err := binarycodec.DecodeBytesAllowOverCap(rawSTTx)
	if err != nil {
		return nil
	}

	seen := make(map[string]struct{})
	add := func(account string) {
		if account != "" {
			seen[account] = struct{}{}
		}
	}
	for name, value := range txJSON {
		field, fieldErr := definitions.Get().FieldInstanceByName(name)
		if fieldErr != nil {
			continue
		}
		switch field.Type {
		case "AccountID":
			account, _ := value.(string)
			add(account)
		case "Amount":
			amount, ok := value.(map[string]any)
			if !ok {
				continue
			}
			issuer, _ := amount["issuer"].(string)
			if issuer == "" {
				issuer, _ = amount["Issuer"].(string)
			}
			if issuer != "" {
				add(issuer)
				continue
			}
			issuanceID, _ := amount["mpt_issuance_id"].(string)
			if issuanceID == "" {
				issuanceID, _ = amount["MPTokenIssuanceID"].(string)
			}
			if id, decodeErr := mptutil.DecodeID(issuanceID); decodeErr == nil {
				add(state.EncodeAccountIDSafe(mptutil.Issuer(id)))
			}
		}
	}

	accounts := make([]string, 0, len(seen))
	for account := range seen {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	return accounts
}

func proposedOwnerFunds(rawSTTx []byte, view *ledger.Ledger) (string, bool, error) {
	if len(rawSTTx) == 0 || view == nil {
		return "", false, nil
	}
	txJSON, err := binarycodec.DecodeBytesAllowOverCap(rawSTTx)
	if err != nil {
		return "", false, fmt.Errorf("decode proposed transaction: %w", err)
	}
	if txJSON["TransactionType"] != "OfferCreate" {
		return "", false, nil
	}
	account, _ := txJSON["Account"].(string)
	if account == "" {
		return "", false, nil
	}
	encodedAmount, err := json.Marshal(txJSON["TakerGets"])
	if err != nil {
		return "", false, nil
	}
	amount, err := state.AmountFromJSON(encodedAmount)
	if err != nil {
		return "", false, nil
	}

	_, accountBytes, err := addresscodec.DecodeClassicAddressToAccountID(account)
	if err != nil || len(accountBytes) != 20 {
		return "", false, nil
	}
	var accountID [20]byte
	copy(accountID[:], accountBytes)

	if amount.IsMPT() {
		id, decodeErr := mptutil.DecodeID(amount.MPTIssuanceID())
		if decodeErr != nil || accountID == mptutil.Issuer(id) {
			return "", false, nil
		}
		funds, result := mptutil.Funds(view, id, accountID, false)
		switch result {
		case ter.TesSUCCESS:
		case ter.TecOBJECT_NOT_FOUND, ter.TecNO_AUTH:
			funds = 0
		default:
			return "", true, fmt.Errorf("proposed owner funds: MPT funds failed: %s", result)
		}
		return state.NewMPTAmountWithIssuanceID(funds, "", amount.MPTIssuanceID()).Value(), true, nil
	}
	if !amount.IsNative() && amount.Issuer == account {
		return "", false, nil
	}
	fees := drops.Fees{}
	if amount.IsNative() {
		fees, err = FeesFromLedgerStrict(context.Background(), view)
		if err != nil {
			return "", true, fmt.Errorf("proposed owner funds: read fees: %w", err)
		}
	}
	funds, err := txcore.AccountFundsNoFreezeStrict(view, accountID, amount, fees)
	if err != nil {
		return "", true, err
	}
	return funds.Value(), true, nil
}
