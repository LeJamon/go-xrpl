package rpc

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// defaultBookSnapshotLimit caps the synthetic snapshot returned in the
// subscribe acknowledgement so a noisy market cannot exceed the frame limit.
const defaultBookSnapshotLimit uint32 = 60

func (ws *WebSocketServer) executeSubscribe(wsConn *websocketConnection, ctx *types.RpcContext, cmd types.WebSocketCommand) (any, *rpcerrors.RpcError) {
	var request types.SubscriptionRequest
	if len(cmd.Params) > 0 {
		if err := json.Unmarshal(cmd.Params, &request); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid subscription parameters.")
		}
	}
	// url requests are server-to-server (RPCSub) subscriptions: events go
	// to the url's subscriber, not to this WebSocket connection.
	if request.HasURL() {
		if !ctx.Role.IsAdmin() {
			return nil, rpcerrors.RpcErrorNoPermission("subscribe")
		}
		result, rpcErr := ws.urlSubscriptions.Subscribe(ctx, request)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return result, nil
	}
	serverState := sampleServerSubscriptionState(ctx, request)
	listCharger := newSubscriptionListCharger(ctx)

	prefix, err := subscriptionRequestExcluding(cmd.Params, "books", "account_history_tx_stream", "mpt_issuances")
	if err != nil {
		return nil, rpcerrors.RpcErrorInvalidParams("Invalid subscription parameters.")
	}
	prefix.ApiVersion = ctx.ApiVersion
	scope := ws.subscriptionManager.NewRequestScope()
	scope.SetListCharge(listCharger.add)
	if rpcErr := ws.subscriptionManager.HandleSubscribeScoped(wsConn.registration, scope, prefix, ctx.Role.IsAdmin()); rpcErr != nil {
		return nil, rpcErr
	}
	history, rpcErr := prepareAccountHistorySubscribe(ctx, request)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if history != nil {
		if rpcErr := history.validate(wsConn.Connection); rpcErr != nil {
			return nil, rpcErr
		}
		if rpcErr := ws.subscriptionManager.ReserveAccountHistory(wsConn.registration, history.account); rpcErr != nil {
			return nil, rpcErr
		}
	}
	historyReserved := history != nil
	historyApplied := false
	defer func() {
		if historyReserved && !historyApplied {
			ws.subscriptionManager.RemoveAccountHistory(wsConn.registration, history.account)
		}
	}()
	if history != nil {
		history.apply(wsConn.Connection)
		historyApplied = true
	}
	books := request.OnlyBooks()
	books.ApiVersion = ctx.ApiVersion
	if rpcErr := ws.subscriptionManager.HandleSubscribeBooksScoped(wsConn.registration, scope, books); rpcErr != nil {
		return nil, rpcErr
	}
	result := buildSubscribeAckSampled(ws.ledgerInfoProvider, ctx, request, serverState)
	if rpcErr := ws.subscriptionManager.HandleSubscribeScoped(wsConn.registration, scope, request.OnlyMPTIssuances(), ctx.Role.IsAdmin()); rpcErr != nil {
		return nil, rpcErr
	}

	if history != nil {
		result["warning"] = accountHistoryWarning
	}
	return result, nil
}
func subscriptionRequestExcluding(params json.RawMessage, fields ...string) (types.SubscriptionRequest, error) {
	var request types.SubscriptionRequest
	if len(params) == 0 {
		return request, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(params, &raw); err != nil {
		return request, err
	}
	for _, field := range fields {
		delete(raw, field)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return request, err
	}
	err = json.Unmarshal(data, &request)
	return request, err
}
func applySubscriptionBooks(raw json.RawMessage, apply func(types.SubscriptionRequest) *rpcerrors.RpcError) *rpcerrors.RpcError {
	if raw == nil {
		return nil
	}
	if rawJSONNull(raw) {
		request, err := subscriptionRequestForBooks(raw)
		if err != nil {
			return rpcerrors.RpcErrorInvalidParams("Invalid subscription parameters.")
		}
		return apply(request)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		request, decodeErr := subscriptionRequestForBooks(raw)
		if decodeErr != nil {
			return rpcerrors.RpcErrorInvalidParams("Invalid subscription parameters.")
		}
		return apply(request)
	}
	for decoder.More() {
		var book json.RawMessage
		if err := decoder.Decode(&book); err != nil {
			return rpcerrors.RpcErrorInvalidParams("Invalid subscription parameters.")
		}
		request, err := subscriptionRequestForBooks(json.RawMessage("[" + string(book) + "]"))
		if err != nil {
			return rpcerrors.RpcErrorInvalidParams("Invalid subscription parameters.")
		}
		if rpcErr := apply(request); rpcErr != nil {
			return rpcErr
		}
	}
	if _, err := decoder.Token(); err != nil {
		return rpcerrors.RpcErrorInvalidParams("Invalid subscription parameters.")
	}
	return nil
}

func applyRequestBooks(request types.SubscriptionRequest, apply func(types.SubscriptionRequest) *rpcerrors.RpcError) *rpcerrors.RpcError {
	wire := request.WireArrays()
	if wire.Present {
		return applySubscriptionBooks(wire.Books, apply)
	}
	for _, book := range request.Books {
		if rpcErr := apply(types.SubscriptionRequest{Books: []types.BookRequest{book}}); rpcErr != nil {
			return rpcErr
		}
	}
	return nil
}

func subscriptionRequestForBooks(books json.RawMessage) (types.SubscriptionRequest, error) {
	data, err := json.Marshal(map[string]json.RawMessage{"books": books})
	if err != nil {
		return types.SubscriptionRequest{}, err
	}
	var request types.SubscriptionRequest
	err = json.Unmarshal(data, &request)
	return request, err
}
func (ws *WebSocketServer) finishUnsubscribe(wsConn *websocketConnection, request types.SubscriptionRequest, params json.RawMessage, ctx *types.RpcContext, listCharger *subscriptionListCharger) *rpcerrors.RpcError {
	prefix, err := subscriptionRequestExcluding(params, "books", "account_history_tx_stream", "mpt_issuances")
	if err != nil {
		return rpcerrors.RpcErrorInvalidParams("Invalid unsubscription parameters.")
	}
	scope := ws.subscriptionManager.NewRequestScope()
	scope.SetListCharge(listCharger.add)
	if rpcErr := ws.subscriptionManager.HandleUnsubscribeScoped(wsConn.registration, scope, prefix); rpcErr != nil {
		return rpcErr
	}
	history, rpcErr := prepareAccountHistoryUnsubscribe(ctx, request)
	if rpcErr != nil {
		return rpcErr
	}
	if history != nil {
		history.apply(wsConn.Connection)
		if history.service != nil && !history.historyOnly {
			ws.subscriptionManager.RemoveAccountHistory(wsConn.registration, history.account)
		}
	}
	if rpcErr := ws.subscriptionManager.HandleUnsubscribeScoped(wsConn.registration, scope, request.OnlyBooks()); rpcErr != nil {
		return rpcErr
	}
	return ws.subscriptionManager.HandleUnsubscribeScoped(wsConn.registration, scope, request.OnlyMPTIssuances())
}

type subscriptionListCharger struct {
	ctx     *types.RpcContext
	entries uint64
}

func newSubscriptionListCharger(ctx *types.RpcContext) *subscriptionListCharger {
	return &subscriptionListCharger{ctx: ctx}
}

func (c *subscriptionListCharger) add(entries int) {
	if c == nil || c.ctx == nil || entries <= 0 {
		return
	}
	const maxUint32 = uint64(^uint32(0))
	delta := uint64(entries)
	if c.entries > maxUint32-delta {
		c.entries = maxUint32
	} else {
		c.entries += delta
	}
	units := c.entries/20 + 1
	cost := units * uint64(resource.FeeReferenceRPC().Cost())
	if cost > maxUint32 {
		cost = maxUint32
	}
	if uint32(cost) > c.ctx.LoadCost {
		c.ctx.LoadCost = uint32(cost)
	}
}

func addSubscriptionLoadCost(ctx *types.RpcContext, cost int) {
	if ctx == nil || cost <= 0 {
		return
	}
	maximum := uint64(^uint32(0))
	total := uint64(ctx.LoadCost) + uint64(cost)
	if total > maximum {
		ctx.LoadCost = ^uint32(0)
		return
	}
	ctx.LoadCost = uint32(total)
}

func maxSubscriptionLoadCost(current uint32, candidate int) uint32 {
	if candidate > int(current) {
		return uint32(candidate)
	}
	return current
}

func (ws *WebSocketServer) executeUnsubscribe(wsConn *websocketConnection, ctx *types.RpcContext, cmd types.WebSocketCommand) (any, *rpcerrors.RpcError) {
	var request types.SubscriptionRequest
	if len(cmd.Params) > 0 {
		if err := json.Unmarshal(cmd.Params, &request); err != nil {
			return nil, rpcerrors.RpcErrorInvalidParams("Invalid unsubscription parameters.")
		}
	}
	// See handleSubscribe: url requests target the RPCSub registry.
	if request.HasURL() {
		if !ctx.Role.IsAdmin() {
			return nil, rpcerrors.RpcErrorNoPermission("unsubscribe")
		}
		result, rpcErr := ws.urlSubscriptions.Unsubscribe(ctx, request)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return result, nil
	}

	listCharger := newSubscriptionListCharger(ctx)
	if rpcErr := ws.finishUnsubscribe(wsConn, request, cmd.Params, ctx, listCharger); rpcErr != nil {
		return nil, rpcErr
	}

	return map[string]any{}, nil
}

// buildSubscribeAckSampled assembles the subscribe response payload shared by the
// WebSocket and url (RPCSub) subscribe paths: current ledger info when the
// ledger stream is among the requested streams, and a synthetic book-offers
// snapshot for any `snapshot:true` book.
//
// The ledger ack field set mirrors rippled subLedger: fee_ref only while
// XRPFees is disabled, network_id is present when a validated ledger exists; per-ledger pubLedger
// events (LedgerCloseEvent) carry txn_count separately. The snapshot block
// mirrors rippled
// Subscribe.cpp:339-394: when snapshot is set, the response carries `offers`
// (or `bids`/`asks` if `both` is set) populated by NetworkOPs::getBookPage.
// It reuses the ledger service's GetBookOffers — the same code path the
// book_offers RPC uses — so the snapshot a subscriber gets in the ack is
// identical to what they would have read with a separate book_offers call.
func sampleServerSubscriptionState(ctx *types.RpcContext, request types.SubscriptionRequest) map[string]any {
	if !slices.Contains(request.Streams, types.SubServer) {
		return nil
	}
	return handlers.ServerSubscriptionState(ctx.Services, ctx.Role.IsAdmin())
}

func buildSubscribeAckSampled(ledgerInfoProvider types.LedgerInfoProvider, ctx *types.RpcContext, request types.SubscriptionRequest, serverState map[string]any) map[string]any {
	result := make(map[string]any)
	for key, value := range serverState {
		result[key] = value
	}

	if slices.Contains(request.Streams, types.SubLedger) {
		if ledgerInfoProvider != nil {
			info := ledgerInfoProvider.GetCurrentLedgerInfo()
			if info != nil {
				if info.LedgerAvailable {
					result["ledger_index"] = info.LedgerIndex
					result["ledger_hash"] = info.LedgerHash
					result["ledger_time"] = info.LedgerTime
					result["fee_base"] = info.FeeBase
					// rippled emits the deprecated fee_ref only while XRPFees
					// is disabled; network_id is present with ledger fields.
					if !info.XRPFeesEnabled {
						result["fee_ref"] = info.FeeRef
					}
					result["reserve_base"] = info.ReserveBase
					result["reserve_inc"] = info.ReserveInc
					info.SmartEscrowFields.AddTo(result)
					result["network_id"] = info.NetworkID
				}
				if info.ValidatedLedgersPresent {
					result["validated_ledgers"] = info.ValidatedLedgers
				}
			}
		}
	}

	hasSnapshot := false
	for _, book := range request.Books {
		if book.Snapshot || book.StateNow {
			hasSnapshot = true
			break
		}
	}
	if !hasSnapshot {
		return result
	}
	publishedLedger, published := publishedLedgerIndex(ctx)
	if !published {
		return result
	}
	for _, book := range request.Books {
		if (!book.Snapshot && !book.StateNow) || ctx.Services == nil || ctx.Services.Ledger() == nil {
			continue
		}
		pays, gets, domain, rpcErr := subscription.SnapshotBook(book)
		if rpcErr != nil {
			continue
		}
		if book.Both || book.BothSides {
			bids, _ := snapshotBookAt(ctx, gets, pays, book.Taker, domain, publishedLedger)
			asks, _ := snapshotBookAt(ctx, pays, gets, book.Taker, domain, publishedLedger)
			if bids != nil {
				result["bids"] = appendOffers(result["bids"], bids)
			}
			if asks != nil {
				result["asks"] = appendOffers(result["asks"], asks)
			}
			continue
		}
		offers, _ := snapshotBookAt(ctx, gets, pays, book.Taker, domain, publishedLedger)
		if offers != nil {
			result["offers"] = appendOffers(result["offers"], offers)
		}
	}

	return result
}

// Errors are squashed — a snapshot failure mustn't
// reject the entire subscribe (rippled Subscribe.cpp:339-394 ignores
// the snapshot block on lookup failure too).
func publishedLedgerIndex(ctx *types.RpcContext) (string, bool) {
	if ctx == nil || ctx.Services == nil {
		return "", false
	}
	ledger := ctx.Services.Ledger()
	if ledger == nil {
		return "", false
	}
	info := ledger.GetServerInfo()
	if !info.HavePublished {
		return "", false
	}
	return strconv.FormatUint(uint64(info.PublishedLedgerSeq), 10), true
}

func snapshotBook(ctx *types.RpcContext, takerGets, takerPays types.Amount, taker, domain string) ([]types.BookOffer, error) {
	ledgerIndex, ok := publishedLedgerIndex(ctx)
	if !ok {
		return nil, nil
	}
	return snapshotBookAt(ctx, takerGets, takerPays, taker, domain, ledgerIndex)
}

func snapshotBookAt(ctx *types.RpcContext, takerGets, takerPays types.Amount, taker, domain, ledgerIndex string) ([]types.BookOffer, error) {
	if ctx == nil || ctx.Services == nil || ctx.Services.Ledger() == nil {
		return nil, nil
	}
	ledger := ctx.Services.Ledger()
	if ctx.ResourceConsumer != nil {
		ctx.ResourceConsumer.Charge(resource.FeeMediumBurdenRPC(), "")
	} else {
		addSubscriptionLoadCost(ctx, resource.FeeMediumBurdenRPC().Cost())
	}
	res, err := ledger.GetBookOffers(ctx.Context, takerGets, takerPays, taker, domain, ledgerIndex, defaultBookSnapshotLimit, "", false)
	if err != nil || res == nil {
		return nil, err
	}
	return res.Offers, nil
}
func appendOffers(prev any, more []types.BookOffer) []types.BookOffer {
	if prev == nil {
		return more
	}
	if existing, ok := prev.([]types.BookOffer); ok {
		return append(existing, more...)
	}
	return more
}
