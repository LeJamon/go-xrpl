package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	txengine "github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/localtxs"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

// SubmitTransaction is the RPC entry point for tx ingress. It mirrors
// rippled NetworkOPsImp::processTransaction → openLedger().modify
// (NetworkOPs.cpp:1483-1530): the submission is routed through
// TxQ.Apply (NetworkOPs.cpp:1518) so the fee-escalation queue holds
// transactions paying below the open-ledger fee level (terQUEUED) instead
// of applying them unconditionally. The held-pool then absorbs the blob
// unless the failure is permanent (tef*/tem*/tel*) — mirroring rippled's
// m_localTX->push_back at NetworkOPs.cpp:1677, which coexists with TxQ
// rather than being replaced by it. The legacy pendingTxs slice is fed
// for standalone close.
//
// This converges RPC ingress onto the same detached OpenLedger.SubmitDetailed
// and TxQ.Apply path as network-relay ingress, matching rippled where both
// routes share processTransaction.
//
// failHard mirrors rippled tapFAIL_HARD: when set, a submission that
// does not apply is NOT pushed into the localTxs held pool and is NOT
// fed into the canonical pendingTxs slice. The ApplyFlags also carries
// the bit so TxQ.canBeHeld rejects the queue admission (TxQ.cpp:393-399).
//
// Detached ingress owns one private execution slot. The open-ledger gate is
// held only while capturing the published inputs and fencing the result.
func (s *Service) SubmitTransaction(transaction tx.Transaction, rawBlob []byte, failHard bool) (*query.SubmitResult, error) {
	defer s.retryReadyHeld()
	s.mu.RLock()
	openLedgerView := s.openLedgerView
	cfg, cfgErr := s.applyConfigLocked()
	s.mu.RUnlock()
	if openLedgerView == nil {
		return nil, svcerr.ErrNoOpenLedger
	}
	if cfgErr != nil {
		return nil, cfgErr
	}
	releaseAdmission, err := s.detachedIngress.acquire()
	if err != nil {
		return nil, err
	}
	defer releaseAdmission()
	if rawBlob != nil {
		if err := tx.BindRawBytes(transaction, rawBlob); err != nil {
			return nil, err
		}
	}
	blob := transaction.GetRawBytes()
	initialRules := cfg.Rules
	initialSignatureCheck := !cfg.SkipSignatureVerification
	if failHard {
		cfg.ApplyFlags |= tx.TapFAIL_HARD
	}

	ptx, parseErr := openledger.ParsePendingTx(blob)
	if parseErr != nil {
		return &query.SubmitResult{
			Result:        ter.TemMALFORMED,
			Message:       ter.TemMALFORMED.Message(),
			CurrentLedger: openLedgerView.Current().Sequence(),
		}, nil
	}
	localReason := tx.TransactionLocalChecksFailureReason(ptx.Parsed)
	// Local submission checks (rippled STTx::passesLocalChecks via NetworkOPs):
	// memo size/charset limits are enforced on RPC and peer ingress, not in the
	// consensus-critical engine preflight. A transaction already admitted to a
	// consensus set remains governed only by consensus-critical checks.
	signatureEligible := ptx.Parsed.GetCommon().GetFlags()&tx.TfInnerBatchTxn == 0
	preprocessValid := signatureEligible
	var signatureErr error
	// Verify the signature before SubmitDetailed acquires the apply mutex so the
	// in-strand check reuses the cached verdict (#1105).
	if signatureEligible && initialSignatureCheck {
		signatureErr = txengine.PrewarmSignatureWithRules(ptx.Parsed, cfg.Rules)
		preprocessValid = signatureErr == nil
	}
	var validatedLedger *ledger.Ledger
	var commitData detachedIngressCommitData
	var kept bool
	outcome, current, _, _, submitErr := s.submitDetachedIngressOwned(detachedIngressRequest{
		pendingTx:             ptx,
		origin:                "rpc",
		ownedParsed:           true,
		initialRules:          initialRules,
		signatureEligible:     signatureEligible,
		initialSignatureCheck: initialSignatureCheck,
		initialSignatureErr:   signatureErr,
		prepare: func(ctx context.Context) {
			if preprocessValid && localReason == "" {
				s.prefetchIngressState(ctx, ptx)
			}
		},
		verifySignature: func(parsed tx.Transaction, rules *amendment.Rules) error {
			err := txengine.PrewarmSignatureWithRules(parsed, rules)
			preprocessValid = err == nil
			return err
		},
		localReason: localReason,
		prepareCommit: func(current, validated *ledger.Ledger, txQueue *txq.TxQ, cfg openledger.ApplyConfig, outcome openledger.SubmitOutcome, attempt openledger.PendingTx) detachedIngressCommitData {
			data := detachedIngressCommitData{
				proposed: s.prepareProposedTransaction(attempt, attempt.Blob, outcome, current),
			}
			if validated != nil {
				data.ledgerState = s.submitLedgerState(current, attempt.Parsed, cfg, validated, txQueue)
			}
			return data
		},
		configure: func(cfg openledger.ApplyConfig) openledger.ApplyConfig {
			if failHard {
				cfg.ApplyFlags |= tx.TapFAIL_HARD
			}
			return cfg
		},
		onCommit: func(current *ledger.Ledger, _ *txq.TxQ, localTxs *localtxs.LocalTxs, _ openledger.ApplyConfig, outcome openledger.SubmitOutcome, data detachedIngressCommitData, committed openledger.PendingTx) {
			commitData = data
			s.mu.RLock()
			validatedLedger = s.validatedLedger
			s.mu.RUnlock()
			if validatedLedger != nil && commitData.ledgerState != nil {
				commitData.ledgerState.ValidatedLedgerIndex = validatedLedger.Sequence()
			}
			if signatureEligible && localReason == "" && rawBlob != nil && localTxs != nil {
				tr := outcome.Result
				if (!failHard || tr == ter.TesSUCCESS) && !tr.IsTem() {
					localTxs.PushBack(current.Sequence(), committed)
					kept = true
				}
			}
			if outcome.Applied && rawBlob != nil {
				s.pendingTxs = append(s.pendingTxs, committed)
			}
			s.enqueueProposedTransaction(data.proposed)
		},
	})
	if submitErr != nil {
		var validationErr *detachedIngressValidationError
		if errors.As(submitErr, &validationErr) {
			currentSeq := uint32(0)
			if current != nil {
				currentSeq = current.Sequence()
			}
			switch validationErr.kind {
			case detachedIngressSignatureFailure:
				return &query.SubmitResult{
					Result:        ter.TemBAD_SIGNATURE,
					Message:       ter.TemBAD_SIGNATURE.Message(),
					CurrentLedger: currentSeq,
				}, nil
			case detachedIngressLocalFailure:
				return &query.SubmitResult{
					Result:        ter.TemMALFORMED,
					Message:       ter.TemMALFORMED.Message(),
					CurrentLedger: currentSeq,
				}, nil
			}
		}
		return nil, submitErr
	}
	relay := outcome.Applied || (!failHard && outcome.Result == ter.TerQUEUED)
	// While the node is behind, the failure may only come from its stale ledger.
	if !relay && !failHard && signatureEligible && !s.isFull() {
		relay = true
		s.rememberRelayTransaction(ptx.Hash, blob, false)
	}
	currentSeq := current.Sequence()
	result := &query.SubmitResult{
		Result:        outcome.Result,
		Applied:       outcome.Applied,
		Kept:          kept || outcome.Result == ter.TerQUEUED,
		Relay:         relay,
		Hash:          ptx.Hash,
		Fee:           outcome.Fee,
		Metadata:      outcome.Metadata,
		Message:       outcome.Message,
		CurrentLedger: currentSeq,
	}
	if validatedLedger != nil {
		result.ValidatedLedger = validatedLedger.Sequence()
		result.CurrentLedgerState = commitData.ledgerState
	}
	if outcome.Applied {
		s.eventPublisher.dispatchServerStatusEvent()
	}

	return result, nil
}

func (s *Service) isFull() bool {
	s.mu.RLock()
	serverStateFunc := s.serverStateFunc
	s.mu.RUnlock()
	if serverStateFunc == nil {
		return true
	}
	switch serverStateFunc() {
	case "full", "proposing", "validating":
		return true
	}
	return false
}

// submitLedgerState derives the four submit-state fields from the same
// post-submit view and captured frontier dependencies. Any read or decode
// failure omits the complete snapshot rather than returning mixed state.
func (s *Service) submitLedgerState(
	current *ledger.Ledger,
	parsedTx tx.Transaction,
	cfg openledger.ApplyConfig,
	validatedLedger *ledger.Ledger,
	txQueue *txq.TxQ,
) *query.SubmitLedgerState {
	if current == nil || parsedTx == nil || validatedLedger == nil {
		return nil
	}

	common := parsedTx.GetCommon()
	if common == nil {
		return nil
	}
	accountID, err := state.DecodeAccountID(common.Account)
	if err != nil {
		return nil
	}
	account, err := state.ReadAccountRoot(current, accountID)
	if err != nil {
		return nil
	}
	accountSeq := uint32(0)
	if account != nil {
		accountSeq = account.Sequence
	}

	fees, err := FeesFromLedgerStrict(context.Background(), current)
	if err != nil {
		return nil
	}
	feeConfig := tx.EngineConfig{
		BaseFee:                   uint64(fees.Base),
		ReserveBase:               uint64(fees.Reserve),
		ReserveIncrement:          uint64(fees.Increment),
		SmartEscrow:               fees.SmartEscrow,
		SmartEscrowSet:            fees.SmartEscrowSet,
		LedgerSequence:            current.Sequence(),
		ParentCloseTime:           cfg.ParentCloseTime,
		ApplicationCloseTime:      cfg.ApplicationCloseTime,
		ApplicationCloseTimeSet:   cfg.ApplicationCloseTimeSet,
		ParentHash:                current.ParentHash(),
		NetworkID:                 s.config.NetworkID,
		SkipSignatureVerification: cfg.SkipSignatureVerification,
		ApplyFlags:                cfg.ApplyFlags,
		ViewOpen:                  cfg.Mode == openledger.OpenLedgerMode,
		Standalone:                s.config.Standalone,
		Rules:                     cfg.Rules,
		FeeTrack:                  s.feeTrack,
		Logger:                    s.config.Logger,
	}
	baseFeeForTx, err := sign.CalculateBaseFee(parsedTx, current, feeConfig)
	if err != nil {
		return nil
	}
	availableSeq := accountSeq
	openLedgerCost := baseFeeForTx
	if txQueue != nil {
		feeAndSeq := txQueue.TxRequiredFeeAndSeq(accountID, accountSeq, baseFeeForTx, current.OpenTxCount())
		openLedgerCost = feeAndSeq.RequiredFee
		availableSeq = feeAndSeq.AvailableSeq
	}

	return &query.SubmitLedgerState{
		ValidatedLedgerIndex:     validatedLedger.Sequence(),
		OpenLedgerCost:           openLedgerCost,
		AccountSequenceNext:      accountSeq,
		AccountSequenceAvailable: availableSeq,
	}
}

func (s *Service) prepareProposedTransaction(
	ptx openledger.PendingTx,
	rawBlob []byte,
	outcome openledger.SubmitOutcome,
	current *ledger.Ledger,
) *SubmittedTxEvent {
	if !s.eventPublisher.hasSubmittedTxCallback() || rawBlob == nil || !outcome.Applied || current == nil ||
		ptx.Parsed == nil || !mayPublishProposedTransaction(ptx.Parsed.GetCommon().GetFlags()) {
		return nil
	}
	ownerFunds, _, err := proposedOwnerFunds(rawBlob, current)
	if err != nil {
		s.logger.Error("failed to compute proposed transaction owner funds", "hash", fmt.Sprintf("%X", ptx.Hash), "err", err)
		return nil
	}
	return &SubmittedTxEvent{
		RawBlob:          append([]byte(nil), rawBlob...),
		TxHash:           ptx.Hash,
		AffectedAccounts: extractMentionedAccounts(rawBlob),
		CurrentLedger:    current.Sequence(),
		OwnerFunds:       ownerFunds,
		Result: Result{
			Code:    int(outcome.Result),
			Name:    outcome.Result.String(),
			Message: outcome.Message,
			Applied: outcome.Applied,
		},
	}
}

func (s *Service) enqueueProposedTransaction(event *SubmittedTxEvent) {
	if event != nil {
		s.eventPublisher.dispatchSubmittedTxEvent(*event)
	}
}

// dispatchProposedTransaction prepares and enqueues a committed transaction
// for callers that already hold the publication fence.
func (s *Service) dispatchProposedTransaction(
	ptx openledger.PendingTx,
	rawBlob []byte,
	outcome openledger.SubmitOutcome,
	current *ledger.Ledger,
) {
	s.enqueueProposedTransaction(s.prepareProposedTransaction(ptx, rawBlob, outcome, current))
}

func mayPublishProposedTransaction(flags uint32) bool {
	return flags&tx.TfInnerBatchTxn == 0
}

func readFeesFromLedger(l *ledger.Ledger) (baseFee, reserveBase, reserveIncrement uint64) {
	fees := readFeeScheduleFromLedger(l)
	return uint64(fees.Base), uint64(fees.Reserve), uint64(fees.Increment)
}

func readFeesFromLedgerContext(ctx context.Context, l *ledger.Ledger) (baseFee, reserveBase, reserveIncrement uint64, err error) {
	fees, err := FeesFromLedgerStrict(ctx, l)
	if err != nil {
		return 0, 0, 0, err
	}
	return uint64(fees.Base), uint64(fees.Reserve), uint64(fees.Increment), nil
}

func readFeeScheduleFromLedger(l *ledger.Ledger) drops.Fees {
	fees, err := FeesFromLedgerStrict(context.Background(), l)
	if err != nil {
		return l.Fees()
	}
	return fees
}

// FeesFromLedger returns the effective fees and reserves for this ledger.
func FeesFromLedger(l *ledger.Ledger) (baseFee, reserveBase, reserveIncrement uint64) {
	return readFeesFromLedger(l)
}

// FeesFromLedgerStrict returns the ledger's effective schedule and checks that
// its FeeSettings entry is readable.
func FeesFromLedgerStrict(ctx context.Context, l *ledger.Ledger) (drops.Fees, error) {
	if l == nil {
		return drops.DefaultFees(), nil
	}
	return l.FeesContext(ctx)
}

// GetCurrentFees returns the current fee settings read from the FeeSettings
// ledger entry in the open ledger. Falls back to hardcoded defaults if the
// open ledger is not available or the FeeSettings SLE cannot be read.
func (s *Service) GetCurrentFees() (baseFee, reserveBase, reserveIncrement uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return readFeesFromLedger(s.currentOpenLedgerLocked())
}

// GetAutofillFee returns the Fee (drops) a transaction should carry to
// bypass the TxQ and enter the current open ledger. Mirrors rippled
// TransactionSign.cpp getCurrentNetworkFee (TransactionSign.cpp:839-877):
//
//   - feeDefault = per-tx-type base fee (multisign multiplier, AccountDelete's
//     reserve increment, AMMCreate's increment, LedgerStateFix's increment)
//   - loadFee   = scaleFeeLoad(feeDefault, feeTrack, isUnlimited)
//     (LoadFeeTrack.cpp:85-111) — inflates feeDefault under local /
//     cluster load; the unlimited carve-out lets admin/identified
//     callers pay the remote-rate factor while local load stays below
//     4x remote.
//   - escalatedFee = toDrops(openLedgerFeeLevel-1, baseFee) + 1 (TxQ load)
//   - returned fee = max(loadFee, escalatedFee)
//
// The returned fee is capped at feeDefault * mult / div (the caller's
// fee_mult_max / fee_div_max, default 10 / 1 per rippled Tuning.h);
// exceeding it yields *svcerr.HighFeeError (which
// errors.Is(svcerr.ErrHighFee) also matches). The ceiling check runs
// regardless of unlimited — rippled applies it after the role-aware
// scale, so privileged callers still cannot exceed mult/div.
//
// The source account is never read — matches rippled's getTxFee
// (TransactionSign.cpp:765-836), so callers that have already supplied
// Sequence must not receive an account-related error from this path.
func (s *Service) GetAutofillFee(parsedTx tx.Transaction, unlimited bool, mult, div int) (uint64, error) {
	if mult < 0 || div <= 0 {
		return 0, fmt.Errorf("autofill fee: invalid fee limit factors mult=%d div=%d", mult, div)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.openLedgerView == nil {
		return 0, svcerr.ErrNoOpenLedger
	}
	current := s.openLedgerView.Current()
	if current == nil {
		return 0, svcerr.ErrNoOpenLedger
	}

	fees := readFeeScheduleFromLedger(current)
	baseFee := uint64(fees.Base)
	rules := current.Rules()
	if rules == nil {
		rules = s.currentOpenLedgerRulesLocked()
	}
	feeCfg := tx.EngineConfig{
		BaseFee:          baseFee,
		ReserveBase:      uint64(fees.Reserve),
		ReserveIncrement: uint64(fees.Increment),
		SmartEscrow:      fees.SmartEscrow,
		SmartEscrowSet:   fees.SmartEscrowSet,
		NetworkID:        s.config.NetworkID,
		Rules:            rules,
	}

	feeDefault := uint64(s.configuredFees.Base)
	if parsedTx != nil && tx.PassesTransactionLocalChecks(parsedTx) == ter.TesSUCCESS {
		feeDefault = estimateSigningBaseFee(current, parsedTx, feeCfg, uint64(s.configuredFees.Base))
	}

	loadFee, scaleErr := feetrack.ScaleFeeLoad(feeDefault, s.feeTrack, unlimited)
	if scaleErr != nil {
		return 0, fmt.Errorf("autofill fee: %w", scaleErr)
	}
	fee := loadFee
	if s.txQueue != nil {
		feeLevel := s.txQueue.RequiredFeeLevel(current.OpenTxCount())
		escalated := txq.FeeLevel(uint64(feeLevel)-1).ToDrops(baseFee) + 1
		fee = max(fee, escalated)
	}

	ceiling, ok := mulDivU64(feeDefault, uint64(mult), uint64(div))
	if !ok {
		return 0, fmt.Errorf("autofill fee: ceiling overflow (feeDefault=%d)", feeDefault)
	}
	if fee > ceiling {
		return 0, &svcerr.HighFeeError{Fee: fee, Limit: ceiling}
	}

	return fee, nil
}

// FeeTrack returns the LoadFeeTrack backing GetAutofillFee and the
// server_info load_factor_* fields. Used by Adaptor.OnLedgerFullyValidated
// (SetRemoteFee), the overlay TMCluster ingress sink (SetClusterFee),
// the per-close tick in processClosedLedgerLocked (Raise/LowerLocalFee),
// and the RPC LoadFactorFees hook.
func (s *Service) FeeTrack() *feetrack.LoadFeeTrack {
	return s.feeTrack
}

// GetAutofillSequence returns the Sequence a transaction should carry,
// reading the source account under the service RLock so it observes a
// consistent open-ledger snapshot. Mirrors rippled getAutofillSequence
// (Simulate.cpp:37-69):
//
//   - hasTicketSequence true → returns 0 unconditionally; missing account
//     does not error (the ticket itself supplies the sequence)
//   - otherwise reads the account SLE and consults TxQ.NextQueuableSeq so
//     the returned sequence accounts for already-queued transactions
//
// Returns svcerr.ErrAccountMalformed if the address fails to decode and
// svcerr.ErrAccountNotFound when the account is absent and no ticket
// supersedes the requirement.
func (s *Service) GetAutofillSequence(account string, hasTicketSequence bool) (uint32, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	current := s.currentOpenLedgerLocked()
	if current == nil {
		return 0, svcerr.ErrNoOpenLedger
	}

	_, accountIDBytes, decodeErr := addresscodec.DecodeClassicAddressToAccountID(account)
	if decodeErr != nil {
		return 0, fmt.Errorf("%w: %v", svcerr.ErrAccountMalformed, decodeErr)
	}
	var accountID [20]byte
	copy(accountID[:], accountIDBytes)

	data, readErr := current.Read(keylet.Account(accountID))
	if readErr != nil || data == nil {
		if hasTicketSequence {
			return 0, nil
		}
		return 0, svcerr.ErrAccountNotFound
	}

	if hasTicketSequence {
		return 0, nil
	}

	acct, parseErr := state.ParseAccountRoot(data)
	if parseErr != nil {
		return 0, fmt.Errorf("parse account root: %w", parseErr)
	}
	if s.txQueue != nil {
		return s.txQueue.NextQueuableSeq(accountID, acct.Sequence), nil
	}
	return acct.Sequence, nil
}

// estimateSigningBaseFee may use the configured reference fee because it only
// supplies an advisory signing estimate. Admission and application must propagate errors.
func estimateSigningBaseFee(view tx.LedgerView, parsedTx tx.Transaction, cfg tx.EngineConfig, referenceFee uint64) uint64 {
	if parsedTx == nil || parsedTx.GetCommon() == nil || len(parsedTx.GetCommon().Signers) > sign.MaxMultiSigners {
		return referenceFee
	}
	fee, err := sign.CalculateBaseFee(parsedTx, view, cfg)
	if err != nil {
		return referenceFee
	}
	return fee
}

// mulDivU64 returns (a * b) / c; ok=false on uint64 overflow or c == 0.
func mulDivU64(a, b, c uint64) (uint64, bool) {
	if c == 0 {
		return 0, false
	}
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return 0, false
	}
	return lo / c, true
}

// getOpenTransactionLocked looks up a transaction in the authoritative
// open-ledger view. The caller must hold s.mu.RLock or s.mu. Accepted leaves
// carry transaction and metadata; startup replay leaves carry only the raw
// canonical transaction until the ledger closes.
func (s *Service) getOpenTransactionLocked(txHash [32]byte) (*query.TransactionResult, bool, error) {
	if s.openLedgerView == nil {
		return nil, false, nil
	}
	current := s.openLedgerView.Current()
	if current == nil {
		return nil, false, errors.New("open ledger view has no current ledger")
	}

	data, found, err := current.GetTransaction(txHash)
	if err != nil {
		return nil, false, fmt.Errorf("%w: get open-ledger transaction: %v", svcerr.ErrTxnDataCorrupt, err)
	}
	if !found {
		return nil, false, nil
	}

	accepted := ParseAcceptedTransaction(data)
	if err := accepted.ParseError(); err == nil {
		result, err := transactionResultFromRawBlob(accepted.TransactionBlob(), txHash, "open-ledger")
		if err != nil {
			return nil, false, err
		}
		return result, true, nil
	}

	// Startup replay stages canonical transaction bytes without metadata. Try
	// that representation only after the accepted-leaf parser rejects the
	// record, and keep the same parse-and-hash checks used for queued data.
	result, rawErr := transactionResultFromRawBlob(data, txHash, "open-ledger raw")
	if rawErr != nil {
		return nil, false, fmt.Errorf("%w: decode open-ledger transaction: %v; raw transaction: %v", svcerr.ErrTxnDataCorrupt, accepted.ParseError(), rawErr)
	}
	return result, true, nil
}

func transactionResultFromRawBlob(blob []byte, txHash [32]byte, source string) (*query.TransactionResult, error) {
	parsed, err := tx.ParseFromBinary(blob)
	if err != nil {
		return nil, fmt.Errorf("%w: parse %s transaction: %v", svcerr.ErrTxnDataCorrupt, source, err)
	}
	computedHash, err := tx.ComputeTransactionHash(parsed)
	if err != nil {
		return nil, fmt.Errorf("%w: hash %s transaction: %v", svcerr.ErrTxnDataCorrupt, source, err)
	}
	if computedHash != txHash {
		return nil, fmt.Errorf("%w: %s transaction hash mismatch: key=%x computed=%x", svcerr.ErrTxnDataCorrupt, source, txHash, computedHash)
	}
	txData, err := tx.EncodeWithVL(blob)
	if err != nil {
		return nil, fmt.Errorf("%w: encode %s transaction: %v", svcerr.ErrTxnDataCorrupt, source, err)
	}
	return &query.TransactionResult{
		TxData: txData,
		// Transactions outside a closed ledger are not validated and have no
		// ledger metadata. Keep the closed-ledger fields at zero/invalid values.
		TxIndex: invalidTransactionIndex,
	}, nil
}

// GetTransaction retrieves a pending or historical transaction by hash.
func (s *Service) GetTransaction(txHash [32]byte) (*query.TransactionResult, error) {
	result, _, err := s.getTransaction(context.Background(), txHash, nil)
	return result, err
}

func (s *Service) getCachedTransaction(ctx context.Context, txHash [32]byte) (*query.TransactionResult, error) {
	s.mu.RLock()
	openResult, found, openErr := s.getOpenTransactionLocked(txHash)
	queue := s.txQueue
	s.mu.RUnlock()
	if openErr != nil {
		return nil, openErr
	}
	if found {
		return openResult, nil
	}

	historyResult, historyErr := s.getHistoricalTransaction(ctx, txHash)
	if historyErr == nil {
		return historyResult, nil
	}
	if !errors.Is(historyErr, svcerr.ErrTxnNotFound) {
		return nil, historyErr
	}
	if queue != nil {
		if blob, ok := queue.GetTxBlob(txHash); ok {
			return transactionResultFromRawBlob(blob, txHash, "queued")
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.localTxs != nil && s.validatedLedger != nil {
		pending, ok, err := s.localTxs.GetPending(txHash, s.validatedLedger)
		if err != nil {
			return nil, err
		}
		if ok {
			return transactionResultFromRawBlob(pending.Blob, txHash, "held")
		}
	}
	return nil, svcerr.ErrTxnNotFound
}

func (s *Service) getHistoricalTransaction(ctx context.Context, txHash [32]byte) (*query.TransactionResult, error) {
	s.historyComponent.mu.RLock()
	// Look up which ledger contains this transaction
	ledgerSeq, found := s.txIndex[txHash]
	if !found {
		s.historyComponent.mu.RUnlock()
		return nil, svcerr.ErrTxnNotFound
	}

	// Get the ledger
	l, ok := s.ledgerHistory[ledgerSeq]
	s.historyComponent.mu.RUnlock()
	if !ok {
		return nil, svcerr.ErrLedgerNotFound
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	validated := l.IsValidated()
	if tip := s.GetValidatedLedger(); tip != nil && tip.IsValidated() && ledgerSeq <= tip.Sequence() {
		canonical, known, err := s.canonicalValidatedLedgerHash(ctx, tip, ledgerSeq)
		if err != nil {
			return nil, err
		}
		if known {
			if canonical != l.Hash() {
				return nil, svcerr.ErrTxnNotFound
			}
			validated = true
		} else if !validated {
			return nil, svcerr.ErrTxnNotFound
		}
	}

	// Get the transaction data
	txData, found, err := l.GetTransactionContext(ctx, txHash)
	if err != nil {
		return nil, fmt.Errorf("failed to get transaction: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("%w: not found in ledger", svcerr.ErrTxnNotFound)
	}
	// Validated hits still go through SQL. Decode only the result we return.
	return &query.TransactionResult{
		TxData:      txData,
		TxIndex:     invalidTransactionIndex,
		LedgerIndex: ledgerSeq,
		LedgerHash:  l.Hash(),
		Validated:   validated,
		CloseTime:   protocol.RippleSeconds(l.CloseTime()),
	}, nil
}

func prepareCachedTransaction(result *query.TransactionResult) {
	if result.LedgerIndex == 0 {
		return
	}
	if json.Valid(result.TxData) {
		if index, ok := tx.TransactionIndexFromTxWithMetaBlob(result.TxData); ok {
			result.TxIndex = index
		}
		return
	}
	_, meta, err := tx.SplitTxWithMetaBlob(result.TxData)
	if err != nil {
		return
	}
	result.DecodedMeta, result.TxIndex = transactionMetadata(meta)
}

func transactionMetadata(data []byte) (map[string]any, uint32) {
	fields, index, ok := tx.DecodeMetadataWithIndex(data)
	if !ok {
		index = invalidTransactionIndex
	}
	return fields, index
}

func (s *Service) GetLedgerContext(ctx context.Context, sequence uint32) (*query.LedgerContext, error) {
	history, _, expectedHash, complete, err := s.lookupLedgerBySequenceContext(ctx, sequence)
	if err != nil {
		return nil, err
	}
	canonical, known, err := s.canonicalValidatedLedgerHash(ctx, s.GetValidatedLedger(), sequence)
	if err != nil {
		return nil, err
	}
	if known {
		expectedHash = canonical
	}
	haveHash := complete || known
	if history != nil && (haveHash || history.IsValidated()) {
		if context, ok := ledgerContextFromLedger(history, sequence, haveHash, expectedHash); ok {
			return context, nil
		}
	}

	if haveHash {
		s.historyComponent.mu.RLock()
		cached := s.persistedLedgers[expectedHash]
		s.historyComponent.mu.RUnlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cached != nil {
			if context, ok := ledgerContextFromLedger(cached, sequence, true, expectedHash); ok {
				return context, nil
			}
		}
	}

	s.mu.RLock()
	db := s.relationalDB
	nodeStore := s.nodeStore
	s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// NodeStore writes precede relational publication. When completion state
	// supplies the exact canonical hash, a header-only fetch closes that lag
	// without constructing either SHAMap root.
	if haveHash && nodeStore != nil {
		stored, err := s.loadStoredLedgerHeaderByHash(ctx, expectedHash)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err == nil && stored != nil && stored.LedgerIndex == sequence && stored.Hash == expectedHash {
			stillCurrent, err := s.ledgerContextCompletionCurrent(ctx, sequence, complete, stored.Hash)
			if err != nil {
				return nil, err
			}
			if stillCurrent {
				return ledgerContextFromHeader(*stored), nil
			}
		}
	}

	if db == nil {
		return nil, svcerr.ErrLedgerNotFound
	}
	ledgerRepo := db.Ledger()
	if ledgerRepo == nil {
		return nil, svcerr.ErrLedgerNotFound
	}
	info, err := ledgerRepo.GetLedgerInfoBySeq(ctx, relationaldb.LedgerIndex(sequence))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, err
	}
	if info == nil || uint32(info.Sequence) != sequence || (haveHash && [32]byte(info.Hash) != expectedHash) {
		return nil, svcerr.ErrLedgerNotFound
	}
	stillCurrent, err := s.ledgerContextCompletionCurrent(ctx, sequence, complete, [32]byte(info.Hash))
	if err != nil {
		return nil, err
	}
	if !stillCurrent {
		return nil, svcerr.ErrLedgerNotFound
	}
	return &query.LedgerContext{
		Hash:      [32]byte(info.Hash),
		CloseTime: protocol.RippleSeconds(info.CloseTime),
	}, nil
}

func ledgerContextFromHeader(h header.LedgerHeader) *query.LedgerContext {
	return &query.LedgerContext{Hash: h.Hash, CloseTime: protocol.RippleSeconds(h.CloseTime)}
}

func ledgerContextFromLedger(l *ledger.Ledger, sequence uint32, complete bool, expectedHash [32]byte) (*query.LedgerContext, bool) {
	h := l.Header()
	if h.LedgerIndex != sequence || (complete && h.Hash != expectedHash) {
		return nil, false
	}
	return ledgerContextFromHeader(h), true
}

func (s *Service) ledgerContextCompletionCurrent(ctx context.Context, sequence uint32, wasComplete bool, hash [32]byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.completeMu.RLock()
	currentHash, currentComplete := s.completeLedgerHashes[sequence]
	currentComplete = currentComplete && s.completedLedgers != nil && s.completedLedgers.contains(sequence)
	s.completeMu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if wasComplete && !currentComplete {
		return false, nil
	}
	return !currentComplete || currentHash == hash, nil
}

// GetTransactionWithRange returns an unvalidated in-memory transaction before
// consulting the relational transaction table for the requested range.
func (s *Service) GetTransactionWithRange(ctx context.Context, txHash [32]byte, minLedger, maxLedger uint32) (*query.TransactionResult, relationaldb.TxSearchResult, error) {
	return s.getTransaction(ctx, txHash, &relationaldb.LedgerRange{
		Min: relationaldb.LedgerIndex(minLedger),
		Max: relationaldb.LedgerIndex(maxLedger),
	})
}

func (s *Service) getTransaction(ctx context.Context, txHash [32]byte, ledgerRange *relationaldb.LedgerRange) (*query.TransactionResult, relationaldb.TxSearchResult, error) {
	result, searched, err := s.findTransaction(ctx, txHash, ledgerRange)
	if !errors.Is(err, svcerr.ErrTxnNotFound) {
		return result, searched, err
	}
	blob, ok := s.processedTxs.get(txHash, time.Now())
	if !ok {
		return nil, searched, err
	}
	result, err = transactionResultFromRawBlob(blob, txHash, "processed")
	return result, relationaldb.TxSearchAll, err
}

func (s *Service) findTransaction(ctx context.Context, txHash [32]byte, ledgerRange *relationaldb.LedgerRange) (*query.TransactionResult, relationaldb.TxSearchResult, error) {
	cached, cacheErr := s.getCachedTransaction(ctx, txHash)
	if cacheErr != nil && !errors.Is(cacheErr, svcerr.ErrTxnNotFound) {
		return nil, relationaldb.TxSearchUnknown, cacheErr
	}
	s.mu.RLock()
	db := s.relationalDB
	s.mu.RUnlock()
	if cacheErr == nil && !cached.Validated {
		prepareCachedTransaction(cached)
		return cached, relationaldb.TxSearchAll, nil
	}
	if db == nil || db.Transaction() == nil {
		if cacheErr == nil {
			prepareCachedTransaction(cached)
		}
		return cached, relationaldb.TxSearchUnknown, cacheErr
	}

	dbResult, searched, err := db.Transaction().GetTransaction(ctx, relationaldb.Hash(txHash), ledgerRange)
	if err != nil {
		return nil, searched, err
	}
	if dbResult == nil && cacheErr == nil && cached.Validated {
		// Validation can publish the ledger before its queued SQL write completes.
		if err := s.flushPersists(ctx); err != nil {
			return nil, searched, err
		}
		dbResult, searched, err = db.Transaction().GetTransaction(ctx, relationaldb.Hash(txHash), ledgerRange)
		if err != nil {
			return nil, searched, err
		}
	}
	if dbResult == nil {
		if cacheErr == nil && s.cachedCanonicalResident(cached) {
			prepareCachedTransaction(cached)
			return cached, searched, nil
		}
		return nil, searched, svcerr.ErrTxnNotFound
	}

	vlTx, err := tx.EncodeWithVL(dbResult.RawTxn)
	if err != nil {
		return nil, searched, fmt.Errorf("encode transaction length: %w", err)
	}
	vlMeta, err := tx.EncodeWithVL(dbResult.TxnMeta)
	if err != nil {
		return nil, searched, fmt.Errorf("encode transaction metadata length: %w", err)
	}
	txData := make([]byte, 0, len(vlTx)+len(vlMeta))
	txData = append(txData, vlTx...)
	txData = append(txData, vlMeta...)

	decodedMeta, txIndex := transactionMetadata(dbResult.TxnMeta)
	var ledgerHash [32]byte
	var closeTime int64
	validated := false
	if ledgerRepo := db.Ledger(); ledgerRepo != nil && dbResult.LedgerSeq != 0 {
		ledgerInfo, ledgerErr := ledgerRepo.GetLedgerInfoBySeq(ctx, dbResult.LedgerSeq)
		if ledgerErr != nil {
			return nil, searched, fmt.Errorf("get transaction ledger: %w", ledgerErr)
		}
		if ledgerInfo == nil {
			return nil, searched, errors.New("get transaction ledger: missing ledger header")
		}
		ledgerHash = [32]byte(ledgerInfo.Hash)
		closeTime = protocol.RippleSeconds(ledgerInfo.CloseTime)
		validated = dbResult.Status == "validated"
		tip := s.GetValidatedLedger()
		canonical, known, canonicalErr := s.canonicalValidatedLedgerHash(ctx, tip, uint32(dbResult.LedgerSeq))
		if canonicalErr != nil {
			return nil, searched, canonicalErr
		}
		if known && canonical != ledgerHash {
			return nil, searched, svcerr.ErrTxnNotFound
		}
	}

	return &query.TransactionResult{
		TxData:      txData,
		DecodedMeta: decodedMeta,
		LedgerIndex: uint32(dbResult.LedgerSeq),
		LedgerHash:  ledgerHash,
		Validated:   validated,
		TxIndex:     txIndex,
		CloseTime:   closeTime,
	}, searched, nil
}

func (s *Service) cachedCanonicalResident(result *query.TransactionResult) bool {
	if result == nil || !result.Validated || result.LedgerIndex == 0 {
		return false
	}
	s.historyComponent.mu.RLock()
	l := s.ledgerHistory[result.LedgerIndex]
	s.historyComponent.mu.RUnlock()
	return l != nil && !l.IsValidated() && l.Hash() == result.LedgerHash
}

// SimulateTransaction runs a transaction against a snapshot of the open ledger
// without committing changes. Returns the result and metadata.
func (s *Service) SimulateTransaction(transaction tx.Transaction) (*query.SubmitResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.openLedgerView == nil {
		return nil, svcerr.ErrNoOpenLedger
	}
	current := s.openLedgerView.Current()
	if current == nil {
		return nil, svcerr.ErrNoOpenLedger
	}

	// Fork both the open ledger and TxQ before applying. The simulation must see
	// the same fee and queue admission state as submission while keeping every
	// state and queue mutation private to this request.
	simView, err := current.MutableSnapshot()
	if err != nil {
		return nil, fmt.Errorf("failed to create ledger snapshot: %w", err)
	}
	simQueue := s.txQueue
	if simQueue == nil {
		queueConfig := txq.DefaultConfig()
		if s.config.Standalone {
			queueConfig = txq.StandaloneConfig()
		}
		if s.config.TxQ != nil {
			queueConfig = *s.config.TxQ
		}
		simQueue, err = txq.New(queueConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create transaction queue snapshot: %w", err)
		}
	} else {
		simQueue, err = simQueue.Fork()
		if err != nil {
			return nil, fmt.Errorf("failed to create transaction queue snapshot: %w", err)
		}
	}

	// Read fee settings from the FeeSettings SLE in the open ledger
	simBaseFee, simReserveBase, simReserveIncrement := readFeesFromLedger(current)
	rules := current.Rules()
	if rules == nil {
		rules = s.currentOpenLedgerRulesLocked()
	}

	applyConfig := openledger.ApplyConfig{
		BaseFee:          simBaseFee,
		ReserveBase:      simReserveBase,
		ReserveIncrement: simReserveIncrement,
		LedgerSequence:   current.Sequence(),
		ParentCloseTime:  protocol.ToRippleTime(current.ParentCloseTime()),
		NetworkID:        s.config.NetworkID,
		Logger:           s.config.Logger,
		Rules:            rules,
		ApplyFlags:       tx.TapDRY_RUN,
		FeeTrack:         s.feeTrack,
	}
	adapter := openledger.NewTxqAdapter(simView, applyConfig)
	queueResult := simQueue.Apply(adapter, transaction, [32]byte{}, [20]byte{})
	applyResult := tx.ApplyResult{
		Result:  queueResult.Result,
		Applied: queueResult.Applied,
		Message: queueResult.Result.Message(),
	}
	if last := adapter.LastApplyResult(); last != nil && last.Result == queueResult.Result {
		applyResult = *last
	}

	result := &query.SubmitResult{
		Result:                 applyResult.Result,
		Applied:                applyResult.Applied,
		Fee:                    applyResult.Fee,
		Metadata:               applyResult.Metadata,
		Message:                applyResult.Message,
		CurrentLedger:          current.Sequence(),
		CurrentLedgerCloseTime: protocol.RippleSeconds(current.CloseTime()),
		ValidatedLedger:        0,
	}

	if s.validatedLedger != nil {
		result.ValidatedLedger = s.validatedLedger.Sequence()
	}

	return result, nil
}

// UseTxTables reports whether the transaction tables backing the
// tx-history queries below are available, i.e. a relational DB is
// configured. Mirrors rippled config().useTxTables().
func (s *Service) UseTxTables() bool {
	return s.relationalDB != nil
}

// GetAccountTransactionsWithDelegate retrieves delegated transaction history
// for an account.
func (s *Service) GetAccountTransactionsWithDelegate(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *relationaldb.AccountTxMarker, forward bool, delegate *relationaldb.AccountTxDelegateFilter) (*query.AccountTxResult, error) {
	return s.getAccountTransactions(ctx, account, ledgerMin, ledgerMax, limit, marker, forward, delegate)
}

func (s *Service) getAccountTransactions(ctx context.Context, account string, ledgerMin, ledgerMax int64, limit uint32, marker *relationaldb.AccountTxMarker, forward bool, delegate *relationaldb.AccountTxDelegateFilter) (*query.AccountTxResult, error) {
	// Snapshot the validated-seq bound under the lock, then release it before
	// the DB pages: relationalDB is immutable and the query needs no other
	// service state, so holding s.mu across the I/O would block consensus close
	// on a slow page. A slightly-stale validated bound is acceptable here.
	s.mu.RLock()
	hasValidated := s.validatedLedger != nil
	var validatedSeq uint32
	if hasValidated {
		validatedSeq = s.validatedLedger.Sequence()
	}
	s.mu.RUnlock()

	// If no RelationalDB, return error
	if s.relationalDB == nil {
		return nil, svcerr.ErrTxHistoryUnavailable
	}

	// Decode account address
	_, accountIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(account)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", svcerr.ErrAccountMalformed, err)
	}
	var accountID relationaldb.AccountID
	copy(accountID[:], accountIDBytes)

	// Set defaults
	if limit == 0 {
		limit = 200
	}

	// Determine ledger range.
	// When ledgerMin <= 0, use 1 (earliest possible ledger).
	// When ledgerMax <= 0, use the validated ledger sequence.
	minLedger := relationaldb.LedgerIndex(1)
	if ledgerMin > 0 {
		minLedger = relationaldb.LedgerIndex(ledgerMin)
	}

	var maxLedger relationaldb.LedgerIndex
	if ledgerMax > 0 {
		maxLedger = relationaldb.LedgerIndex(ledgerMax)
	} else if hasValidated {
		maxLedger = relationaldb.LedgerIndex(validatedSeq)
	} else {
		maxLedger = relationaldb.LedgerIndex(0xFFFFFFFF)
	}

	// Clamp max to validated ledger
	if hasValidated && maxLedger > relationaldb.LedgerIndex(validatedSeq) {
		maxLedger = relationaldb.LedgerIndex(validatedSeq)
	}

	options := relationaldb.AccountTxPageOptions{
		Account:   accountID,
		MinLedger: minLedger,
		MaxLedger: maxLedger,
		Marker:    marker,
		Limit:     limit,
		Delegate:  delegate,
	}

	var txResult *relationaldb.AccountTxResult
	if forward {
		txResult, err = s.relationalDB.AccountTransaction().GetOldestAccountTxsPage(ctx, options)
	} else {
		txResult, err = s.relationalDB.AccountTransaction().GetNewestAccountTxsPage(ctx, options)
	}
	if err != nil {
		return nil, err
	}

	// Convert to result
	result := &query.AccountTxResult{
		Account:      account,
		LedgerMin:    uint32(txResult.LedgerRange.Min),
		LedgerMax:    uint32(txResult.LedgerRange.Max),
		Limit:        txResult.Limit,
		Marker:       txResult.Marker,
		Transactions: make([]query.AccountTransaction, 0, len(txResult.Transactions)),
		Validated:    true,
	}

	for _, txInfo := range txResult.Transactions {
		result.Transactions = append(result.Transactions, query.AccountTransaction{
			Hash:        [32]byte(txInfo.Hash),
			LedgerIndex: uint32(txInfo.LedgerSeq),
			TxnSeq:      txInfo.TxnSeq,
			TxBlob:      txInfo.RawTxn,
			Meta:        txInfo.TxnMeta,
		})
	}

	return result, nil
}

// GetTransactionHistory retrieves recent transactions.
// The supplied ctx is forwarded to the relational DB query.
func (s *Service) GetTransactionHistory(ctx context.Context, startIndex uint32) (*query.TxHistoryResult, error) {
	// relationalDB is set once at construction; this read-only query touches no
	// mutable service state, so it must not hold s.mu while the DB pages — a
	// slow page would otherwise block consensus close.
	if s.relationalDB == nil {
		return nil, svcerr.ErrTxHistoryUnavailable
	}

	txInfos, err := s.relationalDB.Transaction().GetTxHistory(ctx, relationaldb.LedgerIndex(startIndex), 20)
	if err != nil {
		return nil, err
	}

	result := &query.TxHistoryResult{
		Index:        startIndex,
		Transactions: make([]query.AccountTransaction, 0, len(txInfos)),
	}

	for _, txInfo := range txInfos {
		result.Transactions = append(result.Transactions, query.AccountTransaction{
			Hash:        [32]byte(txInfo.Hash),
			LedgerIndex: uint32(txInfo.LedgerSeq),
			TxBlob:      txInfo.RawTxn,
			Meta:        txInfo.TxnMeta,
		})
	}

	return result, nil
}
