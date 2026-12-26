package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/amendment"
	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	ledgerselector "github.com/LeJamon/go-xrpl/internal/ledger/selector"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/protocol"
)

func logRpcError(operation string, err error) {
	xrpllog.Named(xrpllog.PartitionRPC).Error(operation, "err", err)
}

func rpcInternalError(operation string, err error) *rpcerrors.RpcError {
	logRpcError(operation, err)
	return rpcerrors.RpcErrorInternal()
}

func rpcInternalInvariantError(operation string) *rpcerrors.RpcError {
	xrpllog.Named(xrpllog.PartitionRPC).Error(operation)
	return rpcerrors.RpcErrorInternal()
}

func rpcTransactionSubmissionError(operation string, err error) *rpcerrors.RpcError {
	logRpcError(operation, err)
	return rpcerrors.RpcErrorTransactionSubmission()
}

func rpcDBDeserializationError(operation string, err error) *rpcerrors.RpcError {
	logRpcError(operation, err)
	return rpcerrors.RpcErrorDBDeserialization()
}

func ledgerMapHashes(l types.LedgerReader) (txHash, stateHash [32]byte) {
	return l.TxMapHash(), l.StateMapHash()
}

func ledgerAmendmentRules(l types.LedgerReader) (*amendment.Rules, error) {
	if source, ok := l.(types.LedgerAmendmentRulesErrorSource); ok {
		rules, err := source.LedgerAmendmentRulesWithError()
		if err != nil {
			return nil, err
		}
		if rules != nil {
			return rules, nil
		}
	}
	if source, ok := l.(types.LedgerAmendmentRulesSource); ok {
		if rules := source.LedgerAmendmentRules(); rules != nil {
			return rules, nil
		}
	}
	return amendment.EmptyRules(), nil
}

func requireLedgerService(services *types.ServiceGraph) *rpcerrors.RpcError {
	if services == nil || services.Ledger() == nil {
		return rpcInternalInvariantError("rpc: ledger service unavailable")
	}
	return nil
}

// requireTxTables gates tx-history-backed handlers (tx, account_tx,
// tx_history) the way rippled does: config().useTxTables() is checked
// before any parameter validation, so a node without a transaction
// database answers notEnabled even for otherwise-malformed requests.
// Services that don't implement types.TxTablesProvider are assumed to
// have history available.
func requireTxTables(services *types.ServiceGraph) *rpcerrors.RpcError {
	if err := requireLedgerService(services); err != nil {
		return err
	}
	if p, ok := services.Ledger().(types.TxTablesProvider); ok && !p.UseTxTables() {
		return rpcerrors.RpcErrorNotEnabled("")
	}
	return nil
}

// RequirePathSearch gates the path-finding RPCs on the startup path-search
// capability. The check belongs at each transport/handler entry point so a
// disabled server rejects before parsing request parameters or charging load.
func RequirePathSearch(ctx *types.RpcContext) *rpcerrors.RpcError {
	if ctx == nil || ctx.Services == nil || ctx.Services.Capabilities().PathSearchMax == 0 {
		return rpcerrors.RpcErrorNotSupported("")
	}
	return nil
}

// shedCheck returns the shedder when a gate should run: nil otherwise.
// Skips when ctx is missing, the shedder isn't wired, or the caller is
// unlimited (admin/identified) — mirroring rippled's isUnlimited(role)
// carve-out at RPCHandler.cpp:132 and LegacyPathFind.cpp:32-37.
func shedCheck(ctx *types.RpcContext) *types.ClientLoadShedder {
	if ctx == nil || ctx.Role.IsUnlimited() || ctx.Services == nil {
		return nil
	}
	return ctx.Services.ClientLoad()
}

// RequireNotBusyClient rejects non-admin RPC requests when the client job queue is full.
func RequireNotBusyClient(ctx *types.RpcContext) *rpcerrors.RpcError {
	s := shedCheck(ctx)
	if s == nil {
		return nil
	}
	if s.InFlight() >= types.MaxJobQueueClients {
		return rpcerrors.RpcErrorTooBusy()
	}
	return nil
}

// requireNotBusyBookOffers is the book_offers-specific gate matching
// rippled BookOffers.cpp:42-43 (`getJobCountGE(jtCLIENT) > 200`). Fires
// in addition to the generic dispatcher-level gate.
func requireNotBusyBookOffers(ctx *types.RpcContext) *rpcerrors.RpcError {
	s := shedCheck(ctx)
	if s == nil {
		return nil
	}
	if s.InFlight() > types.MaxBookOffersClients {
		return rpcerrors.RpcErrorTooBusy()
	}
	return nil
}

// acquirePathfind admits a path-finding request, mirroring the
// LegacyPathFind ctor at rippled LegacyPathFind.cpp:30-60:
//
//  1. Admin/unlimited callers bypass the load and concurrency gates but still
//     increment the shared in-progress counter.
//  2. If in-flight RPCs exceed Tuning::maxPathfindJobCount (50), shed.
//  3. Otherwise CAS-increment the concurrent-path-find counter; if it
//     would exceed Tuning::maxPathfindsInProgress (2), shed.
//
// Returns a release func the caller MUST invoke (typically via defer)
// when admitted; release is nil on shed. Local fee pressure is checked even
// when the in-flight client counter is not wired.
func acquirePathfind(ctx *types.RpcContext) (release func(), rpcErr *rpcerrors.RpcError) {
	if ctx == nil || ctx.Services == nil {
		return func() {}, nil
	}
	services := ctx.Services
	s := services.ClientLoad()
	if ctx.Role.IsUnlimited() {
		if s == nil {
			return func() {}, nil
		}
		return s.AcquirePathfindUnlimited(), nil
	}
	if services.IsLoadedLocal() != nil && services.IsLoadedLocal()() {
		return nil, rpcerrors.RpcErrorTooBusy()
	}
	if s == nil {
		return func() {}, nil
	}
	if s.InFlight() > types.MaxPathfindClients {
		return nil, rpcerrors.RpcErrorTooBusy()
	}
	release, acquired := s.AcquirePathfind()
	if !acquired {
		return nil, rpcerrors.RpcErrorTooBusy()
	}
	return release, nil
}

// waitPathfind queues a default-ledger request behind the bounded path-finding
// workers until a slot is available or the request is canceled.
func waitPathfind(ctx *types.RpcContext) (release func(), rpcErr *rpcerrors.RpcError) {
	if ctx == nil || ctx.Services == nil || ctx.Services.ClientLoad() == nil {
		return func() {}, nil
	}
	release, acquired := ctx.Services.ClientLoad().WaitPathfind(ctx.Context)
	if !acquired {
		return nil, rpcerrors.RpcErrorTooBusy()
	}
	return release, nil
}

// parseParams unmarshals JSON params into dest, returning an RpcError on failure.
// If params is nil, dest is left untouched (zero value).
func parseParams(params json.RawMessage, dest any) *rpcerrors.RpcError {
	if params == nil {
		return nil
	}
	if rpcErr := validateJsonCppIntegerRange(params); rpcErr != nil {
		return rpcErr
	}
	if _, ok := dest.(interface{ UsesLedgerSpecifier() }); ok {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(params, &fields); err == nil {
			delete(fields, "ledger")
			delete(fields, "ledger_hash")
			delete(fields, "ledger_index")
			if stripped, err := json.Marshal(fields); err == nil {
				params = stripped
			}
		}
	}
	if err := json.Unmarshal(params, dest); err != nil {
		return rpcerrors.RpcErrorInvalidParams(fmt.Sprintf("Invalid parameters: %v", err))
	}
	return nil
}

type requestField[T any] struct {
	value   T
	present bool
}

func (f *requestField[T]) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("null request field")
	}
	if err := json.Unmarshal(data, &f.value); err != nil {
		return err
	}
	f.present = true
	return nil
}

type jsonCppBoolField struct {
	value   bool
	present bool
	isBool  bool
}

func (f *jsonCppBoolField) UnmarshalJSON(data []byte) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	_, f.isBool = value.(bool)
	f.value = jsonCppBoolRaw(data)
	f.present = true
	return nil
}

type jsonCppUInt32Field struct {
	value   uint32
	present bool
}

func (f *jsonCppUInt32Field) UnmarshalJSON(data []byte) error {
	value, ok := jsonCppUInt32Raw(data)
	if !ok {
		return errors.New("request field is not uint32-convertible")
	}
	f.value = value
	f.present = true
	return nil
}

type jsonCppStringField struct {
	value   string
	present bool
}

func (f *jsonCppStringField) UnmarshalJSON(data []byte) error {
	value, ok := jsonCppStringRaw(data)
	if !ok {
		return errors.New("request field is not string-convertible")
	}
	f.value = value
	f.present = true
	return nil
}

func decodeRequestObject(params json.RawMessage, dest any) *rpcerrors.RpcError {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(params, &object); err != nil || object == nil {
		return rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	if rpcErr := validateJsonCppIntegerRange(params); rpcErr != nil {
		return rpcErr
	}
	if err := json.Unmarshal(params, dest); err != nil {
		return rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	return nil
}

func parseLedgerSpecifier(params json.RawMessage) (types.LedgerSpecifier, bool, *rpcerrors.RpcError) {
	if rpcErr := validateJsonCppIntegerRange(params); rpcErr != nil {
		return types.LedgerSpecifier{}, false, rpcErr
	}
	var spec types.LedgerSpecifier
	fields, rpcErr := rawJSONFields(params)
	if rpcErr != nil {
		return spec, false, rpcErr
	}
	name, value, rpcErr := ledgerSelectorField(fields)
	if rpcErr != nil || name == "" {
		return spec, false, rpcErr
	}
	if name == "ledger_hash" {
		if _, ok := parseUint256Hex(value); !ok {
			return spec, false, rpcerrors.RpcErrorExpectedField(name, "hex string")
		}
		spec.LedgerHash = value
		return spec, true, nil
	}
	if name == "ledger" {
		spec.Ledger = types.LedgerIndex(value)
	} else {
		spec.LedgerIndex = types.LedgerIndex(value)
	}
	return spec, true, nil
}

func validateJsonCppIntegerRange(params json.RawMessage) *rpcerrors.RpcError {
	if params == nil {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(params))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	var invalid bool
	var walk func(any)
	walk = func(current any) {
		if invalid {
			return
		}
		switch typed := current.(type) {
		case json.Number:
			raw := typed.String()
			if strings.ContainsAny(raw, ".eE") {
				return
			}
			if strings.HasPrefix(raw, "-") {
				_, err := strconv.ParseInt(raw, 10, 32)
				invalid = err != nil
				return
			}
			_, err := strconv.ParseUint(raw, 10, 32)
			invalid = err != nil
		case map[string]any:
			for _, child := range typed {
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	if invalid {
		return rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
	return nil
}

// validateClassicAccount validates a base58-encoded XRPL account address.
// Returns rpcACT_MALFORMED (code 35) if malformed, matching rippled behavior.
func validateClassicAccount(account string) *rpcerrors.RpcError {
	if account == "" {
		return rpcerrors.RpcErrorActMalformed("Account malformed.")
	}
	if !types.IsValidXRPLAddress(account) {
		return rpcerrors.RpcErrorActMalformed("Account malformed.")
	}
	return nil
}

func resolveLedgerSelector(input any) (string, *rpcerrors.RpcError) {
	selection, rpcErr := parseLedgerSelectorInput(input, ledgerselector.Current())
	if rpcErr != nil {
		return "", rpcErr
	}
	return selection.String(), nil
}

func preflightAccountPage(
	ctx *types.RpcContext,
	params json.RawMessage,
	account string,
	internalDetail string,
	includeLedgerFieldsOnError bool,
) (string, map[string]any, context.Context, *rpcerrors.RpcError) {
	selection, rpcErr := parseLedgerSelectorParams(params, ledgerselector.Current())
	if rpcErr != nil {
		return "", nil, ctx.Context, rpcErr
	}
	return resolveAccountPage(ctx, selection, account, internalDetail, includeLedgerFieldsOnError)
}

// resolveAccountPage resolves an already parsed ledger selector, then rejects
// a malformed account (with the ledger fields when includeLedgerFieldsOnError)
// and an account missing from that ledger.
func resolveAccountPage(
	ctx *types.RpcContext,
	selection ledgerselector.Selector,
	account string,
	internalDetail string,
	includeLedgerFieldsOnError bool,
) (string, map[string]any, context.Context, *rpcerrors.RpcError) {
	resolved, rpcErr := resolveLedgerSelection(ctx, selection)
	if rpcErr != nil {
		return "", nil, ctx.Context, rpcErr
	}
	reader := resolved.Value
	queryCtx := ledgerQueryContext(ctx.Context, reader, resolved.Validated)
	ledgerIndex := resolvedLedgerSelector(reader)
	ledgerFields := make(map[string]any, 3)
	fillResolvedLedgerFields(ledgerFields, reader, resolved.Validated)
	if rpcErr := validateClassicAccount(account); rpcErr != nil {
		if includeLedgerFieldsOnError {
			rpcErr = rpcErr.WithExtra(ledgerFields)
		}
		return "", nil, queryCtx, rpcErr
	}
	if _, err := ctx.Services.Ledger().GetAccountInfo(queryCtx, account, ledgerIndex); err != nil {
		rpcErr := mapAccountQueryErr(err, internalDetail)
		return "", nil, queryCtx, rpcErr
	}
	return ledgerIndex, ledgerFields, queryCtx, nil
}

// validAccountMarker reports whether marker has the "<hash256>,<hint>" shape
// of an owner-directory resume marker. The hint may carry a leading '+', and
// anything after a second comma is ignored.
func validAccountMarker(marker string) bool {
	key, rest, found := strings.Cut(marker, ",")
	if !found {
		return false
	}
	if _, ok := parseUint256Hex(key); !ok {
		return false
	}
	hint, _, _ := strings.Cut(rest, ",")
	_, err := strconv.ParseUint(strings.TrimPrefix(hint, "+"), 10, 64)
	return err == nil
}

func mergeLedgerFields(response, ledgerFields map[string]any) {
	for key, value := range ledgerFields {
		response[key] = value
	}
}

func accountPageParams(params json.RawMessage) (map[string]json.RawMessage, string, *rpcerrors.RpcError) {
	var fields map[string]json.RawMessage
	if len(params) > 0 && !isJSONNull(params) {
		if err := json.Unmarshal(params, &fields); err != nil {
			return nil, "", rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
	}
	rawAccount, ok := fields["account"]
	if !ok {
		return fields, "", rpcerrors.RpcErrorMissingField("account")
	}
	account, ok := strictJsonCppString(rawAccount)
	if !ok {
		return fields, "", rpcerrors.RpcErrorInvalidField("account")
	}
	return fields, account, nil
}

func parseLedgerSelectorParams(
	params json.RawMessage,
	defaultSelection ledgerselector.Selector,
) (ledgerselector.Selector, *rpcerrors.RpcError) {
	if len(params) == 0 || isJSONNull(params) {
		return defaultSelection, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(params, &raw); err != nil {
		return ledgerselector.Selector{}, rpcerrors.RpcErrorInvalidParams(fmt.Sprintf("Invalid parameters: %v", err))
	}
	return parseRawLedgerSelector(raw, defaultSelection)
}

func parseLedgerSelectorInput(
	input any,
	defaultSelection ledgerselector.Selector,
) (ledgerselector.Selector, *rpcerrors.RpcError) {
	switch value := input.(type) {
	case nil:
		return defaultSelection, nil
	case json.RawMessage:
		return parseLedgerSelectorParams(value, defaultSelection)
	case types.LedgerSpecifier:
		raw, err := json.Marshal(value)
		if err != nil {
			return ledgerselector.Selector{}, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
		}
		return parseLedgerSelectorParams(raw, defaultSelection)
	default:
		return ledgerselector.Selector{}, rpcerrors.RpcErrorInvalidParams("Invalid parameters.")
	}
}

func ledgerSelectorField(fields map[string]json.RawMessage) (string, string, *rpcerrors.RpcError) {
	var name string
	for _, field := range []string{"ledger", "ledger_hash", "ledger_index"} {
		if _, ok := fields[field]; !ok {
			continue
		}
		if name == "ledger" {
			return "", "", rpcerrors.RpcErrorInvalidParams("Exactly one of 'ledger', 'ledger_hash', or 'ledger_index' can be specified.")
		}
		if name != "" {
			return "", "", rpcerrors.RpcErrorInvalidParams("Exactly one of 'ledger_hash' or 'ledger_index' can be specified.")
		}
		name = field
	}
	if name == "" {
		return "", "", nil
	}
	raw := fields[name]
	if value, ok := strictJsonCppString(raw); ok {
		return name, value, nil
	}
	if name == "ledger_hash" {
		return "", "", rpcerrors.RpcErrorExpectedField(name, "hex string")
	}
	value := strings.TrimSpace(string(raw))
	if _, err := strconv.ParseInt(value, 10, 64); err != nil {
		return "", "", rpcerrors.RpcErrorExpectedField(name, "string or number")
	}
	if value == "-0" {
		value = "0"
	}
	return name, value, nil
}

func parseRawLedgerSelector(
	raw map[string]json.RawMessage,
	defaultSelection ledgerselector.Selector,
) (ledgerselector.Selector, *rpcerrors.RpcError) {
	field, value, rpcErr := ledgerSelectorField(raw)
	if rpcErr != nil {
		return ledgerselector.Selector{}, rpcErr
	}
	if field == "" {
		return defaultSelection, nil
	}
	parse := ledgerselector.ParseIndex
	switch field {
	case "ledger_hash":
		parse = ledgerselector.ParseHash
	case "ledger":
		parse = ledgerselector.Parse
	}
	selection, err := parse(value)
	if errors.Is(err, ledgerselector.ErrInvalidHash) {
		return ledgerselector.Selector{}, rpcerrors.RpcErrorExpectedField(field, "hex string")
	}
	if err != nil {
		return ledgerselector.Selector{}, rpcerrors.RpcErrorExpectedField(field, "string or number")
	}
	if selection.Kind() == ledgerselector.KindAbsent {
		return ledgerselector.Current(), nil
	}
	return selection, nil
}

func resolveLedgerSelection(
	ctx *types.RpcContext,
	selection ledgerselector.Selector,
) (ledgerselector.Result[types.LedgerReader], *rpcerrors.RpcError) {
	if err := requireLedgerService(ctx.Services); err != nil {
		return ledgerselector.Result[types.LedgerReader]{}, err
	}
	svc := ctx.Services.Ledger()

	bySequence := func(sequence uint32) (types.LedgerReader, bool, error) {
		reader, err := svc.GetLedgerBySequence(sequence)
		return reader, reader != nil, err
	}
	byHash := func(hash [32]byte) (types.LedgerReader, bool, error) {
		reader, err := getLedgerByHashContext(ctx.Context, svc, hash)
		return reader, reader != nil, err
	}
	current := func() (types.LedgerReader, bool, error) {
		reader, err := currentLedger(svc)
		return reader, reader != nil, err
	}
	closed := func() (types.LedgerReader, bool, error) {
		reader, err := closedLedger(ctx.Context, svc)
		return reader, reader != nil, err
	}
	validated := func() (types.LedgerReader, bool, error) {
		if source, ok := svc.(types.LedgerShortcutSource); ok {
			_, reader, err := source.GetLedgerViewByShortcut(ctx.Context, "validated")
			return reader, reader != nil, err
		}
		sequence := svc.GetValidatedLedgerIndex()
		if sequence == 0 {
			return nil, false, nil
		}
		return bySequence(sequence)
	}

	return resolveRPCSelection(ctx, selection, ledgerselector.Callbacks[types.LedgerReader]{
		Absent:     current,
		Current:    current,
		Closed:     closed,
		Validated:  validated,
		BySequence: bySequence,
		ByHash:     byHash,
	})
}

func ledgerUnavailable(apiVersion int) *rpcerrors.RpcError {
	if apiVersion <= types.ApiVersion1 {
		return rpcerrors.RpcErrorNoNetwork("InsufficientNetworkMode")
	}
	return rpcerrors.RpcErrorNotSynced("notSynced")
}

func resolveRPCSelection[T ledgerselector.Ledger](
	ctx *types.RpcContext,
	selection ledgerselector.Selector,
	callbacks ledgerselector.Callbacks[T],
) (ledgerselector.Result[T], *rpcerrors.RpcError) {
	var empty ledgerselector.Result[T]
	svc := ctx.Services.Ledger()
	age, hasSyncState := svc.(types.ValidatedLedgerAgeSource)
	stale := func() bool {
		return hasSyncState && !svc.IsStandalone() && age.GetValidatedLedgerAge() > types.MaxValidatedLedgerAge
	}
	kind := selection.Kind()
	shortcut := kind != ledgerselector.KindHash && kind != ledgerselector.KindSequence
	if shortcut && stale() {
		return empty, ledgerUnavailable(ctx.ApiVersion)
	}

	resolved, err := ledgerselector.Resolve(selection, callbacks)
	if err != nil {
		if shortcut {
			return empty, ledgerUnavailable(ctx.ApiVersion)
		}
		if kind == ledgerselector.KindHash && !errors.Is(err, svcerr.ErrLedgerNotFound) && !errors.Is(err, ledgerselector.ErrLedgerNotFound) {
			return empty, rpcInternalError("ledger lookup: hash query failed", err)
		}
		return empty, rpcerrors.RpcErrorLgrNotFound("ledgerNotFound")
	}
	switch kind {
	case ledgerselector.KindSequence:
		if stale() && resolved.Sequence > svc.GetValidatedLedgerIndex() {
			return empty, ledgerUnavailable(ctx.ApiVersion)
		}
	case ledgerselector.KindValidated:
		resolved.Validated = true
	case ledgerselector.KindAbsent, ledgerselector.KindCurrent, ledgerselector.KindClosed:
		if hasSyncState && uint64(resolved.Sequence)+10 < uint64(svc.GetValidatedLedgerIndex()) {
			return empty, ledgerUnavailable(ctx.ApiVersion)
		}
		if kind != ledgerselector.KindClosed {
			resolved.Validated = false
		}
	}
	return resolved, nil
}

// lookupLedger resolves a request's ledger selector, defaulting to current.
func lookupLedger(ctx *types.RpcContext, input any) (types.LedgerReader, bool, *rpcerrors.RpcError) {
	selection, rpcErr := parseLedgerSelectorInput(input, ledgerselector.Current())
	if rpcErr != nil {
		return nil, false, rpcErr
	}
	resolved, rpcErr := resolveLedgerSelection(ctx, selection)
	if rpcErr != nil {
		return nil, false, rpcErr
	}
	return resolved.Value, resolved.Validated, nil
}

func lookupLedgerWithContext(ctx *types.RpcContext, input any) (types.LedgerReader, bool, context.Context, *rpcerrors.RpcError) {
	reader, validated, rpcErr := lookupLedger(ctx, input)
	if rpcErr != nil {
		return nil, false, ctx.Context, rpcErr
	}
	return reader, validated, ledgerQueryContext(ctx.Context, reader, validated), nil
}

func selectedLedgerView(reader types.LedgerReader) types.LedgerStateView {
	if source, ok := reader.(interface{ LedgerView() types.LedgerStateView }); ok {
		return source.LedgerView()
	}
	return nil
}

func ledgerQueryContext(ctx context.Context, reader types.LedgerReader, validated bool) context.Context {
	if view := selectedLedgerView(reader); view != nil {
		return types.WithLedgerView(ctx, view, validated)
	}
	return ctx
}

func getLedgerByHashContext(ctx context.Context, svc types.LedgerReadService, hash [32]byte) (types.LedgerReader, error) {
	if contextual, ok := svc.(types.ContextLedgerHashReader); ok {
		return contextual.GetLedgerByHashContext(ctx, hash)
	}
	return svc.GetLedgerByHash(hash)
}

// resolvedLedgerSelector names l itself for a later query, since its index may resolve to another ledger.
func resolvedLedgerSelector(l types.LedgerReader) string {
	if !l.IsClosed() {
		return ledgerselector.Current().String()
	}
	return ledgerselector.FromHash(l.Hash()).String()
}

// currentLedger avoids the index, which can already name a closed validated ledger.
func currentLedger(svc types.LedgerReadService) (types.LedgerReader, error) {
	if source, ok := svc.(types.LedgerViewSource); ok {
		_, reader, err := source.GetOpenLedgerView()
		return reader, err
	}
	return svc.GetLedgerBySequence(svc.GetCurrentLedgerIndex())
}

// closedLedger avoids the index, which follows the validated chain.
func closedLedger(ctx context.Context, svc types.LedgerReadService) (types.LedgerReader, error) {
	if source, ok := svc.(types.LedgerShortcutSource); ok {
		_, reader, err := source.GetLedgerViewByShortcut(ctx, "closed")
		return reader, err
	}
	return getLedgerByHashContext(ctx, svc, svc.GetServerInfo().ClosedLedgerHash)
}

// mapLedgerLookupErr maps the ledger-resolution errors a ledger-backed account
// query can return into rippled RpcErrors (ledgerNotFound,
// ledgerIndexMalformed, ledgerHashMalformed). It returns nil when err is not a
// ledger-resolution error so callers fall through to their handler-specific
// mapping (account-not-found, etc.), mirroring how rippled's lookupLedger sits
// ahead of each handler's own checks.
func mapLedgerLookupErr(err error) *rpcerrors.RpcError {
	switch {
	case errors.Is(err, svcerr.ErrLedgerNotFound):
		return rpcerrors.RpcErrorLgrNotFound("ledgerNotFound")
	case errors.Is(err, svcerr.ErrInvalidLedgerIndex):
		return rpcerrors.RpcErrorInvalidParams("ledgerIndexMalformed")
	case errors.Is(err, svcerr.ErrInvalidLedgerHash):
		return rpcerrors.RpcErrorInvalidParams("ledgerHashMalformed")
	}
	return nil
}

func mapAccountQueryErr(err error, internalDetail string) *rpcerrors.RpcError {
	if rpcErr := mapLedgerLookupErr(err); rpcErr != nil {
		return rpcErr
	}
	switch {
	case errors.Is(err, svcerr.ErrAccountMalformed):
		return rpcerrors.RpcErrorActMalformed("Account malformed.")
	case errors.Is(err, svcerr.ErrAccountNotFound):
		return rpcerrors.RpcErrorActNotFound("Account not found.")
	case errors.Is(err, svcerr.ErrInvalidMarker):
		return rpcerrors.RpcErrorInvalidField("marker")
	default:
		return rpcInternalError(internalDetail, err)
	}
}

// markerString extracts an opaque pagination marker while preserving the
// distinction between an absent member and a present JSON null.
func markerString(marker json.RawMessage) (string, *rpcerrors.RpcError) {
	if marker == nil {
		return "", nil
	}
	s, ok := strictJsonCppString(marker)
	if !ok {
		return "", rpcerrors.RpcErrorExpectedField("marker", "string")
	}
	return s, nil
}

// FormatLedgerHash formats a 32-byte hash as uppercase hex string (matching rippled).
func FormatLedgerHash(hash [32]byte) string {
	return protocol.Hash256Hex(hash)
}

// isOpenLedgerSelector reports whether a resolved ledger selector refers to
// the open (current) ledger. The open ledger is selected by "current" or the
// empty default; "closed", "validated" and numeric indices all refer to
// closed ledgers.
func isOpenLedgerSelector(selector string) bool {
	return selector == "current" || selector == ""
}

// fillLedgerFields writes the ledger-identity fields of an RPC response,
// mirroring rippled's RPC::lookupLedger. For the open ledger it emits only
// ledger_current_index (rippled withholds the interim hash and index); for a
// closed ledger it emits ledger_hash and ledger_index. The validated flag is
// always emitted. ledgerHash must already be the formatted uppercase-hex hash.
func fillLedgerFields(
	response map[string]any,
	selector string,
	ledgerHash string,
	ledgerSeq uint32,
	validated bool,
) {
	if isOpenLedgerSelector(selector) {
		response["ledger_current_index"] = ledgerSeq
	} else {
		response["ledger_hash"] = ledgerHash
		response["ledger_index"] = ledgerSeq
	}
	response["validated"] = validated
}

func fillResolvedLedgerFields(response map[string]any, reader types.LedgerReader, validated bool) {
	if reader.IsClosed() {
		response["ledger_hash"] = FormatLedgerHash(reader.Hash())
		response["ledger_index"] = reader.Sequence()
	} else {
		response["ledger_current_index"] = reader.Sequence()
	}
	response["validated"] = validated
}

// limitRange defines the min, default, and max values for a paginated limit parameter.
// Matches rippled's Tuning::LimitRange struct.
type limitRange struct {
	Min, Default, Max uint32
}

// Tuning constants matching rippled/src/xrpld/rpc/detail/Tuning.h
var (
	limitAccountLines      = limitRange{10, 200, 400}
	limitAccountChannels   = limitRange{10, 200, 400}
	limitAccountCurrencies = limitRange{10, 10_000, 10_000}
	limitAccountObjects    = limitRange{10, 200, 400}
	limitAccountOffers     = limitRange{10, 200, 400}
	limitAccountTx         = limitRange{10, 200, 400}
	limitBookOffers        = limitRange{1, 60, 100}
	limitNoRippleCheck     = limitRange{10, 300, 400}
	limitAccountNFTokens   = limitRange{20, 100, 400}
	limitNFTOffers         = limitRange{50, 250, 500}

	// LedgerData limits from rippled Tuning.h: pageLength(isBinary)
	// Binary mode: binaryPageLength = 2048
	// JSON mode: jsonPageLength = 256
	limitLedgerData       = limitRange{16, 256, 256}
	limitLedgerDataBinary = limitRange{16, 2048, 2048}
)

// readLimitField mirrors rippled's readLimitField (RPCHelpers.cpp): it reads the
// "limit" field from the raw request params. An absent or null limit yields the
// range default; a non-integer or negative value is expected_field_error; an
// explicit 0 is invalid_field_error — rejected for every role, before clamping;
// otherwise the value is clamped to [Min, Max] for non-unlimited roles.
func readLimitField(params json.RawMessage, r limitRange, unlimited bool) (uint32, *rpcerrors.RpcError) {
	raw, present := rawLimitField(params)
	if !present || isJSONNull(raw) {
		return r.Default, nil
	}
	v, ok := parseJSONUInt32(raw)
	if !ok {
		return 0, rpcerrors.RpcErrorExpectedField("limit", "unsigned integer")
	}
	if v == 0 {
		return 0, rpcerrors.RpcErrorInvalidField("limit")
	}
	if !unlimited {
		if v < r.Min {
			v = r.Min
		}
		if v > r.Max {
			v = r.Max
		}
	}
	return v, nil
}

// rawLimitField extracts the raw "limit" value from a params object, reporting
// whether it was present.
func rawLimitField(params json.RawMessage) (json.RawMessage, bool) {
	if len(params) == 0 {
		return nil, false
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(params, &probe); err != nil {
		return nil, false
	}
	raw, ok := probe["limit"]
	return raw, ok
}

// baseHandler provides default implementations of RequiredRole (RoleGuest),
// SupportedApiVersions ([1,2,3]), and RequiredCondition (NoCondition).
// Embed this in handler structs to avoid repeating these 3 boilerplate methods.
type baseHandler struct{}

func (baseHandler) RequiredRole() types.Role { return types.RoleGuest }
func (baseHandler) SupportedApiVersions() []int {
	return []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3}
}
func (baseHandler) RequiredCondition() types.Condition { return types.NoCondition }

// adminHandler is like baseHandler but defaults to RoleAdmin.
type adminHandler struct{}

func (adminHandler) RequiredRole() types.Role { return types.RoleAdmin }
func (adminHandler) SupportedApiVersions() []int {
	return []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3}
}
func (adminHandler) RequiredCondition() types.Condition { return types.NoCondition }

func decodeBinaryObject(data []byte) (map[string]any, error) {
	return binarycodec.DecodeLedgerFields(data)
}

func decodeTransactionBinaryObject(data []byte) (map[string]any, error) {
	return binarycodec.DecodeBytesAllowOverCap(data)
}

// decodeTxBlob decodes transaction data that may be in one of two formats:
//  1. VL-encoded binary blob: [VL-prefix][tx_bytes][VL-prefix][meta_bytes]
//     (produced by tx.CreateTxWithMetaBlob, stored via AddTransactionWithMeta)
//  2. JSON-marshaled StoredTransaction: {"tx_json":{...},"meta":{...}}
//     (produced by the submit handler)
//
// It recognizes valid JSON first and otherwise tries the VL binary format.
func decodeTxBlob(data []byte) (StoredTransaction, error) {
	return decodeTxBlobWithMetadataMode(data, false, false, nil)
}

func decodeTxBlobForTx(data []byte) (StoredTransaction, error) {
	return decodeTxBlobWithMetadataMode(data, true, false, nil)
}

// decodeOpenTxBlob decodes the transaction-only VL form returned for an
// accepted transaction that is still in the open ledger. Open rows must not
// carry metadata; closed transaction rows continue through decodeTxBlobForTx
// and retain their strict metadata validation.
func decodeOpenTxBlob(data []byte) (StoredTransaction, error) {
	txBytes, metaBytes, err := tx.SplitTxWithMetaBlob(data)
	if err != nil {
		return StoredTransaction{}, err
	}
	if metaBytes != nil {
		return StoredTransaction{}, errors.New("open transaction unexpectedly contains metadata")
	}
	txJSON, err := decodeTransactionBinaryObject(txBytes)
	if err != nil {
		return StoredTransaction{}, fmt.Errorf("decode open transaction: %w", err)
	}
	stored := StoredTransaction{TxJSON: txJSON}
	if err := validateStoredTransaction(&stored, false); err != nil {
		return StoredTransaction{}, err
	}
	return stored, nil
}

// decodeLedgerTransaction decodes a transaction tree leaf for ledger RPCs.
// Open ledgers may contain a raw canonical transaction staged by startup
// replay. Closed ledgers retain the stored-envelope decoder. Raw bytes are
// accepted only after parsing and checking the transaction hash supplied by
// the ledger iterator.
func decodeLedgerTransaction(data []byte, hashStr string, includeMetadata bool) (StoredTransaction, error) {
	if includeMetadata {
		return decodeTxBlob(data)
	}

	parsed, rawErr := tx.ParseFromBinary(data)
	if rawErr == nil {
		return storedTransactionFromRaw(parsed, hashStr)
	}

	stored, envelopeErr := decodeTxBlob(data)
	if envelopeErr == nil {
		stored.Meta = nil
		return stored, nil
	}
	return StoredTransaction{}, errors.Join(
		fmt.Errorf("decode transaction envelope: %w", envelopeErr),
		fmt.Errorf("decode raw canonical transaction: %w", rawErr),
	)
}

func storedTransactionFromRaw(parsed tx.Transaction, hashStr string) (StoredTransaction, error) {
	expectedHash, err := tx.ParseHash256NonZero(hashStr)
	if err != nil {
		return StoredTransaction{}, fmt.Errorf("parse transaction hash: %w", err)
	}
	computedHash, err := tx.ComputeTransactionHash(parsed)
	if err != nil {
		return StoredTransaction{}, fmt.Errorf("hash raw canonical transaction: %w", err)
	}
	if computedHash != expectedHash {
		return StoredTransaction{}, fmt.Errorf("raw canonical transaction hash mismatch: key=%x computed=%x", expectedHash, computedHash)
	}
	txJSON, err := parsed.Flatten()
	if err != nil {
		return StoredTransaction{}, fmt.Errorf("flatten raw canonical transaction: %w", err)
	}
	return StoredTransaction{TxJSON: txJSON}, nil
}

func decodeTxBlobForTransactionEntry(data []byte) (StoredTransaction, error) {
	return decodeTxBlobWithMetadataMode(data, false, true, nil)
}

func decodeTxBlobWithMetadataMode(data []byte, requireMetadataFields, requireBinaryMetadata bool, decodedMeta map[string]any) (StoredTransaction, error) {
	// JSON-marshaled transactions can begin with bytes that happen to form a
	// valid variable-length binary prefix. Identify JSON first so those rows do
	// not get partially decoded as binary and fail on unrelated metadata fields.
	if json.Valid(data) {
		var st StoredTransaction
		if jsonErr := json.Unmarshal(data, &st); jsonErr != nil {
			return StoredTransaction{}, jsonErr
		}
		if err := validateStoredTransaction(&st, requireMetadataFields); err != nil {
			return StoredTransaction{}, err
		}
		return st, nil
	}

	txBytes, metaBytes, err := tx.SplitTxWithMetaBlob(data)
	if err == nil {
		if requireBinaryMetadata && metaBytes == nil {
			return StoredTransaction{}, errors.New("stored transaction is missing binary metadata")
		}
		txJSON, decErr := decodeTransactionBinaryObject(txBytes)
		if decErr == nil {
			st := StoredTransaction{TxJSON: txJSON}
			if len(metaBytes) > 0 && decodedMeta != nil {
				st.Meta = decodedMeta
			} else if len(metaBytes) > 0 {
				metaJSON, metaErr := binarycodec.DecodeLedgerFields(metaBytes)
				if metaErr != nil {
					return StoredTransaction{}, fmt.Errorf("decode transaction metadata: %w", metaErr)
				}
				st.Meta = metaJSON
			} else if metaBytes != nil {
				st.Meta = map[string]any{}
			}
			if err := validateStoredTransaction(&st, requireMetadataFields); err != nil {
				return StoredTransaction{}, err
			}
			return st, nil
		}
	}

	// Fall back to JSON format for malformed or non-standard JSON rows so the
	// caller receives the same decoding error as before.
	var st StoredTransaction
	if jsonErr := json.Unmarshal(data, &st); jsonErr != nil {
		return StoredTransaction{}, jsonErr
	}
	if err := validateStoredTransaction(&st, requireMetadataFields); err != nil {
		return StoredTransaction{}, err
	}
	return st, nil
}

func validateStoredTransaction(st *StoredTransaction, requireMetadataFields bool) error {
	if st.TxJSON == nil {
		return errors.New("stored transaction is missing tx_json")
	}
	canonicalTx, err := tx.CanonicalizeSerializedTransaction(st.TxJSON)
	if err != nil {
		return fmt.Errorf("validate stored transaction: %w", err)
	}
	st.TxJSON = canonicalTx
	if st.Meta != nil {
		var canonicalMeta map[string]any
		if requireMetadataFields {
			canonicalMeta, err = tx.CanonicalizeSerializedMetadata(st.Meta)
		} else {
			canonicalMeta, err = tx.CanonicalizeSerializedObject(st.Meta)
		}
		if err != nil {
			return fmt.Errorf("validate stored transaction metadata: %w", err)
		}
		st.Meta = canonicalMeta
	}
	return nil
}

const (
	deliveredAmountLedgerCutoff    uint32 = 4_594_095
	deliveredAmountCloseTimeCutoff int64  = 446_000_000
)

// SyntheticMetadataContext identifies the ledger that produced transaction
// metadata. CloseTime is expressed in Ripple-epoch seconds.
type SyntheticMetadataContext struct {
	LedgerSequence uint32
	CloseTime      int64
}

// InjectDeliveredAmount adds the synthetic snake_case "delivered_amount" field
// to metadata for an eligible successful transaction.
func InjectDeliveredAmount(txJSON map[string]any, meta map[string]any, ctx SyntheticMetadataContext) {
	if meta == nil {
		return
	}

	switch txType, _ := txJSON["TransactionType"].(string); txType {
	case "Payment", "CheckCash", "AccountDelete":
	default:
		return
	}
	if result, _ := meta["TransactionResult"].(string); result != "tesSUCCESS" {
		return
	}

	// Idempotent: a caller may already carry the real delivered amount under the
	// snake_case key (e.g. a partial-payment value); keep it rather than
	// clobbering it with the full Amount fallback.
	if _, ok := meta["delivered_amount"]; ok {
		return
	}

	if da, ok := meta["DeliveredAmount"]; ok {
		meta["delivered_amount"] = da
	} else if amount, ok := txJSON["Amount"]; ok &&
		(ctx.LedgerSequence >= deliveredAmountLedgerCutoff || ctx.CloseTime > deliveredAmountCloseTimeCutoff) {
		meta["delivered_amount"] = amount
	} else {
		meta["delivered_amount"] = "unavailable"
	}
}
