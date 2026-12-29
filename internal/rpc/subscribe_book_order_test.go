package rpc

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/require"
)

func TestSubscribeBookErrorOrder(t *testing.T) {
	xrp := map[string]any{"currency": "XRP"}
	usd := map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}
	badCurrency := map[string]any{"currency": "DD"}
	badIssuer := map[string]any{"currency": "USD", "issuer": "bad"}
	valid := map[string]any{"taker_pays": xrp, "taker_gets": usd}
	for _, tc := range []struct {
		name           string
		book           map[string]any
		code           int
		token, message string
	}{
		{"same XRP", map[string]any{"taker_pays": xrp, "taker_gets": xrp}, 42, "badMarket", "No such market."},
		{"same issue", map[string]any{"taker_pays": usd, "taker_gets": usd}, 42, "badMarket", "No such market."},
		{"pays currency", map[string]any{"taker_pays": badCurrency, "taker_gets": usd}, 69, "srcCurMalformed", "Source currency is malformed."},
		{"gets currency", map[string]any{"taker_pays": xrp, "taker_gets": badCurrency}, 51, "dstAmtMalformed", "Destination amount/currency/issuer is malformed."},
		{"pays issuer", map[string]any{"taker_pays": badIssuer, "taker_gets": xrp}, 70, "srcIsrMalformed", "Source issuer is malformed."},
		{"gets issuer", map[string]any{"taker_pays": xrp, "taker_gets": badIssuer}, 53, "dstIsrMalformed", "Destination issuer is malformed."},
		{"taker", map[string]any{"taker_pays": xrp, "taker_gets": usd, "taker": "bad"}, 35, "actMalformed", "Account malformed."},
		{"domain", map[string]any{"taker_pays": xrp, "taker_gets": usd, "domain": "bad"}, 97, "domainMalformed", "Domain is malformed."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client := dialSubscribeTestWebSocket(t)
			check := func(books []any, code int, token, message string) {
				t.Helper()
				req := map[string]any{"command": "subscribe", "id": float64(12), "books": books}
				require.Equal(t, map[string]any{
					"id": float64(12), "request": req, "type": "response", "status": "error",
					"error_code": float64(code), "error": token, "error_message": message,
				}, wsCall(t, client, req))
			}
			for _, tail := range []any{float64(1), "bad", true, []any{}, nil, map[string]any{}} {
				check([]any{tc.book, tail}, tc.code, tc.token, tc.message)
				check([]any{valid, tc.book, tail}, tc.code, tc.token, tc.message)
				check([]any{tail, tc.book}, 31, "invalidParams", "Invalid parameters.")
			}
		})
	}
}

func TestSubscribeBookErrorDelivery(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	xrp := types.CurrencySpec{Currency: "XRP"}
	usd := types.CurrencySpec{Currency: "USD", Issuer: issuer}
	forward := types.OrderBookSpec{TakerPays: xrp, TakerGets: usd}
	reverse := types.OrderBookSpec{TakerPays: usd, TakerGets: xrp}
	forwardBook := map[string]any{"taker_pays": xrp, "taker_gets": usd}
	reverseBook := map[string]any{"taker_pays": usd, "taker_gets": xrp}
	invalid := map[string]any{"taker_pays": xrp, "taker_gets": xrp}
	for _, tc := range []struct {
		name, command string
		prior         []any
		prefix        map[string]any
		want          []string
	}{
		{"fresh", "subscribe", nil, forwardBook, nil},
		{"existing", "subscribe", []any{forwardBook}, reverseBook, []string{"forward"}},
		{"remove", "unsubscribe", []any{forwardBook, reverseBook}, forwardBook, []string{"reverse", "cancellation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, client := dialSubscribeTestWebSocket(t)
			if tc.prior != nil {
				reply := wsCall(t, client, map[string]any{"command": "subscribe", "books": tc.prior})
				require.Equal(t, "success", reply["status"])
			}
			reply := wsCall(t, client, map[string]any{"command": tc.command, "books": []any{tc.prefix, invalid, 1}})
			require.Equal(t, float64(42), reply["error_code"])
			publish := func(book types.OrderBookSpec, name string) {
				data := []byte(`{"event":"` + name + `"}`)
				ws.SubscriptionManager().BroadcastToOrderBooksVersioned(data, data, []types.OrderBookSpec{book})
			}
			publish(forward, "forward")
			publish(reverse, "reverse")
			publish(reverse, "cancellation")
			for _, event := range tc.want {
				require.JSONEq(t, `{"event":"`+event+`"}`, string(readSubscribeTestWebSocket(t, client)))
			}
			subscribeTestWebSocket(t, client, `{"command":"unsubscribe"}`)
		})
	}
}
