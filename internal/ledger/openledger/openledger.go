package openledger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	xrpllog "github.com/LeJamon/go-xrpl/log"
)

// Config carries the bits needed by Submit/Accept to build ApplyConfig.
type Config struct {
	NetworkID uint32
	Logger    xrpllog.Logger
	// Rules selects the amendment snapshot for the initial open view. A nil
	// value preserves the inherited-rules behaviour used by standalone callers.
	Rules *amendment.Rules
}

// OpenLedger is goxrpl's open-ledger view.
// Invariants:
//   - current is never nil after construction.
//   - Current() reads under currentMu.RLock — never blocked by long Modify apply.
//   - Modify serialises writers via modifyMu and atomically publishes
//     a new current pointer under currentMu.Lock.
type OpenLedger struct {
	cfg       Config
	logger    xrpllog.Logger
	modifyMu  contextMutex
	currentMu sync.RWMutex
	current   *ledger.Ledger
	// cachedTxs memoises CurrentTxs for the published view; nil'd at every
	// publish point. Guarded by currentMu.
	cachedTxs [][]byte
}

// contextMutex is a one-token semaphore whose acquisition can be canceled.
// Open-ledger rebuilds use it to stop waiting for another writer when the
// owning consensus operation is canceled. The zero value is ready to use.
type contextMutex struct {
	once sync.Once
	gate chan struct{}
}

func (m *contextMutex) init() {
	m.once.Do(func() {
		m.gate = make(chan struct{}, 1)
		m.gate <- struct{}{}
	})
}

func (m *contextMutex) Lock() {
	_ = m.LockContext(context.Background())
}

func (m *contextMutex) LockContext(ctx context.Context) error {
	m.init()
	select {
	case <-m.gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *contextMutex) Unlock() {
	m.init()
	m.gate <- struct{}{}
}

// New creates a fresh OpenLedger anchored on closed; the initial Current() view is
// an open ledger built on top of closed via ledger.NewOpenWithRules. Config.Rules
// fixes the rule snapshot for that view when supplied.
func New(closed *ledger.Ledger, cfg Config) (*OpenLedger, error) {
	if closed == nil {
		return nil, errors.New("openledger.New: closed parent is nil")
	}
	initial, err := ledger.NewOpenWithRules(closed, time.Now(), cfg.Rules)
	if err != nil {
		return nil, err
	}
	return &OpenLedger{
		cfg:     cfg,
		logger:  cfg.Logger,
		current: initial,
	}, nil
}

// Current returns the latest published view. Safe for concurrent callers.
func (o *OpenLedger) Current() *ledger.Ledger {
	o.currentMu.RLock()
	defer o.currentMu.RUnlock()
	return o.current
}

// Modify clones current, runs fn against the clone, and atomically publishes the
// clone iff fn returns true.
//
// modifyMu serialises writers so two concurrent Modify calls don't race on the
// same parent; readers calling Current() take only currentMu and see either the
// pre- or post-Modify pointer, never a partial clone.
//
// fn runs UNDER modifyMu, so it serialises against every Modify (and every Submit,
// which funnels through Modify): a slow fn stalls all concurrent submissions.
// Callers MUST keep fn short and CPU-bound — no I/O, locks, or long computation.
func (o *OpenLedger) Modify(fn func(*ledger.Ledger) bool) bool {
	o.modifyMu.Lock()
	defer o.modifyMu.Unlock()

	o.currentMu.RLock()
	parent := o.current
	o.currentMu.RUnlock()

	if !parent.IsOpen() {
		if o.logger != nil {
			o.logger.Error("openledger.Modify: current view is not open — refusing to apply")
		}
		return false
	}

	next, err := parent.MutableSnapshot()
	if err != nil {
		if o.logger != nil {
			o.logger.Error("openledger: MutableSnapshot failed", "err", err)
		}
		return false
	}

	changed := fn(next)
	if !changed {
		return false
	}

	o.currentMu.Lock()
	o.current = next
	o.cachedTxs = nil
	o.currentMu.Unlock()
	return true
}

// Accept rebuilds the working view from newLCL, replaying (optionally) retries
// first, then the prior view's txs, then the modifier, then locals; any PendingTx
// still in Retry on the final pass is appended to *retries.
//
// Locking: the retries-first apply runs OUTSIDE modifyMu so concurrent Submits
// aren't blocked by disputed-tx replay; modifyMu covers prior-current replay +
// modifier + locals + relay + publish; currentMu guards the final pointer swap.
//
// cfg is the per-call ApplyConfig (LedgerSequence is overridden to the working
// view's; Logger / NetworkID filled from the OpenLedger if unset).
//
// queue (if non-nil) routes locals through TxQ.Apply so an under-fee local lands
// in the queue rather than being dropped; nil falls back to direct ApplyTxs
// (tests / standalone).
//
// modifier (if non-nil) runs against the rebuilt view after replay and before
// locals — the TxQ-promotion hook so locals see the post-promotion fee level.
//
// relay (if non-nil) is invoked once per tx in the final view, skipping
// inner-batch txs; nil in tests / paths that should not re-broadcast.
func (o *OpenLedger) Accept(
	newLCL *ledger.Ledger,
	locals []PendingTx,
	retriesFirst bool,
	retries *[]PendingTx,
	cfg ApplyConfig,
	queue *txq.TxQ,
	modifier func(*ledger.Ledger),
	relay func(hash [32]byte, blob []byte),
) error {
	return o.accept(context.Background(), newLCL, nil, locals, retriesFirst, retries, cfg, queue, nil, modifier, relay, nil)
}

// AcceptWithPrecommit runs precommit after every fallible rebuild step has
// succeeded and immediately before TxQ mutation and open-view publication.
// publication, when non-nil, must synchronously invoke its argument exactly once
// to publish the open view together with the caller's ledger frontier.
func (o *OpenLedger) AcceptWithPrecommit(
	newLCL *ledger.Ledger,
	locals []PendingTx,
	retriesFirst bool,
	retries *[]PendingTx,
	cfg ApplyConfig,
	queue *txq.TxQ,
	precommit func(),
	modifier func(*ledger.Ledger),
	relay func(hash [32]byte, blob []byte),
	publication func(publish func()),
) error {
	return o.AcceptWithPrecommitContext(context.Background(), newLCL, locals, retriesFirst, retries, cfg, queue, precommit, modifier, relay, publication)
}

// AcceptWithPrecommitContext runs the cancellable preparation phase and then
// invokes precommit exactly once at the commit boundary. By default the
// callbacks after precommit are deliberately uninterruptible: they mutate
// TxQ/open-ledger ownership and must either all finish or be drained by the
// service owner. Detached private builds may set
// ApplyConfig.AllowPostPrecommitCancellation to discard their private view and
// queue at transaction boundaries instead.
func (o *OpenLedger) AcceptWithPrecommitContext(
	ctx context.Context,
	newLCL *ledger.Ledger,
	locals []PendingTx,
	retriesFirst bool,
	retries *[]PendingTx,
	cfg ApplyConfig,
	queue *txq.TxQ,
	precommit func(),
	modifier func(*ledger.Ledger),
	relay func(hash [32]byte, blob []byte),
	publication func(publish func()),
) error {
	return o.accept(ctx, newLCL, nil, locals, retriesFirst, retries, cfg, queue, precommit, modifier, relay, publication)
}

// AcceptWithPrecommitContextFrom is the detached successor form of
// AcceptWithPrecommitContext. prior is an owned snapshot of the transactions
// that were visible in the previous open-ledger view. Supplying it keeps the
// preparation independent from the live OpenLedger pointer, so callers can
// build a successor while ingress continues to read the old frontier. The
// snapshot is consumed only by this call and is never retained.
func (o *OpenLedger) AcceptWithPrecommitContextFrom(
	ctx context.Context,
	newLCL *ledger.Ledger,
	prior []PendingTx,
	locals []PendingTx,
	retriesFirst bool,
	retries *[]PendingTx,
	cfg ApplyConfig,
	queue *txq.TxQ,
	precommit func(),
	modifier func(*ledger.Ledger),
	relay func(hash [32]byte, blob []byte),
	publication func(publish func()),
) error {
	if prior == nil {
		prior = make([]PendingTx, 0)
	}
	return o.accept(ctx, newLCL, prior, locals, retriesFirst, retries, cfg, queue, precommit, modifier, relay, publication)
}

func (o *OpenLedger) accept(
	ctx context.Context,
	newLCL *ledger.Ledger,
	prior []PendingTx,
	locals []PendingTx,
	retriesFirst bool,
	retries *[]PendingTx,
	cfg ApplyConfig,
	queue *txq.TxQ,
	precommit func(),
	modifier func(*ledger.Ledger),
	relay func(hash [32]byte, blob []byte),
	publication func(publish func()),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if newLCL == nil {
		return errors.New("openledger.Accept: newLCL is nil")
	}

	next, err := ledger.NewOpenWithRules(newLCL, time.Now(), cfg.Rules)
	if err != nil {
		return err
	}

	applyCfg := cfg
	applyCfg.LedgerSequence = next.Sequence()
	applyCfg.NetworkID = o.cfg.NetworkID
	if applyCfg.Logger == nil {
		applyCfg.Logger = o.logger
	}
	// Force OpenLedger mode so we don't inherit a stray BuildLedgerMode from cfg.
	applyCfg.Mode = OpenLedgerMode
	var stagedRetries []PendingTx
	retryTarget := retries
	if retries != nil {
		stagedRetries = append([]PendingTx(nil), (*retries)...)
		retryTarget = &stagedRetries
	}

	// 1. retriesFirst — replay disputed/held txs first, OUTSIDE modifyMu.
	// Pass an empty initial range so the seeded retries enter the shared retry
	// loop directly, matching rippled OpenLedger::apply.
	if retriesFirst && retryTarget != nil && len(*retryTarget) > 0 {
		if err := ApplyTxsContext(ctx, next, nil, retryTarget, applyCfg); err != nil {
			return err
		}
	}

	// Block concurrent Submits while we replay, modify, relay, and publish.
	if err := o.modifyMu.LockContext(ctx); err != nil {
		return err
	}
	defer o.modifyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	// 2. Replay the captured prior view when supplied. The ordinary path reads
	// the current pointer here; detached preparation supplies an owned snapshot
	// so it never touches the live OpenLedger while rebuilding a successor.
	curTxs := prior
	if prior == nil {
		o.currentMu.RLock()
		curTxs, err = collectTxsContext(ctx, o.current)
		o.currentMu.RUnlock()
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(curTxs) > 0 {
		if err := ApplyTxsContext(ctx, next, curTxs, retryTarget, applyCfg); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	eligibleLocals := locals
	if len(locals) > 0 {
		eligibleLocals = make([]PendingTx, 0, len(locals))
		for _, lt := range locals {
			if err := ctx.Err(); err != nil {
				return err
			}
			exists, err := next.TxExists(lt.Hash)
			if err != nil {
				return err
			}
			if !exists {
				eligibleLocals = append(eligibleLocals, lt)
			}
		}
	}
	type parsedLocal struct {
		pending PendingTx
		parsed  tx.Transaction
	}
	var parsedLocals []parsedLocal
	if queue != nil && len(eligibleLocals) > 0 {
		parsedLocals = make([]parsedLocal, 0, len(eligibleLocals))
		for _, local := range eligibleLocals {
			if err := ctx.Err(); err != nil {
				return err
			}
			prepared, parseErr := ParsePendingTx(local.Blob)
			if parseErr != nil {
				return fmt.Errorf("openledger.Accept: parse local transaction %x: %w", local.Hash, parseErr)
			}
			if prepared.Hash != local.Hash || prepared.Account != local.Account {
				return fmt.Errorf("openledger.Accept: local transaction identity does not match blob %x", local.Hash)
			}
			parsedLocals = append(parsedLocals, parsedLocal{pending: prepared, parsed: prepared.Parsed})
		}
	} else if len(eligibleLocals) > 0 {
		if err := applyTxs(ctx, next, eligibleLocals, retryTarget, applyCfg, false, false); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	// From this point forward processClosed, modifier, queue replay, relay, and
	// publication mutate ownership. The canonical path remains uninterruptible;
	// detached private builds opt into boundary checks through cfg.
	if precommit != nil {
		precommit()
	}
	if cfg.AllowPostPrecommitCancellation {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// 3. Modifier hook (TxQ promotion) — runs before locals so they see the
	// post-promotion fee level.
	if modifier != nil {
		modifier(next)
	}
	if cfg.AllowPostPrecommitCancellation {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// 4. Replay locals via TxQ.Apply so an under-fee local lands in the queue.
	if len(eligibleLocals) > 0 {
		if queue != nil {
			viewCfg := applyCfg
			adapter := NewTxqAdapter(next, viewCfg)
			slowEnabled := cfg.SlowTransactionObserver != nil && cfg.SlowTransactionThreshold > 0
			slowReported := false
			for _, local := range parsedLocals {
				if cfg.AllowPostPrecommitCancellation {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				var started time.Time
				var offersConsidered uint32
				if slowEnabled && !slowReported {
					adapter.SetOffersConsideredCounter(&offersConsidered)
					started = time.Now()
				}
				_ = queue.Apply(adapter, local.parsed, local.pending.Hash, local.pending.Account)
				if !started.IsZero() {
					adapter.SetOffersConsideredCounter(nil)
				}
				if !started.IsZero() {
					if elapsed := time.Since(started); elapsed >= cfg.SlowTransactionThreshold {
						slowReported = true
						cfg.SlowTransactionObserver(SlowTransactionDiagnostic{
							Hash: local.pending.Hash, Type: local.parsed.TxType(),
							Phase: "local", Pass: 1, Duration: elapsed,
							OffersConsidered: offersConsidered,
						})
					}
				}
				if cfg.AllowPostPrecommitCancellation {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
			}
		}
	}

	// 5. Relay recovered txs (skipping inner-batch); the caller's callback owns
	// the HashRouter + overlay, we just iterate.
	if relay != nil {
		_ = next.ForEachTransaction(func(hash [32]byte, data []byte) bool {
			if cfg.AllowPostPrecommitCancellation && ctx.Err() != nil {
				return false
			}
			rawBlob, splitErr := tx.OpenLedgerTxBlob(hash, data)
			if splitErr != nil {
				return true
			}
			parsed, parseErr := tx.ParseFromBinary(rawBlob)
			if parseErr != nil {
				return true
			}
			if common := parsed.GetCommon(); common != nil && common.Flags != nil {
				if *common.Flags&tx.TfInnerBatchTxn != 0 {
					return true
				}
			}
			relay(hash, rawBlob)
			return true
		})
		if cfg.AllowPostPrecommitCancellation {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	if cfg.AllowPostPrecommitCancellation {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	publish := func() {
		o.currentMu.Lock()
		o.current = next
		o.cachedTxs = nil
		o.currentMu.Unlock()
		if retries != nil {
			*retries = stagedRetries
		}
	}
	if publication != nil {
		publication(publish)
	} else {
		publish()
	}

	return nil
}

// snapshotCurrentTxs returns the cached tx-blob slice for the published view,
// building and memoising it on first access. The returned slice is the internal
// cache pointer and MUST NOT be exposed directly; CurrentTxs wraps it.
func (o *OpenLedger) snapshotCurrentTxs() [][]byte {
	o.currentMu.RLock()
	if o.cachedTxs != nil {
		cached := o.cachedTxs
		o.currentMu.RUnlock()
		return cached
	}
	view := o.current
	o.currentMu.RUnlock()
	if view == nil {
		return nil
	}

	var built [][]byte
	_ = view.ForEachTransaction(func(hash [32]byte, data []byte) bool {
		raw, err := tx.OpenLedgerTxBlob(hash, data)
		if err != nil {
			return true
		}
		parsed, err := tx.ParseFromBinary(raw)
		if err != nil || parsed.GetCommon().GetFlags()&tx.TfInnerBatchTxn != 0 {
			return true
		}
		built = append(built, raw)
		return true
	})

	o.currentMu.Lock()
	if o.current == view && o.cachedTxs == nil {
		o.cachedTxs = built
	}
	o.currentMu.Unlock()
	return built
}

// CurrentTxs returns a snapshot of the raw tx blobs in the published view. The
// outer slice is fresh per call (safe to re-order); the inner byte slices are
// shared with the view and must not be mutated.
func (o *OpenLedger) CurrentTxs() [][]byte {
	cached := o.snapshotCurrentTxs()
	out := make([][]byte, len(cached))
	copy(out, cached)
	return out
}

// CurrentTransactions returns the canonical outer transactions in the published
// view and rejects malformed leaves or transaction hash mismatches.
func (o *OpenLedger) CurrentTransactions(ctx context.Context) ([]PendingTx, error) {
	return collectTxsContext(ctx, o.Current())
}

// TransactionSnapshotStats sizes accepted leaves, including metadata and
// inner Batch records, without parsing or retaining transaction objects.
type TransactionSnapshotStats struct {
	Bytes uint64
	Count uint64
}

// CurrentTransactionStats sizes the current leaves before private replay
// allocation. CurrentTransactions performs canonical validation after admission.
func (o *OpenLedger) CurrentTransactionStats(ctx context.Context) (TransactionSnapshotStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return collectTransactionStatsContext(ctx, o.Current())
}

func collectTxsContext(ctx context.Context, v *ledger.Ledger) ([]PendingTx, error) {
	if v == nil {
		return nil, nil
	}
	var out []PendingTx
	var visitErr error
	err := v.ForEachTransactionContext(ctx, func(itemKey [32]byte, data []byte) bool {
		if ctx.Err() != nil {
			return false
		}
		raw, _, splitErr := tx.SplitTxWithMetaBlobStrict(data)
		if splitErr != nil {
			raw = data
		}
		ptx, parseErr := ParsePendingTx(raw)
		if parseErr != nil {
			visitErr = fmt.Errorf("openledger: parse replay transaction %x: %w", itemKey, parseErr)
			return false
		}
		if splitErr != nil {
			ptx.Parsed.SetRawBytes(nil)
			canonical, serializeErr := tx.SerializeTransaction(ptx.Parsed)
			if serializeErr != nil {
				visitErr = fmt.Errorf("openledger: serialize replay transaction %x: %w", itemKey, serializeErr)
				return false
			}
			if !bytes.Equal(canonical, data) {
				visitErr = fmt.Errorf("openledger: replay transaction %x is not canonical raw data", itemKey)
				return false
			}
		}
		if ptx.Hash != itemKey {
			visitErr = fmt.Errorf("openledger: replay transaction key %x does not match hash %x", itemKey, ptx.Hash)
			return false
		}
		if ptx.Parsed.GetCommon().GetFlags()&tx.TfInnerBatchTxn != 0 {
			return true
		}
		out = append(out, ptx)
		return true
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if visitErr != nil {
		return nil, visitErr
	}
	return out, nil
}

func collectTransactionStatsContext(ctx context.Context, v *ledger.Ledger) (TransactionSnapshotStats, error) {
	var stats TransactionSnapshotStats
	if v == nil {
		return stats, nil
	}
	var visitErr error
	err := v.ForEachTransactionContext(ctx, func(_ [32]byte, data []byte) bool {
		if err := ctx.Err(); err != nil {
			visitErr = err
			return false
		}
		blobBytes := uint64(len(data))
		if ^uint64(0)-stats.Bytes < blobBytes || stats.Count == ^uint64(0) {
			visitErr = errors.New("openledger: transaction snapshot size overflow")
			return false
		}
		stats.Bytes += blobBytes
		stats.Count++
		return true
	})
	if err != nil {
		return stats, err
	}
	if visitErr != nil {
		return stats, visitErr
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	return stats, nil
}

// Submit is the convenience entry point for tx ingress, wrapping Modify with a
// single-tx apply attempt. Returns (changed, result) where changed reflects
// whether the open-view pointer advanced.
//
// When queue is non-nil (production wiring) classification is delegated to
// TxQ.Apply, which decides whether to apply to the view or hold the tx. When TxQ
// holds a tx (terQUEUED) result is Success but changed is false. The nil-queue
// branch is for unit tests / standalone callers without a wired TxQ.
func (o *OpenLedger) Submit(ptx PendingTx, cfg ApplyConfig, queue *txq.TxQ) (bool, Result) {
	out := o.SubmitDetailed(ptx, cfg, queue)
	return out.Changed, out.Class
}

// SubmitOutcome is the detailed result of routing one tx through TxQ.Apply. Class
// is the coarse Success/Failure/Retry bucket the relay decision keys off; the
// other fields carry the engine detail the RPC submit response needs.
type SubmitOutcome struct {
	// Changed reports whether the open-view pointer advanced (the tx was
	// applied to the view). False for terQUEUED (in flight in the queue)
	// and for every rejection.
	Changed bool
	// Class is the OpenLedger 3-pass classification (Success/Failure/Retry).
	Class Result
	// Result is the engine TER, terQUEUED, or the rejection code.
	Result ter.Result
	// Applied is true only when the tx was committed to the open view.
	Applied bool
	// Queued is true when TxQ held the tx for a later ledger (terQUEUED).
	Queued bool
	// Fee is the drops charged by the engine on apply (0 when queued/rejected).
	Fee uint64
	// Metadata is the engine metadata on apply (nil when queued/rejected).
	Metadata *tx.Metadata
	// Message is the human-readable result message.
	Message string
}

// SubmitDetailed is the rich-result ingress entry point: like Submit but returns
// full engine detail so RPC submit can report engine_result / queued / fee. Both
// the RPC and network ingress paths funnel through here.
//
// When queue is non-nil (production wiring) classification is delegated to
// TxQ.Apply; terQUEUED is treated as Success/in-flight. The nil-queue branch is
// for unit tests / standalone callers without a wired TxQ.
func (o *OpenLedger) SubmitDetailed(ptx PendingTx, cfg ApplyConfig, queue *txq.TxQ) SubmitOutcome {
	// Per-tx ingress is always OpenLedger semantics; cfg.Mode is ignored.
	cfg.Mode = OpenLedgerMode
	var out SubmitOutcome
	out.Class = ResultFailure
	out.Result = ter.TefINTERNAL
	out.Changed = o.Modify(func(view *ledger.Ledger) bool {
		// Pre-filter: tx already in view → tefALREADY, so callers can report
		// the duplicate distinctly from a generic failure.
		exists, err := view.TxExists(ptx.Hash)
		if err != nil {
			out.Result = ter.TefEXCEPTION
			out.Message = ter.TefEXCEPTION.Message()
			return false
		}
		if exists {
			out.Class = ResultFailure
			out.Result = ter.TefALREADY
			out.Message = ter.TefALREADY.Message()
			return false
		}
		// Reuse the parse from ingress when present. The direct path carries its
		// off-strand signature verdict into the in-strand check; TxQ canonicalizes
		// the serialized submission before it can be held. Fall back to parsing
		// for PendingTx values built without ParsePendingTx.
		parsed := ptx.Parsed
		if parsed == nil {
			p, err := tx.ParseFromBinary(ptx.Blob)
			if err != nil {
				out.Class = ResultFailure
				out.Result = ter.TemMALFORMED
				out.Message = ter.TemMALFORMED.Message()
				return false
			}
			p.SetRawBytes(ptx.Blob)
			parsed = p
		}

		if queue != nil {
			adapter := NewTxqAdapter(view, cfg)
			applyRes := queue.Apply(adapter, parsed, ptx.Hash, ptx.Account)
			out.Result = applyRes.Result
			if last := adapter.LastApplyResult(); last != nil {
				out.Fee = last.Fee
				out.Metadata = last.Metadata
				out.Message = last.Message
			}
			if out.Message == "" {
				out.Message = applyRes.Result.Message()
			}
			switch {
			case applyRes.Applied:
				out.Applied = true
				out.Class = ResultSuccess
				return true
			case applyRes.Result == ter.TerQUEUED:
				// Held for a later ledger — view unchanged but in flight, so
				// classify as Success. Nothing was charged: drop any
				// Fee/Metadata/Message from a failed direct-apply attempt.
				out.Queued = true
				out.Fee = 0
				out.Metadata = nil
				out.Message = applyRes.Result.Message()
				out.Class = ResultSuccess
				return false
			case applyRes.Result.IsTef() || applyRes.Result.IsTem() || applyRes.Result.IsTel():
				out.Class = ResultFailure
				return false
			default:
				out.Class = ResultRetry
				return false
			}
		}

		// No TxQ wired — fall back to direct apply with tapNONE (not tapRETRY:
		// tapRETRY would suppress tapFAIL_HARD interactions and shift
		// open-ledger fee throttling).
		out.Class = applyOneSingle(view, parsed, ptx.Blob, false, cfg)
		out.Applied = out.Class == ResultSuccess
		return out.Applied
	})
	return out
}
