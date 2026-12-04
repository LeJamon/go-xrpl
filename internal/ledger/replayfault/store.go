// Package replayfault records replay failures that must stop signing and
// proposal publication until the affected state has been independently
// verified.
package replayfault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Class identifies the kind of replay failure that was observed.
type Class string

const (
	MissingState          Class = "missing_state"
	CorruptState          Class = "corrupt_state"
	ExecutionDisagreement Class = "execution_disagreement"
	TransientAcquisition  Class = "transient_acquisition"
	Unclassified          Class = "unclassified"
)

// Fault is the durable description of an unresolved replay failure.
type Fault struct {
	AcquisitionAttempts int             `json:"acquisition_attempts,omitempty"`
	AcquisitionError    string          `json:"acquisition_error,omitempty"`
	RecoveryError       string          `json:"recovery_error,omitempty"`
	BlockedReason       string          `json:"blocked_reason,omitempty"`
	OperatorAction      string          `json:"operator_action,omitempty"`
	ID                  string          `json:"id"`
	Class               Class           `json:"class"`
	ParentHash          [32]byte        `json:"parent_hash"`
	TargetHash          [32]byte        `json:"target_hash"`
	Sequence            uint32          `json:"sequence"`
	Message             string          `json:"message"`
	Revision            string          `json:"revision"`
	CreatedAt           time.Time       `json:"created_at"`
	Evidence            json.RawMessage `json:"evidence,omitempty"`
	Attempts            int             `json:"attempts"`
	// Authenticated records that trusted validators reached quorum on
	// TargetHash. Once set it is never cleared, so recovery does not depend
	// on validations that have since expired.
	Authenticated bool `json:"authenticated,omitempty"`
}

// RecoveryProgress describes the current or most recent explicit
// revalidation attempt and any durable blocker requiring operator action.
type RecoveryProgress struct {
	AcquisitionAttempts int       `json:"acquisition_attempts,omitempty"`
	AcquisitionError    string    `json:"acquisition_error,omitempty"`
	BlockedReason       string    `json:"blocked_reason,omitempty"`
	InFlight            bool      `json:"in_flight"`
	ID                  string    `json:"id,omitempty"`
	OperatorAction      string    `json:"operator_action,omitempty"`
	Generation          uint64    `json:"generation,omitempty"`
	Attempts            int       `json:"attempts,omitempty"`
	StartedAt           time.Time `json:"started_at,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
}

// MarshalJSON omits the zero start time, which keeps healthy status output
// compact while retaining a concrete time.Time API for callers.
func (p RecoveryProgress) MarshalJSON() ([]byte, error) {
	var startedAt *time.Time
	if !p.StartedAt.IsZero() {
		started := p.StartedAt
		startedAt = &started
	}
	return json.Marshal(struct {
		AcquisitionAttempts int        `json:"acquisition_attempts,omitempty"`
		AcquisitionError    string     `json:"acquisition_error,omitempty"`
		BlockedReason       string     `json:"blocked_reason,omitempty"`
		InFlight            bool       `json:"in_flight"`
		ID                  string     `json:"id,omitempty"`
		OperatorAction      string     `json:"operator_action,omitempty"`
		Generation          uint64     `json:"generation,omitempty"`
		Attempts            int        `json:"attempts,omitempty"`
		StartedAt           *time.Time `json:"started_at,omitempty"`
		LastError           string     `json:"last_error,omitempty"`
	}{
		AcquisitionAttempts: p.AcquisitionAttempts,
		AcquisitionError:    p.AcquisitionError,
		BlockedReason:       p.BlockedReason,
		InFlight:            p.InFlight,
		ID:                  p.ID,
		OperatorAction:      p.OperatorAction,
		Generation:          p.Generation,
		Attempts:            p.Attempts,
		StartedAt:           startedAt,
		LastError:           p.LastError,
	})
}

// Status is a point-in-time view of the replay fault gate.
type Status struct {
	TransitionVerification string           `json:"transition_verification"`
	LastTransitionHash     [32]byte         `json:"last_transition_hash"`
	FollowerMode           bool             `json:"follower_mode"`
	Fault                  *Fault           `json:"fault,omitempty"`
	Blocked                bool             `json:"blocked"`
	Recovery               RecoveryProgress `json:"recovery"`
	PersistenceError       error            `json:"-"`
	// These private fields let validation callbacks observe the active replay
	// identity without copying large evidence payloads.
	authenticationTarget quorumLedger
	retryAuthentication  bool
}

// MarshalJSON keeps errors concise and makes status suitable for diagnostics.
func (s Status) MarshalJSON() ([]byte, error) {
	persistenceError := ""
	if s.PersistenceError != nil {
		persistenceError = s.PersistenceError.Error()
	}
	return json.Marshal(struct {
		TransitionVerification string           `json:"transition_verification"`
		LastTransitionHash     [32]byte         `json:"last_transition_hash"`
		FollowerMode           bool             `json:"follower_mode"`
		Fault                  *Fault           `json:"fault,omitempty"`
		Blocked                bool             `json:"blocked"`
		Recovery               RecoveryProgress `json:"recovery"`
		PersistenceError       string           `json:"persistence_error,omitempty"`
	}{
		TransitionVerification: s.TransitionVerification,
		LastTransitionHash:     s.LastTransitionHash,
		FollowerMode:           s.FollowerMode,
		Fault:                  s.Fault,
		Blocked:                s.Blocked,
		Recovery:               s.Recovery,
		PersistenceError:       persistenceError,
	})
}

var (
	// ErrBlocked is returned when a caller tries to validate or publish while
	// an unresolved fault is present.
	ErrBlocked = errors.New("replay fault store is blocked")
	// ErrReplayInProgress is returned when another transition owns the durable intent.
	ErrReplayInProgress = errors.New("replay transition is already in progress")
	// ErrNoFault is returned when revalidation is requested without a fault.
	ErrNoFault = errors.New("replay fault store has no fault")
	// ErrFaultIDMismatch identifies a stale or unknown fault ID.
	ErrFaultIDMismatch = errors.New("replay fault ID does not match")
	// ErrRevalidationInProgress prevents multiple recovery callbacks from
	// racing to clear one fault.
	ErrRevalidationInProgress = errors.New("replay fault revalidation is already in progress")
	// ErrStaleRevalidation means a fault update intervened in recovery.
	ErrStaleRevalidation = errors.New("replay fault revalidation is stale")
	// ErrVerifierRequired prevents callers from clearing a fault without an
	// independent verification callback.
	ErrVerifierRequired = errors.New("replay fault verifier is required")
)

type recoveryState struct {
	RecoveryProgress
}

// quorumWindow bounds how many recent quorum-validated ledgers are kept so a
// replay that fails shortly after its target was validated is authenticated.
const quorumWindow = 256

type quorumLedger struct {
	seq  uint32
	hash [32]byte
}

// Store durably records at most one unresolved replay fault. Its zero value is
// usable as an in-memory store; Open is preferred when loading persisted state.
type Store struct {
	// mu serializes all journal state and I/O. Observers only read published,
	// whose fault and evidence are immutable. operation remains the authority
	// for signing; a healthy observation alone never authorizes publication.
	mu        sync.Mutex
	published atomic.Pointer[Status]
	lockedAt  time.Time

	// operation serializes validator callbacks with mutations that can gate or
	// clear signing and proposal publication.
	operation           sync.RWMutex
	path                string
	fault               *Fault
	pending             *Fault
	blocked             bool
	generation          uint64
	recovery            recoveryState
	persistenceErr      error
	retryAuthentication bool

	// quorumMu guards quorum independently of journal I/O. Matching callbacks
	// may take mu for a durable marker write, but never hold quorumMu during I/O.
	quorumMu   sync.Mutex
	quorum     [quorumWindow]quorumLedger
	quorumNext int
	quorumTip  uint32
}

// Open loads a fault store. An empty path creates an in-memory store. A
// malformed or unreadable durable file returns both a blocked store and the
// load error so callers cannot accidentally proceed in a healthy state.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	defer s.publishLocked()
	if path == "" {
		return s, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		s.blocked = true
		s.persistenceErr = fmt.Errorf("load replay fault store: %w", err)
		return s, s.persistenceErr
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return s, nil
	}

	var fault Fault
	if err := json.Unmarshal(data, &fault); err != nil {
		s.blocked = true
		s.persistenceErr = fmt.Errorf("decode replay fault store: %w", err)
		return s, s.persistenceErr
	}
	if fault.ID == "" {
		s.blocked = true
		s.persistenceErr = errors.New("decode replay fault store: missing fault ID")
		return s, s.persistenceErr
	}
	if fault.Class == "" {
		fault.Class = Unclassified
	}
	fault.Evidence = cloneRaw(fault.Evidence)
	s.fault = &fault
	s.recovery.LastError = fault.RecoveryError
	s.recovery.Attempts = fault.Attempts
	s.blocked = true
	s.generation = 1
	return s, nil
}

// BeginReplay persists the transition before execution. An interrupted replay
// loads as an unresolved fault; a failed write prevents execution from starting.
func (s *Store) BeginReplay(fault Fault) (string, error) {
	if s == nil {
		return "", ErrBlocked
	}
	s.lockOperation()
	defer s.operation.Unlock()
	s.lockState()
	defer s.unlockState()
	if s.blocked {
		return "", ErrBlocked
	}
	if s.pending != nil {
		return "", ErrReplayInProgress
	}
	normalized, err := normalizeFault(fault)
	if err != nil {
		return "", err
	}
	normalized.Class = Unclassified
	normalized.Message = "replay transition interrupted before verification completed"
	s.retryAuthentication = false
	s.pending = &normalized
	s.publishLocked()
	normalized.Authenticated = normalized.Authenticated || s.quorumValidated(normalized.Sequence, normalized.TargetHash)
	if err := s.persistLocked(s.pending); err != nil {
		s.fault = s.pending
		s.pending = nil
		s.blocked = true
		s.persistenceErr = err
		s.generation++
		return "", err
	}
	s.generation++
	return normalized.ID, nil
}

// FailReplay latches the gate before enriching an already durable intent.
func (s *Store) FailReplay(id string, fault Fault) error {
	if s == nil {
		return ErrBlocked
	}
	s.lockOperation()
	defer s.operation.Unlock()
	s.lockState()
	defer s.unlockState()
	if s.pending == nil || id == "" || s.pending.ID != id {
		return ErrFaultIDMismatch
	}
	intent := s.pending
	fault.ID = intent.ID
	fault.ParentHash = intent.ParentHash
	fault.TargetHash = intent.TargetHash
	fault.Sequence = intent.Sequence
	fault.CreatedAt = intent.CreatedAt
	fault.Revision = intent.Revision
	if fault.Class == "" {
		fault.Class = Unclassified
	}
	if fault.Evidence == nil {
		fault.Evidence = intent.Evidence
	}
	fault.Authenticated = fault.Authenticated || intent.Authenticated
	s.fault = cloneFault(&fault)
	s.pending = nil
	s.retryAuthentication = false
	s.blocked = true
	s.generation++
	s.fault.Authenticated = s.fault.Authenticated || s.quorumValidated(s.fault.Sequence, s.fault.TargetHash)
	s.persistenceErr = s.persistLocked(s.fault)
	return s.persistenceErr
}

// Authenticate records that trusted validators reached quorum on hash at seq
// and marks a matching replay record authenticated. It does not invalidate a
// recovery in flight, because authentication only adds trust.
func (s *Store) Authenticate(seq uint32, hash [32]byte) error {
	if s == nil || seq == 0 || hash == ([32]byte{}) {
		return nil
	}
	target := quorumLedger{seq: seq, hash: hash}
	s.quorumMu.Lock()
	s.quorumTip = max(s.quorumTip, seq)
	if s.quorumTip-seq < quorumWindow && !slices.Contains(s.quorum[:], target) {
		s.quorum[s.quorumNext] = target
		s.quorumNext = (s.quorumNext + 1) % len(s.quorum)
	}
	s.quorumMu.Unlock()

	status := s.observed()
	if status.authenticationTarget != target && !status.retryAuthentication {
		return nil
	}

	s.lockState()
	defer s.unlockState()
	active := s.activeRecordLocked()
	if active == nil {
		return nil
	}
	if !s.retryAuthentication && (active.Authenticated || active.Sequence != seq || active.TargetHash != hash) {
		return nil
	}
	active.Authenticated = true
	s.persistenceErr = s.persistLocked(active)
	return s.persistenceErr
}

func (s *Store) activeRecordLocked() *Fault {
	if s.fault != nil {
		return s.fault
	}
	return s.pending
}

func (s *Store) quorumValidated(seq uint32, hash [32]byte) bool {
	s.quorumMu.Lock()
	defer s.quorumMu.Unlock()
	return seq != 0 && seq <= s.quorumTip && s.quorumTip-seq < quorumWindow &&
		slices.Contains(s.quorum[:], quorumLedger{seq: seq, hash: hash})
}

// CompleteReplay clears an intent only after its transition was verified.
func (s *Store) CompleteReplay(id string) error {
	return s.clearReplayIntent(id)
}

// CancelReplay clears an intent after its owner has discarded the private
// replay without publishing it. A failed durable clear keeps validation blocked.
func (s *Store) CancelReplay(id string) error {
	return s.clearReplayIntent(id)
}

func (s *Store) clearReplayIntent(id string) error {
	if s == nil {
		return ErrBlocked
	}
	s.lockOperation()
	defer s.operation.Unlock()
	s.lockState()
	defer s.unlockState()
	if s.blocked {
		return ErrBlocked
	}
	if s.pending == nil || id == "" || s.pending.ID != id {
		return ErrFaultIDMismatch
	}
	if err := clearDurable(s.path, *s.pending); err != nil {
		s.fault = s.pending
		s.pending = nil
		s.blocked = true
		s.persistenceErr = err
		s.generation++
		return err
	}
	s.pending = nil
	s.retryAuthentication = false
	s.persistenceErr = nil
	s.generation++
	return nil
}

// ReserveAcquisition persists the retry budget before network work begins.
func (s *Store) ReserveAcquisition(id string, limit int) error {
	s.lockOperation()
	defer s.operation.Unlock()
	s.lockState()
	defer s.unlockState()
	if s.fault == nil {
		return ErrNoFault
	}
	if s.fault.ID != id {
		return ErrFaultIDMismatch
	}
	if s.fault.AcquisitionAttempts >= limit {
		return errors.New("replay acquisition budget exhausted")
	}
	s.fault.AcquisitionAttempts++
	s.generation++
	if err := s.persistLocked(s.fault); err != nil {
		s.persistenceErr = err
		return err
	}
	s.persistenceErr = nil
	return nil
}

// Update enriches the current fault without changing its identity, creation
// time, or recovery attempt count. It invalidates any revalidation in flight.
func (s *Store) Update(id string, fault Fault) error {
	if s == nil {
		return ErrNoFault
	}
	s.lockOperation()
	defer s.operation.Unlock()

	s.lockState()
	defer s.unlockState()
	if s.fault == nil {
		if s.blocked {
			return ErrBlocked
		}
		return ErrNoFault
	}
	if id == "" || s.fault.ID != id {
		return fmt.Errorf("%w: %q", ErrFaultIDMismatch, id)
	}

	next := fault
	next.ID = s.fault.ID
	next.ParentHash = s.fault.ParentHash
	next.TargetHash = s.fault.TargetHash
	next.Sequence = s.fault.Sequence
	next.CreatedAt = s.fault.CreatedAt
	next.Attempts = s.fault.Attempts
	next.AcquisitionAttempts = max(next.AcquisitionAttempts, s.fault.AcquisitionAttempts)
	next.Authenticated = next.Authenticated || s.fault.Authenticated
	if next.BlockedReason == "" {
		next.BlockedReason = s.fault.BlockedReason
	}
	if next.OperatorAction == "" {
		next.OperatorAction = s.fault.OperatorAction
	}
	if next.Class == "" {
		next.Class = s.fault.Class
	}
	if next.Revision == "" {
		next.Revision = s.fault.Revision
	}
	next.Evidence = cloneRaw(next.Evidence)
	s.fault = cloneFault(&next)
	s.blocked = true
	s.recovery.LastError = next.RecoveryError
	s.generation++
	if err := s.persistLocked(s.fault); err != nil {
		s.persistenceErr = err
		return err
	}
	s.persistenceErr = nil
	return nil
}

// Snapshot returns a deep copy of the unresolved fault, or nil when none is
// recorded.
func (s *Store) Snapshot() *Fault {
	if s == nil {
		return nil
	}
	return cloneFault(s.observed().Fault)
}

// Blocked is an advisory gate observation. WithValidator must authorize actual
// signing and proposal publication under the operation fence.
func (s *Store) Blocked() bool {
	started := time.Now()
	defer func() { gateObservationTiming.Observe(time.Since(started).Seconds()) }()
	return s.observed().Blocked
}

// Status returns a deep point-in-time view without waiting for journal I/O.
func (s *Store) Status() Status {
	status := s.observed()
	status.Fault = faultSummary(status.Fault)
	return status
}

func (s *Store) observed() Status {
	if s == nil {
		return Status{Blocked: true, PersistenceError: ErrBlocked}
	}
	if status := s.published.Load(); status != nil {
		return *status
	}
	return Status{}
}

func (s *Store) publishLocked() {
	recovery := s.recovery.RecoveryProgress
	if s.fault != nil {
		if recovery.LastError == "" {
			recovery.LastError = s.fault.RecoveryError
		}
		recovery.BlockedReason = s.fault.BlockedReason
		recovery.OperatorAction = s.fault.OperatorAction
	}
	var authenticationTarget quorumLedger
	if active := s.activeRecordLocked(); active != nil {
		authenticationTarget = quorumLedger{seq: active.Sequence, hash: active.TargetHash}
	}
	s.published.Store(&Status{
		Fault:                cloneFault(s.fault),
		Blocked:              s.blocked,
		Recovery:             recovery,
		PersistenceError:     s.persistenceErr,
		authenticationTarget: authenticationTarget,
		retryAuthentication:  s.retryAuthentication,
	})
}

func (s *Store) lockState() {
	started := time.Now()
	s.mu.Lock()
	s.lockedAt = time.Now()
	stateWaitTiming.Observe(s.lockedAt.Sub(started).Seconds())
}

func (s *Store) unlockState() {
	s.publishLocked()
	held := time.Since(s.lockedAt)
	s.mu.Unlock()
	stateHoldTiming.Observe(held.Seconds())
}

func (s *Store) lockOperation() {
	started := time.Now()
	s.operation.Lock()
	mutationFenceTiming.Observe(time.Since(started).Seconds())
}

// WithValidator serializes fn with fault-journal mutations. A blocked store
// rejects fn; a pending replay has not established a fault yet.
func (s *Store) WithValidator(fn func() error) error {
	if s == nil {
		return ErrBlocked
	}
	if fn == nil {
		return ErrVerifierRequired
	}
	started := time.Now()
	s.operation.RLock()
	validatorFenceTiming.Observe(time.Since(started).Seconds())
	defer s.operation.RUnlock()

	if s.Blocked() {
		return ErrBlocked
	}
	return fn()
}

// Revalidate runs one explicit verification attempt. The callback is always
// required and runs without either store mutex held. A successful callback
// only clears the gate when no fault update intervened and the durable
// clear completed.
func (s *Store) Revalidate(ctx context.Context, id string, verify func(context.Context, Fault) error) error {
	if s == nil {
		return ErrBlocked
	}
	if verify == nil {
		return ErrVerifierRequired
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.lockState()
	if s.fault == nil {
		if s.blocked {
			s.unlockState()
			return ErrBlocked
		}
		s.unlockState()
		return ErrNoFault
	}
	if s.recovery.InFlight {
		s.unlockState()
		return ErrRevalidationInProgress
	}
	if id == "" || s.fault.ID != id {
		s.unlockState()
		return fmt.Errorf("%w: %q", ErrFaultIDMismatch, id)
	}

	s.fault.Attempts++
	s.fault.RecoveryError = ""
	generation := s.generation
	fault := *cloneFault(s.fault)
	s.recovery = recoveryState{RecoveryProgress: RecoveryProgress{
		InFlight:   true,
		ID:         id,
		Generation: generation,
		Attempts:   fault.Attempts,
		StartedAt:  time.Now().UTC(),
	}}
	if err := s.persistLocked(s.fault); err != nil {
		s.persistenceErr = err
	}
	s.unlockState()

	err := runVerifier(ctx, fault, verify)
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		s.lockState()
		defer s.unlockState()
		s.recovery.InFlight = false
		if s.fault == nil || s.fault.ID != id {
			if s.recovery.LastError == "" {
				s.recovery.LastError = ErrStaleRevalidation.Error()
			}
			return errors.Join(ErrStaleRevalidation, err)
		}
		if s.generation != generation {
			err = errors.Join(ErrStaleRevalidation, err)
			if s.recovery.LastError != "" {
				return err
			}
		}
		s.recovery.LastError = err.Error()
		s.fault.RecoveryError = err.Error()
		if persistErr := s.persistLocked(s.fault); persistErr != nil {
			s.persistenceErr = persistErr
		}
		return err
	}

	// Take the operation write lock before checking generation and clearing so
	// a validator callback cannot overlap the durable unblock.
	s.lockOperation()
	defer s.operation.Unlock()
	s.lockState()
	defer s.unlockState()
	if s.fault == nil || s.fault.ID != id || s.generation != generation {
		err := ErrStaleRevalidation
		s.recovery.InFlight = false
		s.recovery.LastError = err.Error()
		return err
	}
	faultToArchive := *s.fault
	if err := archiveDurable(s.path, faultToArchive); err != nil {
		s.persistenceErr = err
		s.recovery.InFlight = false
		s.recovery.LastError = err.Error()
		return err
	}
	if err := clearDurable(s.path, faultToArchive); err != nil {
		s.persistenceErr = err
		s.recovery.InFlight = false
		s.recovery.LastError = err.Error()
		return err
	}
	s.fault = nil
	s.retryAuthentication = false
	s.blocked = false
	s.persistenceErr = nil
	s.recovery.InFlight = false
	s.recovery.LastError = ""
	return nil
}

func normalizeFault(fault Fault) (Fault, error) {
	if fault.Class == "" {
		fault.Class = Unclassified
	}
	if fault.ID == "" {
		id, err := newID()
		if err != nil {
			return fault, fmt.Errorf("generate replay fault ID: %w", err)
		}
		fault.ID = id
	}
	if fault.CreatedAt.IsZero() {
		fault.CreatedAt = time.Now().UTC()
	}
	if fault.Revision == "" {
		fault.Revision = buildRevision()
	}
	fault.Evidence = cloneRaw(fault.Evidence)
	return fault, nil
}

func newID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && setting.Value != "" {
			return setting.Value
		}
	}
	return "unknown"
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	copyOfRaw := make(json.RawMessage, len(raw))
	copy(copyOfRaw, raw)
	return copyOfRaw
}

func cloneFault(fault *Fault) *Fault {
	if fault == nil {
		return nil
	}
	copyOfFault := *fault
	copyOfFault.Evidence = cloneRaw(fault.Evidence)
	return &copyOfFault
}

func (s *Store) persistLocked(fault *Fault) error {
	s.publishLocked()
	if s.path == "" {
		s.retryAuthentication = false
		return nil
	}
	err := writeAtomic(s.path, fault)
	s.retryAuthentication = err != nil && fault.Authenticated
	return err
}

func archiveDurable(path string, fault Fault) error {
	if path == "" {
		return nil
	}
	return writeAtomic(path+"."+fault.ID+".resolved", &fault)
}

func writeAtomic(path string, value any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create replay fault directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create replay fault temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set replay fault temporary file mode: %w", err)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("encode replay fault: %w", err)
	}
	if _, err := writeFileFn(tmp, data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write replay fault: %w", err)
	}
	started := time.Now()
	syncErr := syncFileFn(tmp)
	fileSyncTiming.Observe(time.Since(started).Seconds())
	if err := syncErr; err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync replay fault: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close replay fault temporary file: %w", err)
	}
	if err := renameFileFn(tmpPath, path); err != nil {
		return fmt.Errorf("publish replay fault: %w", err)
	}
	committed = true
	started = time.Now()
	syncErr = syncDirectoryFn(dir)
	directorySyncTiming.Observe(time.Since(started).Seconds())
	if err := syncErr; err != nil {
		return fmt.Errorf("sync replay fault directory: %w", err)
	}
	return nil
}

func clearDurable(path string, fault Fault) error {
	if path == "" {
		return nil
	}
	if err := writeAtomic(path, nil); err != nil {
		restoreErr := writeAtomic(path, &fault)
		if restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore replay fault after clear failure: %w", restoreErr))
		}
		return err
	}
	return nil
}

var (
	writeFileFn     = (*os.File).Write
	syncFileFn      = (*os.File).Sync
	renameFileFn    = os.Rename
	syncDirectoryFn = syncDirectory
)

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	return errors.Join(syncErr, closeErr)
}

func runVerifier(ctx context.Context, fault Fault, verify func(context.Context, Fault) error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("unclassified recovery panic: %v", recovered)
		}
	}()
	return verify(ctx, fault)
}

func faultSummary(fault *Fault) *Fault {
	if fault == nil {
		return nil
	}
	summary := *fault
	summary.Evidence = nil
	return &summary
}
