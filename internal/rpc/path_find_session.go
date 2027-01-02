package rpc

import (
	"encoding/json"
	"sync"

	rpchandlers "github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	rpctypes "github.com/LeJamon/go-xrpl/internal/rpc/types"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
)

// PathFindSession holds the state for a persistent WebSocket path_find session.
// Each WebSocket connection can have at most one active session (matching rippled).
// Reference: rippled PathRequest class + PathFind.cpp handler
type PathFindSession struct {
	mu             sync.Mutex
	computeMu      sync.Mutex
	computeFn      func(tx.LedgerView) *pathfinder.PathRequestResult
	request        *pathfinder.PathRequest
	searchLevelMax int

	// Request parameters (immutable after creation)
	srcAccount    [20]byte
	dstAccount    [20]byte
	dstAmount     tx.Amount
	sendMax       *tx.Amount
	srcCurrencies []payment.Issue
	convertAll    bool
	domainID      *[32]byte

	// Canonical account strings for response formatting
	srcAccountStr string
	dstAccountStr string

	// Last response state (updated on each ledger close)
	lastStatus *PathFindEvent

	// Newest ledger searched, guarded by the refresh manager.
	lastIndex uint32

	// Request ID from the original create command
	id any
}

func ParseAndCreateSession(params json.RawMessage, id any) (*PathFindSession, *rpcerrors.RpcError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(params, &fields); err != nil {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	request, rpcErr := rpchandlers.ParsePathFindRequest(fields)
	if rpcErr != nil {
		return nil, rpcErr
	}
	pathRequest := request.NewSearch()
	pathRequest.SetSearchLevel(0)

	session := &PathFindSession{
		request:        pathRequest,
		srcAccount:     request.SourceAccount,
		dstAccount:     request.DestinationAccount,
		dstAmount:      request.DestinationAmount,
		sendMax:        request.SendMax,
		srcCurrencies:  request.SourceCurrencies,
		convertAll:     request.ConvertAll,
		domainID:       request.DomainID,
		searchLevelMax: pathfinder.SearchLevelMax,
		srcAccountStr:  state.EncodeAccountIDSafe(request.SourceAccount),
		dstAccountStr:  state.EncodeAccountIDSafe(request.DestinationAccount),
		id:             id,
	}

	return session, nil
}

func (s *PathFindSession) setSearchLevelMax(level int) {
	s.computeMu.Lock()
	defer s.computeMu.Unlock()
	s.searchLevelMax = level
	if s.request != nil {
		s.request.SetSearchLevelMax(level)
	}
}

// Compute runs pathfinding while serializing computations for this session.
// The returned result is not made visible through Status until CommitResult.
func (s *PathFindSession) Compute(view tx.LedgerView, fast bool) *pathfinder.PathRequestResult {
	s.computeMu.Lock()
	defer s.computeMu.Unlock()
	if s.computeFn != nil {
		return s.computeFn(view)
	}

	if s.request == nil {
		s.request = pathfinder.NewPathRequest(
			s.srcAccount, s.dstAccount,
			s.dstAmount, s.sendMax,
			s.srcCurrencies, s.convertAll,
		)
		s.request.SetDomainID(s.domainID)
		s.request.SetSearchLevel(0)
		s.request.SetSearchLevelMax(s.searchLevelMax)
	}
	return s.request.ExecuteUpdate(view, fast, false)
}

// Execute runs pathfinding against the given ledger view and stores the result.
// Full updates are returned in pushed-event form; the initial fast result is
// returned in response-result form.
func (s *PathFindSession) Execute(view tx.LedgerView, fullReply bool) *PathFindEvent {
	return s.CommitResult(s.Compute(view, !fullReply), fullReply)
}

// CommitResult publishes a computed path result as the session's latest
// status. Callers that need an external generation check should build an event
// first and use commitBuiltEvent while holding that check's locks.
func (s *PathFindSession) CommitResult(result *pathfinder.PathRequestResult, fullReply bool) *PathFindEvent {
	status := s.BuildEvent(result, fullReply)
	return s.commitBuiltEvent(status)
}

func (s *PathFindSession) commitBuiltEvent(status *PathFindEvent) *PathFindEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastStatus = clonePathFindEvent(status)
	event := clonePathFindEvent(status)
	if status.FullReply {
		event.Type = "path_find"
	}
	return event
}

// BuildEvent formats a path result without changing the session status.
func (s *PathFindSession) BuildEvent(result *pathfinder.PathRequestResult, fullReply bool) *PathFindEvent {
	if result == nil {
		result = &pathfinder.PathRequestResult{}
	}
	if result.Failed {
		return s.BuildErrorEvent(rpcerrors.RpcErrorInternal())
	}
	return s.buildEvent(result, fullReply)
}

func (s *PathFindSession) BuildErrorEvent(rpcErr *rpcerrors.RpcError) *PathFindEvent {
	return &PathFindEvent{rpcErr: rpcErr}
}

// Status returns the stored response state with rippled's success marker.
func (s *PathFindSession) Status() *PathFindEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	status := s.statusLocked()
	status.Status = "success"
	return clonePathFindEvent(status)
}

// Close returns the stored response state with the closed marker set.
func (s *PathFindSession) Close() *PathFindEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	status := s.statusLocked()
	status.Closed = true
	return clonePathFindEvent(status)
}

func (s *PathFindSession) statusLocked() *PathFindEvent {
	if s.lastStatus == nil {
		s.lastStatus = s.buildEvent(&pathfinder.PathRequestResult{}, false)
	}
	return s.lastStatus
}

// buildEvent formats a PathRequestResult into a PathFindEvent for the WebSocket client.
func (s *PathFindSession) buildEvent(result *pathfinder.PathRequestResult, fullReply bool) *PathFindEvent {
	alternatives := make([]PathAlternative, 0, len(result.Alternatives))
	for _, alt := range result.Alternatives {
		alternative := PathAlternative{
			SourceAmount:  pathFindAmountJSON(alt.SourceAmount),
			PathsComputed: convertToRPCPathSteps(alt.PathsComputed),
		}
		if s.convertAll {
			alternative.DestinationAmount = pathFindAmountJSON(alt.DestinationAmount)
		}
		alternatives = append(alternatives, alternative)
	}

	return &PathFindEvent{
		ID:                 s.id,
		SourceAccount:      s.srcAccountStr,
		DestinationAccount: s.dstAccountStr,
		DestinationAmount:  pathFindAmountJSON(s.dstAmount),
		FullReply:          fullReply,
		Alternatives:       alternatives,
	}
}

func clonePathFindEvent(event *PathFindEvent) *PathFindEvent {
	clone := *event
	return &clone
}

func pathFindAmountJSON(amount tx.Amount) json.RawMessage {
	var value any
	if amount.IsNative() {
		value = amount.Value()
	} else if amount.IsMPT() {
		value = map[string]string{
			"mpt_issuance_id": amount.MPTIssuanceID(),
			"value":           amount.Value(),
		}
	} else {
		value = map[string]string{
			"currency": amount.Currency,
			"issuer":   amount.Issuer,
			"value":    amount.Value(),
		}
	}
	encoded, _ := json.Marshal(value)
	return encoded
}

// convertToRPCPathSteps converts payment.PathStep slices to rpctypes.PathStep slices.
func convertToRPCPathSteps(paths [][]payment.PathStep) [][]rpctypes.PathStep {
	if len(paths) == 0 {
		return nil
	}
	result := make([][]rpctypes.PathStep, len(paths))
	for i, path := range paths {
		steps := make([]rpctypes.PathStep, len(path))
		for j, step := range path {
			steps[j] = rpctypes.PathStep{
				Account:       step.Account,
				Currency:      step.Currency,
				Issuer:        step.Issuer,
				MPTIssuanceID: step.MPTIssuanceID,
				Type:          uint8(step.Type),
				TypeHex:       step.TypeHex,
			}
		}
		result[i] = steps
	}
	return result
}
