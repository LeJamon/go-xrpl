package txq

import (
	"bytes"
	"math"
	"strconv"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
)

// CollectFeeLevels samples each applied Batch inner at the enclosing transaction's fee level.
func CollectFeeLevels(view *ledger.Ledger, config tx.EngineConfig, cached map[[32]byte]tx.Transaction) ([]FeeLevel, error) {
	levels := make([]FeeLevel, 0, view.TxCount())
	batchLevels := make(map[[32]byte]FeeLevel)
	var innerParents [][32]byte
	err := view.ForEachTransaction(func(hash [32]byte, leaf []byte) bool {
		raw, meta, err := tx.SplitTxWithMetaBlobStrict(leaf)
		if err != nil {
			return true
		}
		parsed, err := feeTransaction(cached[hash], raw)
		if err != nil {
			return true
		}
		common := parsed.GetCommon()
		if common.GetFlags()&tx.TfInnerBatchTxn != 0 {
			var parent [32]byte
			var found bool
			err := state.WalkFields(meta, func(field state.Field) error {
				if field.TypeCode == state.FieldTypeHash256 && field.FieldCode == 36 { // ParentBatchID
					copy(parent[:], field.Value)
					found = true
				}
				return nil
			})
			if err == nil && found {
				innerParents = append(innerParents, parent)
			}
			return true
		}
		fee, err := strconv.ParseUint(common.Fee, 10, 64)
		if err != nil {
			return true
		}
		baseFee, defaultBaseFee, err := sign.CalculateBaseFees(parsed, view, config)
		if err != nil {
			return true
		}
		level := ToFeeLevelWithDefaultBaseFee(fee, baseFee, defaultBaseFee)
		levels = append(levels, level)
		if parsed.TxType() == tx.TypeBatch {
			batchLevels[hash] = level
		}
		return true
	})
	for _, parent := range innerParents {
		if level, ok := batchLevels[parent]; ok {
			levels = append(levels, level)
		}
	}
	return levels, err
}

func feeTransaction(cached tx.Transaction, raw []byte) (tx.Transaction, error) {
	if cached != nil && bytes.Equal(cached.GetRawBytes(), raw) {
		if matches, err := tx.CurrentFieldsMatchRaw(cached); err == nil && matches {
			return cached, nil
		}
	}
	return tx.ParseFromBinary(raw)
}

// ClosedLedgerContext provides the context from a closed ledger for updating fee metrics.
type ClosedLedgerContext interface {
	// GetLedgerSequence returns the closed ledger's sequence number.
	GetLedgerSequence() uint32

	GetTransactionCount() uint32

	// GetTransactionFeeLevels returns successfully computed fee levels in the closed ledger.
	// This is used to compute the median fee level for fee escalation.
	GetTransactionFeeLevels() []FeeLevel
}

// ProcessClosedLedger updates the queue state after a ledger closes.
// This method:
// 1. Updates fee metrics based on the closed ledger's transactions
// 2. Adjusts the maximum queue size
// 3. Removes expired transactions (where LastLedgerSequence has passed)
// 4. Cleans up empty account entries
//
// The timeLeap parameter indicates if consensus was slow (ledger close took longer
// than expected). When true, the queue will be more conservative about capacity.
func (q *TxQ) ProcessClosedLedger(ctx ClosedLedgerContext, timeLeap bool) uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()

	ledgerSeq := ctx.GetLedgerSequence()
	feeLevels := ctx.GetTransactionFeeLevels()
	transactionCount := ctx.GetTransactionCount()
	q.stateMu.Lock()
	defer q.stateMu.Unlock()

	txCount := q.feeMetrics.update(feeLevels, uint64(transactionCount), timeLeap, q.config)

	// Reference: rippled sets maxSize_ = max(txnsExpected * ledgersInQueue, queueSizeMin)
	if !timeLeap {
		snapshot := q.feeMetrics.snapshot()
		product := snapshot.TxnsExpected
		if product > ^uint64(0)/uint64(q.config.LedgersInQueue) {
			product = ^uint64(0)
		} else {
			product *= uint64(q.config.LedgersInQueue)
		}
		newMaxSize := max(product, uint64(q.config.QueueSizeMin))
		q.maxSize = &newMaxSize
	}

	// Remove expired transactions (where LastLedgerSequence <= ledgerSeq)
	toRemove := make([]*candidate, 0)
	for _, c := range q.byFee {
		if c.LastValid != 0 && c.LastValid <= ledgerSeq {
			// Mark the account as having dropped transactions
			if aq, exists := q.byAccount[c.Account]; exists {
				aq.DropPenalty = true
			}
			toRemove = append(toRemove, c)
		}
	}

	for _, c := range toRemove {
		q.erase(c)
	}

	// Clean up empty account queues
	for account, aq := range q.byAccount {
		if aq.Empty() {
			delete(q.byAccount, account)
		}
	}

	return txCount
}

func (q *TxQ) clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stateMu.Lock()
	defer q.stateMu.Unlock()

	q.byFee = make([]*candidate, 0)
	q.byID = make(map[[32]byte]*candidate)
	q.byAccount = make(map[[20]byte]*accountQueue)
}

func (q *TxQ) setMaxSize(maxSize uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stateMu.Lock()
	defer q.stateMu.Unlock()
	q.maxSize = &maxSize
}

// NextQueuableSeq returns the next sequence number that can be queued for an account.
// This is useful for clients to know what sequence to use for their next transaction.
func (q *TxQ) NextQueuableSeq(account [20]byte, acctSeq uint32) uint32 {
	q.stateMu.RLock()
	defer q.stateMu.RUnlock()

	aq, exists := q.byAccount[account]
	if !exists || aq.Empty() {
		return acctSeq
	}

	return q.getNextQueuableSeq(aq, acctSeq)
}

// GetFeeAndSeq returns the required fee and next sequence for a transaction.
// This is useful for RPC methods that help users construct transactions.
type FeeAndSeq struct {
	// RequiredFee is the minimum fee in drops to bypass the queue
	RequiredFee uint64

	// AccountSeq is the account's current sequence number
	AccountSeq uint32

	// AvailableSeq is the next queueable sequence number
	AvailableSeq uint32
}

// TxRequiredFeeAndSeq returns fee and sequence information for constructing transactions.
func (q *TxQ) TxRequiredFeeAndSeq(account [20]byte, acctSeq uint32, baseFee uint64, txInLedger uint32) FeeAndSeq {
	q.stateMu.RLock()
	defer q.stateMu.RUnlock()

	snapshot := q.feeMetrics.snapshot()
	feeLevel := scaleFeeLevel(snapshot, txInLedger)
	requiredFee := feeLevel.ToDrops(baseFee)
	if requiredFee > math.MaxInt64 {
		requiredFee = math.MaxInt64
	}

	availableSeq := acctSeq
	if aq, exists := q.byAccount[account]; exists {
		availableSeq = q.getNextQueuableSeq(aq, acctSeq)
	}

	return FeeAndSeq{
		RequiredFee:  requiredFee,
		AccountSeq:   acctSeq,
		AvailableSeq: availableSeq,
	}
}
