package rpc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestWebSocketSubscribeDeliversRequestAPIVersion(t *testing.T) {
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	mptID := strings.Repeat("1", 48)
	proposedHash := strings.Repeat("A", 64)

	publishTransaction := func(p *Publisher) {
		p.PublishTransaction(publisherTestTransactionEvent(), []string{account})
	}
	publishProposed := func(p *Publisher) {
		p.PublishProposedTransaction(NewProposedTransactionEvent(
			json.RawMessage(`{"TransactionType":"Payment","Amount":"100"}`),
			"tesSUCCESS",
			0,
			"The transaction was applied.",
			2,
			proposedHash,
		), []string{account})
	}
	publishBook := func(p *Publisher) {
		p.PublishOrderBookChange(publisherTestTransactionEvent(), []types.OrderBookSpec{{
			TakerGets: types.CurrencySpec{Currency: "USD", Issuer: account},
			TakerPays: types.CurrencySpec{Currency: "XRP"},
		}})
	}
	publishMPT := func(p *Publisher) {
		event := publisherTestTransactionEvent()
		event.Meta = json.RawMessage(`{"TransactionResult":"tesSUCCESS","mpt_issuance_id":"ABCD","AffectedNodes":[
			{"ModifiedNode":{"LedgerEntryType":"MPToken","FinalFields":{"MPTokenIssuanceID":"` + mptID + `"}}}
		]}`)
		p.PublishTransaction(event, nil)
	}
	publishValidation := func(p *Publisher) {
		closeTime := uint32(0)
		p.PublishValidation(&ValidationEvent{
			Type:                "validationReceived",
			Amendments:          []string{},
			Data:                "ABCD",
			Flags:               1,
			Full:                true,
			LedgerHash:          strings.Repeat("A", 64),
			LedgerIndex:         42,
			CloseTime:           &closeTime,
			Signature:           "CAFE",
			SigningTime:         800000000,
			ValidationPublicKey: "n9Example",
		})
	}
	assertProposed := func(t *testing.T, data []byte, apiVersion int) {
		assertPublishedProposedVersion(t, data, apiVersion, proposedHash)
	}
	assertValidation := func(t *testing.T, data []byte, apiVersion int) {
		var payload map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &payload))
		require.Equal(t, `"validationReceived"`, string(payload["type"]))
		require.Equal(t, `[]`, string(payload["amendments"]))
		if apiVersion == types.ApiVersion1 {
			require.Equal(t, `"42"`, string(payload["ledger_index"]))
			return
		}
		require.Equal(t, "42", string(payload["ledger_index"]))
	}

	streams := []struct {
		name    string
		params  string
		publish func(*Publisher)
		assert  func(*testing.T, []byte, int)
	}{
		{"transactions", `"streams":["transactions"]`, publishTransaction, assertPublishedTransactionVersion},
		{"accounts", `"accounts":["` + account + `"]`, publishTransaction, assertPublishedTransactionVersion},
		{"transactions_proposed", `"streams":["transactions_proposed"]`, publishProposed, assertProposed},
		{"accounts_proposed", `"accounts_proposed":["` + account + `"]`, publishProposed, assertProposed},
		{"books", `"books":[{"taker_gets":{"currency":"USD","issuer":"` + account + `"},"taker_pays":{"currency":"XRP"}}]`, publishBook, assertPublishedTransactionVersion},
		{"mpt_issuances", `"mpt_issuances":["` + mptID + `"]`, publishMPT, assertPublishedTransactionVersion},
		{"validations", `"streams":["validations"]`, publishValidation, assertValidation},
	}
	versions := []struct {
		name  string
		field string
		want  int
	}{
		{"none", ``, types.ApiVersion1},
		{"1", `"api_version":1,`, types.ApiVersion1},
		{"2", `"api_version":2,`, types.ApiVersion2},
	}
	for _, version := range versions {
		for _, stream := range streams {
			t.Run(fmt.Sprintf("api_version=%s/%s", version.name, stream.name), func(t *testing.T) {
				ws, client := dialSubscribeTestWebSocket(t)
				subscribeTestWebSocket(t, client, `{"command":"subscribe",`+version.field+stream.params+`}`)
				stream.publish(NewPublisher(ws.SubscriptionManager()))
				stream.assert(t, readSubscribeTestWebSocket(t, client), version.want)
			})
		}
	}
}

func TestWebSocketResubscribeAppliesLatestAPIVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  string
		second string
		want   int
	}{
		{"2_then_none", `{"command":"subscribe","api_version":2,"streams":["transactions"]}`, `{"command":"subscribe"}`, types.ApiVersion1},
		{"none_then_2", `{"command":"subscribe","streams":["transactions"]}`, `{"command":"subscribe","api_version":2}`, types.ApiVersion2},
		{"1_then_2_ledger", `{"command":"subscribe","api_version":1,"streams":["transactions"]}`, `{"command":"subscribe","api_version":2,"streams":["ledger"]}`, types.ApiVersion2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, client := dialSubscribeTestWebSocket(t)
			subscribeTestWebSocket(t, client, tc.first)
			subscribeTestWebSocket(t, client, tc.second)
			NewPublisher(ws.SubscriptionManager()).PublishTransaction(publisherTestTransactionEvent(), nil)
			assertPublishedTransactionVersion(t, readSubscribeTestWebSocket(t, client), tc.want)
		})
	}
}

func dialSubscribeTestWebSocket(t *testing.T) (*WebSocketServer, *websocket.Conn) {
	t.Helper()
	ws := NewWebSocketServer(WebSocketServerOptions{Timeout: 30 * time.Second})
	httpSrv := httptest.NewServer(http.HandlerFunc(ws.ServeHTTP))
	t.Cleanup(httpSrv.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpSrv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return ws, client
}

func subscribeTestWebSocket(t *testing.T, client *websocket.Conn, request string) {
	t.Helper()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(request)))
	var response struct {
		Status string `json:"status"`
		Type   string `json:"type"`
	}
	require.NoError(t, json.Unmarshal(readSubscribeTestWebSocket(t, client), &response))
	require.Equal(t, "success", response.Status)
	require.Equal(t, "response", response.Type)
}

func readSubscribeTestWebSocket(t *testing.T, client *websocket.Conn) []byte {
	t.Helper()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, data, err := client.ReadMessage()
	require.NoError(t, err)
	return data
}
