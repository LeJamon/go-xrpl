package service

import (
	"context"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
)

type persistenceWorker struct {
	service *Service
	// persistMu owns queue lifecycle; canonicalPersistMu serializes tip replacement.
	persistMu            sync.Mutex
	persistQueue         []*persistJob
	persistActive        *persistJob
	validatedPersistJobs map[uint32]*persistJob
	persistWake          chan struct{}
	persistStarted       bool
	persistStopping      bool
	persistAdmissions    int
	persistCapacityWake  chan struct{}
	persistAdmissionStop bool
	persistWG            sync.WaitGroup
	canonicalPersistMu   sync.Mutex
	retentionWriteMu     sync.RWMutex
	failedTipHash        [32]byte // guarded by canonicalPersistMu
	promotionMu          sync.Mutex
	nodePersists         int
	nodePersistIdle      chan struct{}
}

type eventPublisher struct {
	service *Service
	// ledgerEventMu owns dispatcher lifecycle, ordering, and queue state.
	ledgerEventMu           sync.Mutex
	publicationQueue        []publicationEvent
	publicationLimit        int
	publicationFailed       bool
	serverStatusQueued      bool
	publicationErrors       chan error
	ledgerEventCandidates   map[uint32]*LedgerAcceptedEvent
	ledgerEventFrontierSeq  uint32
	ledgerEventFrontierHash [32]byte
	ledgerEventHaveFrontier bool
	ledgerEventWake         chan struct{}
	ledgerEventStarted      bool
	ledgerEventStopping     bool
	ledgerEventWG           sync.WaitGroup
	publicationFailureOnce  sync.Once
	subscriberMu            sync.RWMutex
	eventSink               EventSink
	submittedTxCallback     SubmittedTxCallback
	serverStatusCallback    ServerStatusCallback
}

type failedValidatedLedger struct {
	tree        *ledger.Ledger
	historyOnly bool
}

type historyComponent struct {
	// mu owns ledger history, hash/cache indexes, and transaction indexes.
	// Operations that also change the open/closed/validated frontier take
	// Service.mu first, then mu. History-only queries take only mu.
	mu sync.RWMutex
	// Writers take heldMu inside mu only while changing the three ledger
	// indexes. Consensus can read them under heldMu alone during storage I/O.
	heldMu              sync.RWMutex
	ledgerHistory       map[uint32]*ledger.Ledger
	ledgerByHash        map[[32]byte]uint32
	persistedLedgers    map[[32]byte]*ledger.Ledger
	persistedLedgerFIFO [][32]byte
	txIndex             map[[32]byte]uint32
	txPositionIndex     map[[32]byte]uint32
	txHashesBySeq       map[uint32][][32]byte
	completeMu          sync.RWMutex
	completedLedgers    *completeLedgerSet
	// historyOnlyLedgers tracks validated writes without reloadable state.
	// It shares hashes, pending tokens and invalidation with completedLedgers.
	historyOnlyLedgers   completeLedgerSet
	completeLedgerHashes map[uint32][32]byte
	completeLedgerFloor  uint32
	completeLedgerTokens map[uint32]uint64
	historyLookups       map[uint32]*historyLookup
	// failedValidatedLedgers retains the bounded set of validated trees whose
	// persistence failed after they left the completion set. History eviction
	// may remove their normal lookup entry, but a local retry still owns these
	// trees until they are repaired, invalidated, or cross the retention floor.
	failedValidatedLedgers map[uint32]failedValidatedLedger
	// persistFailures counts consecutive failed validated-ledger persists;
	// completeMu guards it and lastFailedPersist.
	persistFailures   uint32
	lastFailedPersist uint32

	validatedStateBaseMu        sync.RWMutex
	validatedStateBaseProof     *validatedStateBaseProof
	validatedStateBaseCandidate *validatedStateBaseProof
	stateBaseRecertification    *stateBaseRecertification
	stateBaseMutationEpoch      uint64

	nextCompleteLedgerToken uint64
	sweepMu                 sync.Mutex
	sweepCancel             context.CancelFunc
	sweepDone               chan struct{}
	sweepInterval           time.Duration
}
