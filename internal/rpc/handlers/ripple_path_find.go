package handlers

import (
	"encoding/json"
	"sort"

	codec "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	ledgerselector "github.com/LeJamon/go-xrpl/internal/ledger/selector"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/payment/pathfinder"
	"github.com/LeJamon/go-xrpl/keylet"
)

// maxSrcCurrencies is the maximum number of explicit source_currencies
// entries (rippled RPC::Tuning::max_src_cur).
const maxSrcCurrencies = 18

// ripplePathFindResponse represents the ripple_path_find RPC response.
// Reference: rippled PathRequest::doUpdate() builds newStatus with these
// fields; the ledger fields are merged in by doRipplePathFind via
// RPC::lookupLedger when the caller selects an explicit ledger
// (RipplePathFind.cpp:160-174). Note rippled's final reply carries no
// destination_tag: PathRequest::isValid sets it on jvStatus, but doUpdate
// replaces jvStatus wholesale with newStatus, which never includes it.
type ripplePathFindResponse struct {
	Alternatives          []pathAlternativeJSON `json:"alternatives"`
	DestinationAccount    string                `json:"destination_account"`
	DestinationAmount     any                   `json:"destination_amount"`
	DestinationCurrencies []string              `json:"destination_currencies"`
	FullReply             bool                  `json:"full_reply"`
	ID                    json.RawMessage       `json:"id,omitempty"`
	SourceAccount         string                `json:"source_account"`
	LedgerCurrentIndex    uint32                `json:"ledger_current_index,omitempty"`
	LedgerHash            string                `json:"ledger_hash,omitempty"`
	LedgerIndex           uint32                `json:"ledger_index,omitempty"`
	Validated             *bool                 `json:"validated,omitempty"`
}

type pathAlternativeJSON struct {
	// DestinationAmount is only present for convert-all requests
	// (destination_amount: -1), reporting the maximum deliverable amount.
	DestinationAmount any                  `json:"destination_amount,omitempty"`
	PathsCanonical    []any                `json:"paths_canonical"`
	PathsComputed     [][]payment.PathStep `json:"paths_computed"`
	SourceAmount      any                  `json:"source_amount"`
}

// ripplePathFindMethod handles the ripple_path_find RPC method.
// Reference: rippled RipplePathFind.cpp + PathRequest::parseJson/isValid.
type ripplePathFindMethod struct{ baseHandler }

// ValidatePathFindAccounts applies the ledger-dependent checks shared by the
// path_find APIs. The request must have an existing source account. A missing
// destination is only valid for native XRP payments that meet the effective
// account reserve; convert-all requests intentionally bypass that reserve
// check, matching rippled's PathRequest::isValid. operation identifies the
// caller in internal lookup diagnostics.
func ValidatePathFindAccounts(
	view types.LedgerStateView,
	srcAccount, dstAccount [20]byte,
	dstAmount state.Amount,
	convertAll bool,
	operation string,
) *rpcerrors.RpcError {
	if exists, err := view.Exists(keylet.Account(srcAccount)); err != nil {
		return rpcInternalError(operation+": source account lookup failed", err)
	} else if !exists {
		return rpcerrors.RpcErrorSrcActNotFound("Source account not found.")
	}

	if exists, err := view.Exists(keylet.Account(dstAccount)); err != nil {
		return rpcInternalError(operation+": destination account lookup failed", err)
	} else if !exists {
		if !dstAmount.IsNative() {
			return rpcerrors.RpcErrorActNotFound("Account not found.")
		}
		if !convertAll {
			fees, err := state.FeesForView(view)
			if err != nil {
				return rpcInternalError(operation+": fee settings lookup failed", err)
			}
			if dstAmount.Drops() < int64(fees.Reserve) {
				return rpcerrors.RpcErrorDstAmtMalformed("Destination amount/currency/issuer is malformed.")
			}
		}
	}

	return nil
}

func (m *ripplePathFindMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	if rpcErr := RequirePathSearch(ctx); rpcErr != nil {
		return nil, rpcErr
	}
	setLoadHeavy(ctx)

	probe := map[string]json.RawMessage{}
	if params != nil {
		if err := json.Unmarshal(params, &probe); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid parameters: " + err.Error())
		}
	}
	ledgerSpec, hasLedgerSelector, ledgerSpecErr := parseLedgerSpecifier(params)
	if ledgerSpecErr != nil {
		return nil, ledgerSpecErr
	}
	if rpcErr := requireLedgerService(ctx.Services); rpcErr != nil {
		return nil, rpcErr
	}
	var view types.LedgerStateView
	var meta *pathFindLedgerMeta
	var rpcErr *rpcerrors.RpcError
	info := ctx.Services.Ledger().GetServerInfo()
	usesLookup := hasLedgerSelector || info.Standalone
	if usesLookup {
		view, meta, rpcErr = resolvePathFindLedger(ctx, ledgerSpec, true)
		if rpcErr != nil {
			return nil, rpcErr
		}
		release, rpcErr := acquirePathfind(ctx)
		if rpcErr != nil {
			return nil, rpcErr
		}
		defer release()
	} else {
		if types.ValidatedLedgerStale(ctx.Services.Ledger(), info) {
			if ctx.ApiVersion == types.ApiVersion1 {
				return nil, rpcerrors.RpcErrorNoNetwork("")
			}
			return nil, rpcerrors.RpcErrorNotSynced("")
		}
		view, meta, rpcErr = resolvePathFindLedger(ctx, types.LedgerSpecifier{}, false)
		if rpcErr != nil {
			return nil, rpcErr
		}
	}

	request, rpcErr := ParsePathFindRequest(probe)
	if rpcErr != nil {
		return nil, meta.withLedger(rpcErr)
	}
	if view == nil {
		return nil, rpcerrors.NewRpcError(rpcerrors.RpcNO_CURRENT, "noCurrent", "noCurrent", "Current ledger is unavailable.")
	}

	// Existence checks. Reference: rippled PathRequest::isValid.
	if rpcErr := ValidatePathFindAccounts(view, request.SourceAccount, request.DestinationAccount, request.DestinationAmount, request.ConvertAll, "ripple_path_find"); rpcErr != nil {
		return nil, meta.withLedger(rpcErr)
	}

	// Run pathfinding at the production search level (rippled PATH_SEARCH).
	if !usesLookup {
		release, rpcErr := waitPathfind(ctx)
		if rpcErr != nil {
			return nil, rpcErr
		}
		defer release()
	}
	pr := request.NewSearch()
	result := pr.Execute(view)
	if result.Failed {
		return nil, rpcInternalInvariantError("ripple_path_find: path search failed")
	}
	ctx.ChargeAdditional(resource.FeePathFind(result.SourceAssetCount))

	response := ripplePathFindResponse{
		DestinationAccount:    state.EncodeAccountIDSafe(request.DestinationAccount),
		DestinationAmount:     formatAmountJSON(request.DestinationAmount),
		DestinationCurrencies: result.DestinationCurrencies,
		FullReply:             true, // legacy path always does a full reply (!fast)
		ID:                    probe["id"],
		SourceAccount:         state.EncodeAccountIDSafe(request.SourceAccount),
	}

	if meta != nil {
		if meta.current {
			response.LedgerCurrentIndex = meta.seq
		} else {
			response.LedgerHash = FormatLedgerHash(meta.hash)
			response.LedgerIndex = meta.seq
		}
		response.Validated = &meta.validated
	}

	for _, alt := range result.Alternatives {
		pathsComputed := alt.PathsComputed
		if pathsComputed == nil {
			pathsComputed = [][]payment.PathStep{}
		}
		jAlt := pathAlternativeJSON{
			// paths_canonical is always an empty array for the legacy
			// ripple_path_find API (rippled PathRequest::findPaths).
			PathsCanonical: []any{},
			PathsComputed:  pathsComputed,
			SourceAmount:   formatAmountJSON(alt.SourceAmount),
		}
		if request.ConvertAll {
			jAlt.DestinationAmount = formatAmountJSON(alt.DestinationAmount)
		}
		response.Alternatives = append(response.Alternatives, jAlt)
	}

	if response.Alternatives == nil {
		response.Alternatives = []pathAlternativeJSON{}
	}
	if response.DestinationCurrencies == nil {
		response.DestinationCurrencies = []string{}
	}
	sort.Strings(response.DestinationCurrencies)

	// Return a map so the server envelope flattens the fields directly
	// into `result` like rippled; non-map results get wrapped under
	// `result.data`, which no XRPL client understands.
	encoded, mErr := json.Marshal(response)
	if mErr != nil {
		return nil, rpcInternalError("ripple_path_find: response marshaling failed", mErr)
	}
	var flat map[string]any
	if uErr := json.Unmarshal(encoded, &flat); uErr != nil {
		return nil, rpcInternalError("ripple_path_find: response normalization failed", uErr)
	}
	return flat, nil
}

type PathFindRequest struct {
	SourceAccount      [20]byte
	DestinationAccount [20]byte
	DestinationAmount  state.Amount
	SendMax            *state.Amount
	SourceCurrencies   []payment.Issue
	ConvertAll         bool
	DomainID           *[32]byte
}

func (r *PathFindRequest) NewSearch() *pathfinder.PathRequest {
	request := pathfinder.NewPathRequest(r.SourceAccount, r.DestinationAccount, r.DestinationAmount, r.SendMax, r.SourceCurrencies, r.ConvertAll)
	request.SetDomainID(r.DomainID)
	return request
}

func ParsePathFindRequest(probe map[string]json.RawMessage) (*PathFindRequest, *rpcerrors.RpcError) {
	rawSrc, ok := probe["source_account"]
	if !ok {
		return nil, rpcerrors.RpcErrorSrcActMissing("Source account not provided.")
	}
	rawDst, ok := probe["destination_account"]
	if !ok {
		return nil, rpcerrors.RpcErrorDstActMissing("Destination account not provided.")
	}
	rawDstAmount, ok := probe["destination_amount"]
	if !ok {
		return nil, rpcerrors.RpcErrorDstAmtMissing("Destination amount/currency/issuer is missing.")
	}

	srcAccount, rpcErr := decodePathAccount(rawSrc, rpcerrors.RpcErrorSrcActMalformed("Source account is malformed."))
	if rpcErr != nil {
		return nil, rpcErr
	}
	dstAccount, rpcErr := decodePathAccount(rawDst, rpcerrors.RpcErrorDstActMalformed("Destination account is malformed."))
	if rpcErr != nil {
		return nil, rpcErr
	}

	dstAmount, err := parsePathFindAmount(rawDstAmount)
	if err != nil || !pathfinder.IsValidAsset(dstAmount) {
		return nil, rpcerrors.RpcErrorDstAmtMalformed("Destination amount/currency/issuer is malformed.")
	}

	// destination_amount of exactly -1 selects convert-all mode.
	convertAll := dstAmount.Value() == "-1"
	if !convertAll && dstAmount.Signum() <= 0 {
		return nil, rpcerrors.RpcErrorDstAmtMalformed("Destination amount/currency/issuer is malformed.")
	}

	var sendMax *state.Amount
	if rawSendMax, hasSendMax := probe["send_max"]; hasSendMax {
		// send_max requires destination_amount to be -1.
		if !convertAll {
			return nil, rpcerrors.RpcErrorDstAmtMalformed("Destination amount/currency/issuer is malformed.")
		}
		amt, smErr := parsePathFindAmount(rawSendMax)
		if smErr != nil || !pathfinder.IsValidAsset(amt) || (amt.Signum() <= 0 && amt.Value() != "-1") {
			return nil, rpcerrors.RpcErrorSendMaxMalformed("SendMax amount malformed.")
		}
		sendMax = &amt
	}

	srcCurrencies, rpcErr := parseSourceCurrencies(probe["source_currencies"], srcAccount, sendMax)
	if rpcErr != nil {
		return nil, rpcErr
	}

	var domainID *[32]byte
	if rawDomain, ok := probe["domain"]; ok {
		var parsed bool
		domainID, parsed = types.ParsePathFindDomain(rawDomain)
		if !parsed {
			return nil, rpcerrors.RpcErrorDomainMalformed("Domain is malformed.")
		}
	}
	return &PathFindRequest{
		SourceAccount:      srcAccount,
		DestinationAccount: dstAccount,
		DestinationAmount:  dstAmount,
		SendMax:            sendMax,
		SourceCurrencies:   srcCurrencies,
		ConvertAll:         convertAll,
		DomainID:           domainID,
	}, nil
}

func decodePathAccount(raw json.RawMessage, malformed *rpcerrors.RpcError) ([20]byte, *rpcerrors.RpcError) {
	if len(raw) != 0 && (raw[0] == '{' || raw[0] == '[') {
		return [20]byte{}, rpcerrors.RpcErrorInternal()
	}
	value, ok := rawJSONString(raw)
	if !ok {
		return [20]byte{}, malformed
	}
	id, err := state.DecodeAccountID(value)
	if err != nil {
		return [20]byte{}, malformed
	}
	return id, nil
}

// parsePathFindAmount normalizes issued currencies for trust line and book lookups.
func parsePathFindAmount(raw json.RawMessage) (state.Amount, error) {
	amount, err := tx.NumberContextForRules(nil).AmountFromJSON(raw)
	if err == nil && !amount.IsNative() && !amount.IsMPT() {
		amount.Currency = pathFindCurrency(amount.Currency)
	}
	return amount, err
}

func pathFindCurrency(code string) string {
	raw := keylet.CurrencyBytes(code)
	currency, _ := codec.DecodeCurrencyCode(raw[:])
	return currency
}

func parseSourceCurrencies(
	rawSC json.RawMessage,
	srcAccount [20]byte,
	sendMax *state.Amount,
) ([]payment.Issue, *rpcerrors.RpcError) {
	if rawSC == nil {
		return nil, nil
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(rawSC, &entries); err != nil || len(entries) == 0 || len(entries) > maxSrcCurrencies {
		return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
	}

	var sendMaxIssue payment.Issue
	if sendMax != nil {
		sendMaxIssue = payment.GetIssue(*sendMax)
	}

	var srcCurrencies []payment.Issue
	seen := make(map[payment.Issue]bool)
	add := func(issue payment.Issue) {
		if !seen[issue] {
			seen[issue] = true
			srcCurrencies = append(srcCurrencies, issue)
		}
	}

	for _, raw := range entries {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
		}
		rawCurrency, hasCurrency := fields["currency"]
		rawMPT, hasMPT := fields["mpt_issuance_id"]
		_, hasIssuer := fields["issuer"]
		if hasCurrency == hasMPT || (hasMPT && hasIssuer) {
			return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
		}
		if hasMPT {
			// An MPT asset may not carry another asset member; reject it before
			// parsing the identifier.
			if hasIssuer {
				return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
			}
			mptID, ok := rawJSONString(rawMPT)
			if !ok {
				return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
			}
			id, ok := pathfinder.ParseSourceMPTID(mptID)
			if !ok {
				return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
			}
			issue := payment.NewMPTIssue(id)
			if sendMax != nil && !issue.Equal(sendMaxIssue) {
				continue
			}
			add(issue)
			continue
		}
		currencyValue, ok := rawJSONString(rawCurrency)
		if !ok || !keylet.IsValidCurrencyCode(currencyValue) {
			return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
		}
		currency := pathFindCurrency(currencyValue)
		isXRPCur := currency == "XRP"

		var issuerID [20]byte
		if rawIssuer, hasIssuer := fields["issuer"]; hasIssuer {
			issuerStr, ok := rawJSONString(rawIssuer)
			if !ok {
				return nil, rpcerrors.RpcErrorSrcIsrMalformed("Source issuer is malformed.")
			}
			id, err := state.DecodeIssuer(issuerStr)
			if err != nil {
				return nil, rpcerrors.RpcErrorSrcIsrMalformed("Source issuer is malformed.")
			}
			issuerID = id
		}

		if isXRPCur {
			if issuerID != ([20]byte{}) {
				return nil, rpcerrors.RpcErrorSrcCurMalformed("Source currency is malformed.")
			}
		} else if issuerID == ([20]byte{}) {
			issuerID = srcAccount
		}

		if sendMax != nil {
			// If the currencies don't match, ignore the source currency.
			if sendMaxIssue.IsMPT || keylet.CurrencyBytes(currency) != keylet.CurrencyBytes(sendMaxIssue.Currency) {
				continue
			}
			// If neither issuer is the source and they are not equal, the
			// source issuer is illegal.
			if issuerID != srcAccount && sendMaxIssue.Issuer != srcAccount && issuerID != sendMaxIssue.Issuer {
				return nil, rpcerrors.RpcErrorSrcIsrMalformed("Source issuer is malformed.")
			}
			if issuerID == srcAccount {
				issuerID = sendMaxIssue.Issuer
			}
		}

		add(payment.Issue{Currency: currency, Issuer: issuerID})
	}

	return srcCurrencies, nil
}

// pathFindLedgerMeta carries the metadata of an explicitly selected ledger,
// merged into the response like rippled's RPC::lookupLedger result.
type pathFindLedgerMeta struct {
	current   bool
	seq       uint32
	hash      [32]byte
	validated bool
}

func (meta *pathFindLedgerMeta) withLedger(err *rpcerrors.RpcError) *rpcerrors.RpcError {
	if meta == nil {
		return err
	}
	fields := map[string]any{"validated": meta.validated}
	if meta.current {
		fields["ledger_current_index"] = meta.seq
	} else {
		fields["ledger_hash"] = FormatLedgerHash(meta.hash)
		fields["ledger_index"] = meta.seq
	}
	return err.WithExtra(fields)
}

type selectedPathFindLedger struct {
	view   types.LedgerStateView
	reader types.LedgerReader
}

func (l selectedPathFindLedger) Sequence() uint32  { return l.reader.Sequence() }
func (l selectedPathFindLedger) Hash() [32]byte    { return l.reader.Hash() }
func (l selectedPathFindLedger) IsValidated() bool { return l.reader.IsValidated() }

// resolvePathFindLedger selects the ledger to run pathfinding on. With no
// selector the closed ledger is used and no metadata is reported.
func resolvePathFindLedger(
	ctx *types.RpcContext,
	spec types.LedgerSpecifier,
	hasSelector bool,
) (types.LedgerStateView, *pathFindLedgerMeta, *rpcerrors.RpcError) {
	if !hasSelector {
		view, err := ctx.Services.LedgerViews().GetClosedLedgerView()
		if err != nil {
			return nil, nil, rpcerrors.NewRpcError(rpcerrors.RpcNO_CURRENT, "noCurrent", "noCurrent", "Current ledger is unavailable.")
		}
		return view, nil, nil
	}
	selection, rpcErr := parseLedgerSelectorInput(spec, ledgerselector.Current())
	if rpcErr != nil {
		return nil, nil, rpcErr
	}

	source, ok := ctx.Services.Ledger().(types.LedgerViewSource)
	if !ok {
		return nil, nil, rpcerrors.RpcErrorLgrNotFound("ledgerNotFound")
	}
	bySequence := func(sequence uint32) (selectedPathFindLedger, bool, error) {
		view, reader, err := source.GetLedgerViewBySeq(sequence)
		selected := selectedPathFindLedger{view: view, reader: reader}
		return selected, view != nil && reader != nil, err
	}
	byHash := func(hash [32]byte) (selectedPathFindLedger, bool, error) {
		view, reader, err := source.GetLedgerViewByHash(hash)
		selected := selectedPathFindLedger{view: view, reader: reader}
		return selected, view != nil && reader != nil, err
	}
	current := func() (selectedPathFindLedger, bool, error) {
		view, reader, err := source.GetOpenLedgerView()
		selected := selectedPathFindLedger{view: view, reader: reader}
		return selected, view != nil && reader != nil, err
	}
	shortcuts, _ := source.(types.LedgerShortcutSource)
	shortcut := func(name string) (selectedPathFindLedger, bool, error) {
		view, reader, err := shortcuts.GetLedgerViewByShortcut(ctx.Context, name)
		return selectedPathFindLedger{view: view, reader: reader}, view != nil && reader != nil, err
	}
	validated := func() (selectedPathFindLedger, bool, error) {
		if shortcuts != nil {
			return shortcut("validated")
		}
		sequence := ctx.Services.Ledger().GetValidatedLedgerIndex()
		if sequence == 0 {
			return selectedPathFindLedger{}, false, nil
		}
		return bySequence(sequence)
	}
	resolved, rpcErr := resolveRPCSelection(ctx, selection, ledgerselector.Callbacks[selectedPathFindLedger]{
		Current: current,
		Closed: func() (selectedPathFindLedger, bool, error) {
			if shortcuts != nil {
				return shortcut("closed")
			}
			return byHash(ctx.Services.Ledger().GetServerInfo().ClosedLedgerHash)
		},
		Validated:  validated,
		BySequence: bySequence,
		ByHash:     byHash,
	})
	if rpcErr != nil {
		return nil, nil, rpcErr
	}
	return resolved.Value.view, &pathFindLedgerMeta{
		current:   !resolved.Value.reader.IsClosed(),
		seq:       resolved.Sequence,
		hash:      resolved.Hash,
		validated: resolved.Validated,
	}, nil
}

// formatAmountJSON formats an Amount for JSON output, matching rippled's
// STAmount::getJson(JsonOptions::none) behavior.
// XRP amounts are serialized as a string of drops.
// IOU amounts are serialized as {"currency": ..., "issuer": ..., "value": ...}.
func formatAmountJSON(amt state.Amount) any {
	if amt.IsNative() {
		return amt.Value()
	}
	if amt.IsMPT() {
		return map[string]string{
			"mpt_issuance_id": amt.MPTIssuanceID(),
			"value":           amt.Value(),
		}
	}
	return map[string]string{
		"currency": amt.Currency,
		"issuer":   amt.Issuer,
		"value":    amt.Value(),
	}
}
