package adaptor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
)

// A replay response keeps its wire reservation until the worker has prepared
// it and Router.Run has applied the result. One queued frame plus one frame in
// the worker is enough to absorb a scheduling handoff without allowing replay
// traffic to become a second unbounded ingress queue.
const replayResponseQueueDepth = 1

type replayResponseJob struct {
	msg        *peermanagement.InboundMessage
	generation uint64
}

type replayResponseResult struct {
	job       replayResponseJob
	expected  *inbound.ReplayDelta
	response  *message.ReplayDeltaResponse
	prepared  *inbound.PreparedReplayResponse
	verifyErr error
}

func (r *replayResponseResult) release() {
	if r == nil {
		return
	}
	if r.prepared != nil {
		r.prepared.Release()
		r.prepared = nil
	}
	if r.job.msg != nil {
		_ = r.job.msg.Close()
		r.job.msg = nil
	}
}

type replayResponseWorker struct {
	ctx        context.Context
	cancel     context.CancelFunc
	jobs       chan replayResponseJob
	resultCh   chan replayResponseResult
	capacityCh chan struct{}
	done       chan struct{}

	mu      sync.Mutex
	stopped bool
}

func newReplayResponseWorker(ctx context.Context, coordinator *catchupReplayCoordinator) *replayResponseWorker {
	ctx, cancel := context.WithCancel(ctx)
	w := &replayResponseWorker{
		ctx: ctx, cancel: cancel,
		jobs:       make(chan replayResponseJob, replayResponseQueueDepth),
		resultCh:   make(chan replayResponseResult),
		capacityCh: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	go w.run(coordinator)
	return w
}

func (w *replayResponseWorker) stop() {
	w.mu.Lock()
	if !w.stopped {
		w.stopped = true
		w.cancel()
		close(w.jobs)
	}
	w.mu.Unlock()
	<-w.done
	for job := range w.jobs {
		_ = job.msg.Close()
	}
}

func (w *replayResponseWorker) resultsChannel() <-chan replayResponseResult {
	if w == nil {
		return nil
	}
	return w.resultCh
}

func (w *replayResponseWorker) canAccept() bool {
	return w == nil || w.ctx.Err() == nil && len(w.jobs) < cap(w.jobs)
}

func (w *replayResponseWorker) capacityWake() <-chan struct{} {
	if w == nil {
		return nil
	}
	return w.capacityCh
}

func (w *replayResponseWorker) submit(job replayResponseJob) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil {
		return false
	}
	select {
	case w.jobs <- job:
		return true
	default:
		return false
	}
}

func (w *replayResponseWorker) run(c *catchupReplayCoordinator) {
	defer close(w.done)
	defer close(w.resultCh)
	for {
		select {
		case <-w.ctx.Done():
			return
		case job, ok := <-w.jobs:
			if !ok {
				return
			}
			select {
			case w.capacityCh <- struct{}{}:
			default:
			}
			result := c.prepareReplayResponse(w.ctx, job, true)
			select {
			case w.resultCh <- result:
			case <-w.ctx.Done():
				result.release()
				return
			}
		}
	}
}

func (c *catchupReplayCoordinator) prepareReplayResponse(ctx context.Context, job replayResponseJob, wait bool) replayResponseResult {
	result := replayResponseResult{job: job}
	frame, err := message.InspectReplayDelta(job.msg.Payload)
	if err != nil {
		result.verifyErr = err
		c.selectReplayResponseCharge(job.msg, nil, err)
		return result
	}
	resp := &frame.Response
	result.response = resp
	if hash, ok := inbound.ToHash32(resp.LedgerHash); ok {
		result.expected = c.replayer.FindAt(hash, job.generation)
	}

	var shared, local <-chan struct{}
	for {
		prepared, verifyErr := c.replayer.PrepareReplayFrame(ctx, frame)
		if !errors.Is(verifyErr, inbound.ErrReplayMemory) {
			result.prepared = prepared
			result.verifyErr = verifyErr
			c.selectReplayResponseCharge(job.msg, resp, verifyErr)
			return result
		}
		var pressure *inbound.ReplayMemoryError
		if !wait || errors.As(verifyErr, &pressure) && pressure.Capacity > 0 && pressure.Required > pressure.Capacity {
			result.verifyErr = verifyErr
			return result
		}
		if shared != nil || local != nil {
			select {
			case <-ctx.Done():
				result.verifyErr = ctx.Err()
				return result
			case <-shared:
			case <-local:
			}
		}
		// Subscribe before retrying so a racing release is visible.
		shared, local = c.replayResponseMemoryChannels()
		if shared == nil && local == nil {
			result.verifyErr = verifyErr
			return result
		}
	}
}

func (c *catchupReplayCoordinator) replayResponseMemoryChannels() (<-chan struct{}, <-chan struct{}) {
	if c == nil {
		return nil, nil
	}
	c.acquisitionWorkMu.RLock()
	defer c.acquisitionWorkMu.RUnlock()
	budget := c.acquisitionMemory
	if budget == nil {
		return nil, nil
	}
	return budget.Changed(), budget.LocalChanged()
}

func (c *catchupReplayCoordinator) selectReplayResponseCharge(msg *peermanagement.InboundMessage, resp *message.ReplayDeltaResponse, err error) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return
	case resp != nil && resp.HasError():
		if !msg.SelectPeerCharge(resource.FeeInvalidData(), "replay-delta-verify") && c.acquisition != nil {
			c.acquisition.IncPeerBadData(uint64(msg.PeerID), "replay-delta-verify")
		}
	case resp == nil || errors.Is(err, inbound.ErrReplayMalformed):
		if !msg.SelectPeerCharge(resource.FeeMalformedData(), "replay_delta_response malformed") && c.acquisition != nil {
			c.acquisition.IncPeerBadData(uint64(msg.PeerID), "replay-delta-malformed")
		}
	}
}

func (r *Router) startReplayResponseWorker(ctx context.Context) *replayResponseWorker {
	if r == nil || r.catchupReplay == nil {
		return nil
	}
	worker := newReplayResponseWorker(ctx, r.catchupReplay)
	r.lifecycleMu.Lock()
	r.replayResponseWork = worker
	r.lifecycleMu.Unlock()
	return worker
}

func (r *Router) stopReplayResponseWorker(worker *replayResponseWorker) {
	if worker == nil {
		return
	}
	worker.stop()
	r.lifecycleMu.Lock()
	if r.replayResponseWork == worker {
		r.replayResponseWork = nil
	}
	r.lifecycleMu.Unlock()
}

// submitReplayDeltaResponse takes ownership only when the bounded worker
// accepted the message. Before Router.Run starts, preserve the synchronous
// direct-dispatch behavior used by focused tests and standalone callers.
func (r *Router) submitReplayDeltaResponse(msg *peermanagement.InboundMessage) bool {
	if msg == nil {
		return false
	}
	r.lifecycleMu.RLock()
	state := r.lifecycleState
	worker := r.replayResponseWork
	r.lifecycleMu.RUnlock()
	if state == routerLifecycleInitial {
		r.handleReplayDeltaResponse(msg)
		return false
	}
	if state != routerLifecycleRunning || worker == nil || r.catchupReplay == nil {
		return false
	}
	return worker.submit(r.replayResponseJob(msg))
}

func (r *Router) replayResponseJob(msg *peermanagement.InboundMessage) replayResponseJob {
	job := replayResponseJob{msg: msg}
	if r == nil || r.catchupReplay == nil || msg == nil {
		return job
	}
	job.generation = r.catchupReplay.replayer.Generation()
	return job
}

// handleReplayDeltaResponse is the synchronous pre-Run path used by focused
// dispatch callers. It deliberately shares the worker's prepare, fee, and
// apply pipeline so direct and started routing cannot drift in classification
// or replay ownership semantics.
func (r *Router) handleReplayDeltaResponse(msg *peermanagement.InboundMessage) {
	if msg == nil {
		return
	}
	if r == nil || r.catchupReplay == nil || r.catchupReplay.stoppedForShutdown() {
		_ = msg.Close()
		return
	}
	result := r.catchupReplay.prepareReplayResponse(context.Background(), r.replayResponseJob(msg), false)
	r.handleReplayResponseResult(result)
}

func (r *Router) handleReplayResponseResult(result replayResponseResult) {
	defer result.release()
	if result.job.msg == nil || result.response == nil || r.catchupReplay == nil {
		return
	}
	if errors.Is(result.verifyErr, inbound.ErrReplayMemory) ||
		errors.Is(result.verifyErr, context.Canceled) ||
		errors.Is(result.verifyErr, context.DeadlineExceeded) {
		return
	}
	r.catchupReplay.handlePreparedReplayDeltaResponse(
		result.job.msg,
		result.response,
		result.expected,
		result.prepared,
		result.verifyErr,
	)
}

func (c *catchupReplayCoordinator) handlePreparedReplayDeltaResponse(
	msg *peermanagement.InboundMessage,
	resp *message.ReplayDeltaResponse,
	expected *inbound.ReplayDelta,
	prepared *inbound.PreparedReplayResponse,
	verifyErr error,
) {
	if c.stoppedForShutdown() || msg == nil || resp == nil {
		return
	}
	if errors.Is(verifyErr, inbound.ErrReplayMemory) ||
		errors.Is(verifyErr, context.Canceled) ||
		errors.Is(verifyErr, context.DeadlineExceeded) {
		return
	}
	if expected != nil && expected.State() != inbound.StateWantBase {
		return
	}
	if resp.HasError() && isReplayAvailabilityError(resp.Error) && expected != nil &&
		expected.PeerID() != uint64(msg.PeerID) && expected.WasTried(uint64(msg.PeerID)) {
		c.logger.Debug("ignoring replay availability response from rotated peer", "peer", msg.PeerID)
		return
	}

	rd, err := c.replayer.ApplyReplayResponse(uint64(msg.PeerID), expected, resp, prepared, verifyErr)
	if c.stoppedForShutdown() {
		return
	}
	if rd == nil && err == nil {
		return
	}
	if errors.Is(err, inbound.ErrReplayResponseConsumed) ||
		errors.Is(err, inbound.ErrReplayOwnership) ||
		errors.Is(err, inbound.ErrReplayResponseMismatch) {
		return
	}
	if errors.Is(err, inbound.ErrNoMatchingAcquisition) {
		c.logger.Debug("replay delta response with no matching acquisition", "peer", msg.PeerID)
		return
	}
	if errors.Is(err, inbound.ErrUnexpectedReplayPeer) {
		if rd == nil {
			return
		}
		hash := rd.Hash()
		if resp.HasError() && isReplayAvailabilityError(resp.Error) && c.isReplayAvailabilityPeer(hash, uint64(msg.PeerID)) {
			c.logger.Debug("ignoring delayed replay availability response", "peer", msg.PeerID, "hash", fmt.Sprintf("%x", hash[:8]))
			return
		}
		c.logger.Warn("replay delta response from unexpected peer",
			"peer", msg.PeerID,
			"expected_peer", rd.PeerID(),
			"hash", fmt.Sprintf("%x", hash[:8]),
		)
		return
	}
	if errors.Is(err, inbound.ErrReplayMemory) {
		return
	}
	if err != nil {
		if rd == nil {
			return
		}
		seq := rd.Seq()
		hash := rd.Hash()
		peerID := uint64(msg.PeerID)
		availability := resp.HasError() && isReplayAvailabilityError(resp.Error)
		parent := rd.Parent()
		triedPeers := rd.TriedPeers()
		c.acquisitionMu.Lock()
		if !c.replayer.AbandonIfCurrent(rd) {
			c.acquisitionMu.Unlock()
			return
		}
		if !availability {
			c.requireReplayFullStateLocked(seq, hash)
		}
		c.acquisitionMu.Unlock()
		if availability {
			c.recordPeerAvailabilityMiss(peerID, seq, hash, resp.Error, time.Now())
			c.replayDeltaAvailabilityFallbacks.Add(1)
			switch resp.Error {
			case message.ReplyErrorNoLedger:
				c.replayDeltaNoLedger.Add(1)
			case message.ReplyErrorNoNode:
				c.replayDeltaNoNode.Add(1)
			}
			c.logger.Debug("replay delta unavailable; trying recovery fallback",
				"seq", seq,
				"hash", fmt.Sprintf("%x", hash[:8]),
				"peer", peerID,
				"reply_error", resp.Error,
			)
			c.fallbackReplayAvailability(seq, hash, peerID, parent, triedPeers)
			return
		}
		c.logger.Warn("replay delta verification failed; falling back to legacy",
			"seq", seq,
			"hash", fmt.Sprintf("%x", hash[:8]),
			"peer", peerID,
			"error", err,
		)
		c.fallbackReplayAcquisition(seq, hash, peerID)
		return
	}

	c.completeLegacyDeltaReady(rd)
}
