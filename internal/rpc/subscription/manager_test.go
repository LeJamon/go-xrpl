package subscription

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testIssuer   = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	testAccountB = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
	testMPTA     = "000000000000000000000000000000000000000000000001"
	testMPTB     = "000000000000000000000000000000000000000000000002"
)

func attach(t testing.TB, manager *Manager, id string, queue int) (*Connection, *Registration) {
	t.Helper()
	connection := NewConnection(id, make(chan []byte, queue))
	registration, ok := manager.Attach(connection)
	require.True(t, ok)
	t.Cleanup(func() { manager.Detach(registration) })
	return connection, registration
}

func decodeRequest(t testing.TB, body string) types.SubscriptionRequest {
	t.Helper()
	var request types.SubscriptionRequest
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	return request
}

func TestBookAssetCombinations(t *testing.T) {
	tests := []struct {
		name string
		pays string
		gets string
	}{
		{"mpt-xrp", `{"mpt_issuance_id":"` + testMPTA + `"}`, `{"currency":"XRP"}`},
		{"mpt-iou", `{"mpt_issuance_id":"` + testMPTA + `"}`, `{"currency":"USD","issuer":"` + testIssuer + `"}`},
		{"mpt-mpt", `{"mpt_issuance_id":"` + testMPTA + `"}`, `{"mpt_issuance_id":"` + testMPTB + `"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager()
			_, registration := attach(t, manager, test.name, 1)
			request := decodeRequest(t, `{"books":[{"taker_pays":`+test.pays+`,"taker_gets":`+test.gets+`}]}`)
			require.Nil(t, manager.HandleSubscribe(registration, request, true))
			assert.Equal(t, 1, registration.Snapshot().BookCount())
		})
	}
}

func TestBookAssetErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
		code int
	}{
		{"mixed pays", `{"books":[{"taker_pays":{"mpt_issuance_id":"` + testMPTA + `","currency":"USD"},"taker_gets":{"currency":"XRP"}}]}`, rpcerrors.RpcINVALID_PARAMS},
		{"mixed gets", `{"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"mpt_issuance_id":"` + testMPTA + `","issuer":"` + testIssuer + `"}}]}`, rpcerrors.RpcINVALID_PARAMS},
		{"malformed pays", `{"books":[{"taker_pays":{"mpt_issuance_id":"xyz"},"taker_gets":{"currency":"XRP"}}]}`, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"malformed gets", `{"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"mpt_issuance_id":"xyz"}}]}`, rpcerrors.RpcDST_AMT_MALFORMED},
		{"same mpt", `{"books":[{"taker_pays":{"mpt_issuance_id":"` + testMPTA + `"},"taker_gets":{"mpt_issuance_id":"` + testMPTA + `"}}]}`, rpcerrors.RpcBAD_MARKET},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager()
			_, registration := attach(t, manager, test.name, 1)
			rpcErr := manager.HandleSubscribe(registration, decodeRequest(t, test.body), true)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.code, rpcErr.Code)
		})
	}
}

func TestBookOptionalFieldPresenceAndPrecedence(t *testing.T) {
	base := `"taker_pays":{"currency":"USD","issuer":"` + testIssuer + `"},"taker_gets":{"currency":"XRP"}`
	for _, test := range []struct {
		name  string
		field string
		code  int
	}{
		{"null taker", `"taker":null`, rpcerrors.RpcACT_MALFORMED},
		{"empty taker", `"taker":""`, rpcerrors.RpcACT_MALFORMED},
		{"numeric taker", `"taker":1`, rpcerrors.RpcACT_MALFORMED},
		{"null domain", `"domain":null`, rpcerrors.RpcDOMAIN_MALFORMED},
		{"empty domain", `"domain":""`, rpcerrors.RpcDOMAIN_MALFORMED},
		{"numeric domain", `"domain":0`, rpcerrors.RpcDOMAIN_MALFORMED},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager()
			_, registration := attach(t, manager, test.name, 1)
			rpcErr := manager.HandleSubscribe(registration, decodeRequest(t, `{"books":[{`+base+`,`+test.field+`}]}`), true)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.code, rpcErr.Code)
		})
	}

	manager := NewManager()
	_, registration := attach(t, manager, "unsubscribe-taker", 1)
	subscribe := decodeRequest(t, `{"books":[{`+base+`}]}`)
	require.Nil(t, manager.HandleSubscribe(registration, subscribe, true))
	unsubscribe := decodeRequest(t, `{"books":[{`+base+`,"taker":null}]}`)
	require.Nil(t, manager.HandleUnsubscribe(registration, unsubscribe))
	assert.Zero(t, registration.Snapshot().BookCount())

	same := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"0"},"taker":null}]}`)
	rpcErr := manager.HandleSubscribe(registration, same, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcBAD_MARKET, rpcErr.Code)
}

func TestSnapshotBookUsesCanonicalAssets(t *testing.T) {
	request := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"0"},"taker_gets":{"mpt_issuance_id":"0"},"domain":"0"}]}`)
	pays, gets, domain, rpcErr := SnapshotBook(request.Books[0])
	require.Nil(t, rpcErr)
	assert.Equal(t, "XRP", pays.Currency)
	assert.Equal(t, "000000000000000000000000000000000000000000000000", gets.MPTIssuanceID)
	assert.Equal(t, "0000000000000000000000000000000000000000000000000000000000000000", domain)
}

func TestSnapshotBookReadsStringsThroughFirstNUL(t *testing.T) {
	request := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD\u0000suffix","issuer":"`+testIssuer+`\u0000suffix"},"taker_gets":{"mpt_issuance_id":"0\u0000suffix"},"taker":"`+testIssuer+`\u0000suffix","domain":"0\u0000suffix"}]}`)
	pays, gets, domain, rpcErr := SnapshotBook(request.Books[0])
	require.Nil(t, rpcErr)
	require.Equal(t, types.Amount{Currency: "USD", Issuer: testIssuer}, pays)
	require.Equal(t, types.Amount{MPTIssuanceID: "000000000000000000000000000000000000000000000000"}, gets)
	require.Equal(t, strings.Repeat("0", 64), domain)
}

func TestBookAssetNonStringIsMalformed(t *testing.T) {
	usd := `{"currency":"USD","issuer":"` + testIssuer + `"}`
	for _, test := range []struct {
		name, pays, gets string
		code             int
	}{
		{"null pays currency", `{"currency":null}`, usd, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"zero pays currency", `{"currency":0}`, usd, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"negative zero pays currency", `{"currency":-0}`, usd, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"numeric pays currency", `{"currency":123}`, usd, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"bool pays currency", `{"currency":true}`, usd, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"numeric gets currency", usd, `{"currency":123}`, rpcerrors.RpcDST_AMT_MALFORMED},
		{"zero gets mpt", usd, `{"mpt_issuance_id":0}`, rpcerrors.RpcDST_AMT_MALFORMED},
		{"null pays mpt", `{"mpt_issuance_id":null}`, usd, rpcerrors.RpcSRC_CUR_MALFORMED},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := decodeRequest(t, `{"books":[{"taker_pays":`+test.pays+`,"taker_gets":`+test.gets+`}]}`)
			manager := NewManager()
			_, registration := attach(t, manager, test.name, 1)
			rpcErr := manager.HandleSubscribe(registration, request, true)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.code, rpcErr.Code)
			rpcErr = manager.HandleUnsubscribe(registration, request)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.code, rpcErr.Code)
		})
	}
}

func TestBookNumericRealZeroIsMalformed(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		code int
	}{
		{"currency zero", `{"books":[{"taker_pays":{"currency":0.0},"taker_gets":{"currency":"USD","issuer":"` + testIssuer + `"}}]}`, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"negative currency zero", `{"books":[{"taker_pays":{"currency":-0.0},"taker_gets":{"currency":"USD","issuer":"` + testIssuer + `"}}]}`, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"mpt zero", `{"books":[{"taker_pays":{"mpt_issuance_id":0.0},"taker_gets":{"currency":"XRP"}}]}`, rpcerrors.RpcSRC_CUR_MALFORMED},
		{"negative mpt zero", `{"books":[{"taker_pays":{"mpt_issuance_id":-0.0},"taker_gets":{"currency":"XRP"}}]}`, rpcerrors.RpcSRC_CUR_MALFORMED},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager()
			_, registration := attach(t, manager, test.name, 1)
			rpcErr := manager.HandleSubscribe(registration, decodeRequest(t, test.body), true)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.code, rpcErr.Code)
		})
	}
}

func TestBookIssuerHexForms(t *testing.T) {
	issuerID, err := state.DecodeIssuer(testIssuer)
	require.NoError(t, err)
	hexIssuer := strings.ToUpper(hex.EncodeToString(issuerID[:]))

	manager := NewManager()
	_, registration := attach(t, manager, "hex-issuer", 1)
	for _, issuer := range []string{"0", strings.Repeat("0", 40)} {
		request := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"XRP","issuer":"`+issuer+`"},"taker_gets":{"currency":"USD","issuer":"`+testIssuer+`"}}]}`)
		require.Nil(t, manager.HandleSubscribe(registration, request, true))
	}
	request := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+hexIssuer+`"},"taker_gets":{"currency":"XRP"}}]}`)
	require.Nil(t, manager.HandleSubscribe(registration, request, true))
	assert.Equal(t, 2, registration.Snapshot().BookCount())

	noAccount := strings.Repeat("0", 39) + "1"
	malformed := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+noAccount+`"},"taker_gets":{"currency":"XRP"}}]}`)
	rpcErr := manager.HandleSubscribe(registration, malformed, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcSRC_ISR_MALFORMED, rpcErr.Code)
}

func TestOrderBookSpecNormalizesZeroCurrency(t *testing.T) {
	manager := NewManager()
	connection, registration := attach(t, manager, "zero-currency", 1)
	request := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"USD","issuer":"`+testIssuer+`"}}]}`)
	require.Nil(t, manager.HandleSubscribe(registration, request, true))
	manager.BroadcastToOrderBooksVersioned([]byte("matched"), []byte("matched"), []types.OrderBookSpec{{
		TakerPays: types.CurrencySpec{Currency: "0", Issuer: "0"},
		TakerGets: types.CurrencySpec{Currency: "USD", Issuer: testIssuer},
	}})
	select {
	case message := <-connection.Outbound():
		assert.Equal(t, []byte("matched"), message)
	case <-time.After(time.Second):
		t.Fatal("normalized XRP book did not receive publication")
	}
}

func TestCanonicalBookIdentityAndDomainPresence(t *testing.T) {
	manager := NewManager()
	_, registration := attach(t, manager, "canonical", 4)
	iso := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"XRP"}}]}`)
	hex := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"0000000000000000000000005553440000000000","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"0"}}]}`)
	require.Nil(t, manager.HandleSubscribe(registration, iso, true))
	require.Nil(t, manager.HandleSubscribe(registration, hex, true))
	assert.Equal(t, 1, registration.Snapshot().BookCount())
	require.Nil(t, manager.HandleUnsubscribe(registration, hex))
	assert.Zero(t, registration.Snapshot().BookCount())

	absent := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"XRP"}}]}`)
	zero := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"XRP"},"domain":"0"}]}`)
	require.Nil(t, manager.HandleSubscribe(registration, absent, true))
	require.Nil(t, manager.HandleSubscribe(registration, zero, true))
	assert.Equal(t, 2, registration.Snapshot().BookCount())
}

func TestCanonicalRequestCapCountsUniqueEdgesAcrossSplits(t *testing.T) {
	manager := newManager(limits{maxItemsPerRequest: 3, maxItemsPerConnection: 5, maxItemsGlobal: 8})
	_, registration := attach(t, manager, "caps", 1)
	scope := manager.NewRequestScope()
	require.Nil(t, manager.HandleSubscribeScoped(registration, scope, types.SubscriptionRequest{
		Streams: []types.SubscriptionType{types.SubTransactionsProposed, "rt_transactions"},
	}, true))
	book := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"XRP"}}]}`)
	require.Nil(t, manager.HandleSubscribeScoped(registration, scope, book, true))
	equivalent := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"0000000000000000000000005553440000000000","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"0"}}]}`)
	require.Nil(t, manager.HandleSubscribeScoped(registration, scope, equivalent, true))
	require.Nil(t, manager.HandleSubscribeScoped(registration, scope, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true))
	reverse := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"USD","issuer":"`+testIssuer+`"}}]}`)
	rpcErr := manager.HandleSubscribeScoped(registration, scope, reverse, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
	assert.Equal(t, 3, registration.Snapshot().ItemCount())
}

func TestBothBookExpansionIsAtomicAtCapacityBoundaries(t *testing.T) {
	both := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"XRP"},"both":true}]}`)
	t.Run("request", func(t *testing.T) {
		manager := newManager(limits{maxItemsPerRequest: 1, maxItemsPerConnection: 2, maxItemsGlobal: 2})
		_, registration := attach(t, manager, "request", 1)
		rpcErr := manager.HandleSubscribe(registration, both, true)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
		assert.Zero(t, registration.Snapshot().BookCount())
		assert.Zero(t, manager.items)
		assert.Empty(t, manager.bookIndex)
		assert.Equal(t, uint64(1), manager.requestLimitRejections)
		require.NoError(t, manager.checkInvariants())
	})
	t.Run("unsubscribe request", func(t *testing.T) {
		manager := newManager(limits{maxItemsPerRequest: 1, maxItemsPerConnection: 2, maxItemsGlobal: 2})
		_, registration := attach(t, manager, "unsubscribe-request", 1)
		forwardBook := both.Books[0]
		forwardBook.Both = false
		forwardBook.BothSides = false
		forward := types.SubscriptionRequest{Books: []types.BookRequest{forwardBook}}
		require.Nil(t, manager.HandleSubscribe(registration, forward, true))
		reverse := forward.Books[0]
		reverse.TakerPays, reverse.TakerGets = reverse.TakerGets, reverse.TakerPays
		require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{Books: []types.BookRequest{reverse}}, true))
		rpcErr := manager.HandleUnsubscribe(registration, both)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
		assert.Equal(t, 2, registration.Snapshot().BookCount())
		assert.Equal(t, 2, manager.items)
		assert.Len(t, manager.bookIndex, 2)
		require.NoError(t, manager.checkInvariants())
	})
	t.Run("connection", func(t *testing.T) {
		manager := newManager(limits{maxItemsPerRequest: 3, maxItemsPerConnection: 2, maxItemsGlobal: 4})
		_, registration := attach(t, manager, "connection", 1)
		require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true))
		require.Nil(t, manager.HandleSubscribe(registration, both, true))
		assert.Equal(t, 2, registration.Snapshot().BookCount())
		assert.Equal(t, 3, manager.items)
		assert.Len(t, manager.bookIndex, 2)
		assert.Zero(t, manager.connectionLimitRejections)
		require.NoError(t, manager.checkInvariants())
	})
	t.Run("global", func(t *testing.T) {
		manager := newManager(limits{maxItemsPerRequest: 2, maxItemsPerConnection: 2, maxItemsGlobal: 2})
		_, existing := attach(t, manager, "existing", 1)
		require.Nil(t, manager.HandleSubscribe(existing, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true))
		_, registration := attach(t, manager, "global", 1)
		rpcErr := manager.HandleSubscribe(registration, both, true)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
		assert.Zero(t, registration.Snapshot().BookCount())
		assert.Equal(t, 1, manager.items)
		assert.Empty(t, manager.bookIndex)
		assert.Equal(t, uint64(1), manager.globalLimitRejections)
		require.NoError(t, manager.checkInvariants())
	})
}

func TestStreamsDoNotConsumeConnectionSubscriptionCap(t *testing.T) {
	manager := newManager(limits{maxItemsPerRequest: 8, maxItemsPerConnection: 1, maxItemsGlobal: 8})
	_, registration := attach(t, manager, "stream-cap", 1)
	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{
		Streams: []types.SubscriptionType{types.SubLedger},
	}, true))
	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{
		Accounts: []string{testIssuer},
	}, true))
	assert.True(t, registration.Snapshot().Has(types.SubLedger))
	assert.Equal(t, []string{testIssuer}, registration.Snapshot().Accounts(types.SubAccounts))
	assert.Equal(t, 2, manager.items)

	rpcErr := manager.HandleSubscribe(registration, types.SubscriptionRequest{
		AccountsProposed: []string{testAccountB},
	}, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Too many subscriptions for this connection.", rpcErr.Message)
	assert.Equal(t, uint64(1), manager.connectionLimitRejections)
	require.NoError(t, manager.checkInvariants())

	t.Run("zero cap still permits streams", func(t *testing.T) {
		manager := newManager(limits{maxItemsPerRequest: 8, maxItemsPerConnection: 0, maxItemsGlobal: 8})
		_, registration := attach(t, manager, "stream-zero-cap", 1)
		require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{
			Streams: []types.SubscriptionType{types.SubLedger},
		}, true))
		assert.True(t, registration.Snapshot().Has(types.SubLedger))
		rpcErr := manager.HandleSubscribe(registration, types.SubscriptionRequest{
			Accounts: []string{testIssuer},
		}, true)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		require.NoError(t, manager.checkInvariants())
	})
}

func TestAccountSubscriptionPairReservesAtomically(t *testing.T) {
	manager := newManager(limits{maxItemsPerRequest: 8, maxItemsPerConnection: 1, maxItemsGlobal: 8})
	_, registration := attach(t, manager, "account-pair", 1)
	rpcErr := manager.HandleSubscribe(registration, types.SubscriptionRequest{
		AccountsProposed: []string{testIssuer},
		Accounts:         []string{testAccountB},
	}, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
	assert.Equal(t, "Too many subscriptions for this connection.", rpcErr.Message)
	assert.Empty(t, registration.Snapshot().Accounts(types.SubAccountsProposed))
	assert.Empty(t, registration.Snapshot().Accounts(types.SubAccounts))
	assert.Zero(t, manager.items)
	assert.Equal(t, uint64(1), manager.connectionLimitRejections)
	require.NoError(t, manager.checkInvariants())
}

func TestRawElementCapCountsDuplicatesAcrossScopedCalls(t *testing.T) {
	manager := newManager(limits{maxItemsPerRequest: 3, maxItemsPerConnection: 8, maxItemsGlobal: 16})
	_, registration := attach(t, manager, "raw", 1)
	scope := manager.NewRequestScope()
	for range 3 {
		require.Nil(t, manager.HandleSubscribeScoped(registration, scope, types.SubscriptionRequest{
			Streams: []types.SubscriptionType{types.SubLedger},
		}, true))
	}
	rpcErr := manager.HandleSubscribeScoped(registration, scope, types.SubscriptionRequest{
		Streams: []types.SubscriptionType{types.SubLedger},
	}, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
	assert.True(t, registration.Snapshot().Has(types.SubLedger))

	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubServer}}, true))
	scope = manager.NewRequestScope()
	for range 3 {
		require.Nil(t, manager.HandleUnsubscribeScoped(registration, scope, types.SubscriptionRequest{
			Streams: []types.SubscriptionType{types.SubLedger},
		}))
	}
	rpcErr = manager.HandleUnsubscribeScoped(registration, scope, types.SubscriptionRequest{
		Streams: []types.SubscriptionType{types.SubLedger},
	})
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
	assert.False(t, registration.Snapshot().Has(types.SubLedger))
	assert.True(t, registration.Snapshot().Has(types.SubServer))
}

func TestRequestScopeListChargeRunsBeforeMalformedMembers(t *testing.T) {
	manager := NewManager()
	_, registration := attach(t, manager, "list-charge", 1)
	scope := manager.NewRequestScope()
	var counts []int
	scope.SetListCharge(func(entries int) { counts = append(counts, entries) })

	rpcErr := manager.HandleSubscribeScoped(registration, scope, decodeRequest(t, `{"accounts":["`+testIssuer+`"],"mpt_issuances":["invalid"]}`), true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, []int{1, 1}, counts)
	assert.Equal(t, []string{testIssuer}, registration.Snapshot().Accounts(types.SubAccounts))

	counts = nil
	bookScope := manager.NewRequestScope()
	bookScope.SetListCharge(func(entries int) { counts = append(counts, entries) })
	rpcErr = manager.HandleSubscribeScoped(registration, bookScope, decodeRequest(t, `{"accounts":["`+testIssuer+`"],"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"XRP"}}]}`), true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, []int{1}, counts)
}

func TestRawElementCapRetainsEarlierFieldMutations(t *testing.T) {
	manager := newManager(limits{maxItemsPerRequest: 3, maxItemsPerConnection: 8, maxItemsGlobal: 16})
	_, registration := attach(t, manager, "raw-fields", 1)
	request := types.SubscriptionRequest{
		Streams:  []types.SubscriptionType{types.SubLedger},
		Accounts: []string{testIssuer, testIssuer, testIssuer},
	}
	rpcErr := manager.HandleSubscribe(registration, request, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
	assert.True(t, registration.Snapshot().Has(types.SubLedger))
	assert.Empty(t, registration.Snapshot().Accounts(types.SubAccounts))

	book := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"XRP"}}]}`)
	require.Nil(t, manager.HandleSubscribe(registration, book, true))
	scope := manager.NewRequestScope()
	require.Nil(t, manager.HandleUnsubscribeScoped(registration, scope, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}))
	for range 2 {
		require.Nil(t, manager.HandleUnsubscribeScoped(registration, scope, book))
	}
	rpcErr = manager.HandleUnsubscribeScoped(registration, scope, book)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
	assert.False(t, registration.Snapshot().Has(types.SubLedger))
	assert.Zero(t, registration.Snapshot().BookCount())
}

func TestRawWireElementCapStopsStreamsButAllowsDuplicateBooks(t *testing.T) {
	manager := newManager(limits{maxItemsPerRequest: 3, maxItemsPerConnection: 8, maxItemsGlobal: 16})
	_, registration := attach(t, manager, "raw-wire", 1)
	rpcErr := manager.HandleSubscribe(registration, decodeRequest(t, `{"streams":["ledger","ledger","ledger","ledger"]}`), true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
	assert.True(t, registration.Snapshot().Has(types.SubLedger))

	bookBody := `{"taker_pays":{"currency":"USD","issuer":"` + testIssuer + `"},"taker_gets":{"currency":"XRP"}}`
	rpcErr = manager.HandleSubscribe(registration, decodeRequest(t, `{"books":[`+bookBody+`,`+bookBody+`,`+bookBody+`,`+bookBody+`]}`), true)
	require.Nil(t, rpcErr)
	assert.Equal(t, 1, registration.Snapshot().BookCount())

	rpcErr = manager.HandleUnsubscribe(registration, decodeRequest(t, `{"books":[`+bookBody+`,`+bookBody+`,`+bookBody+`,`+bookBody+`]}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcTOO_BUSY, rpcErr.Code)
	assert.Zero(t, registration.Snapshot().BookCount())
	require.NoError(t, manager.checkInvariants())
}

func TestSubscribeBookAdmissionBoundaries(t *testing.T) {
	const bookBody = `{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"USD","issuer":"` + testIssuer + `"},"snapshot":true}`
	for _, wire := range []bool{false, true} {
		t.Run(map[bool]string{false: "typed", true: "wire"}[wire], func(t *testing.T) {
			manager := NewManagerWithLimit(1)
			_, registration := attach(t, manager, "book-boundary-"+map[bool]string{false: "typed", true: "wire"}[wire], 1)
			requestFor := func(count int) types.SubscriptionRequest {
				if !wire {
					var book types.BookRequest
					require.NoError(t, json.Unmarshal([]byte(bookBody), &book))
					books := make([]types.BookRequest, count)
					for i := range books {
						books[i] = book
					}
					return types.SubscriptionRequest{Books: books}
				}
				body := `{"books":[` + strings.Repeat(bookBody+",", count-1) + bookBody + `]}`
				var request types.SubscriptionRequest
				require.NoError(t, json.Unmarshal([]byte(body), &request))
				return request
			}

			rpcErr := manager.HandleSubscribeBooksScoped(registration, manager.NewRequestScope(), requestFor(100))
			require.Nil(t, rpcErr)

			rpcErr = manager.HandleSubscribeBooksScoped(registration, manager.NewRequestScope(), requestFor(101))
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "Too many book snapshots in one request.", rpcErr.Message)

			rpcErr = manager.HandleSubscribeBooksScoped(registration, manager.NewRequestScope(), requestFor(102))
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
			assert.Equal(t, "Too many book entries in one request.", rpcErr.Message)
			assert.Equal(t, 1, registration.Snapshot().BookCount())
		})
	}
}

func TestSubscribeBooksValidateBeforeMutation(t *testing.T) {
	for _, wire := range []bool{false, true} {
		t.Run(map[bool]string{false: "typed", true: "wire"}[wire], func(t *testing.T) {
			manager := NewManager()
			_, registration := attach(t, manager, "book-atomic-"+map[bool]string{false: "typed", true: "wire"}[wire], 1)
			var request types.SubscriptionRequest
			if wire {
				body := `{"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"USD","issuer":"` + testIssuer + `"},"snapshot":true},{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"XRP"}}]}`
				require.NoError(t, json.Unmarshal([]byte(body), &request))
			} else {
				request = types.SubscriptionRequest{Books: []types.BookRequest{
					{TakerPays: json.RawMessage(`{"currency":"XRP"}`), TakerGets: json.RawMessage(`{"currency":"USD","issuer":"` + testIssuer + `"}`), Snapshot: true},
					{TakerPays: json.RawMessage(`{"currency":"XRP"}`), TakerGets: json.RawMessage(`{"currency":"XRP"}`)},
				}}
			}

			rpcErr := manager.HandleSubscribe(registration, request, true)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcBAD_MARKET, rpcErr.Code)
			assert.Zero(t, registration.Snapshot().BookCount())
		})
	}
}

func TestRegistrationGenerationAndDetachFence(t *testing.T) {
	manager := NewManager()
	oldConnection := NewConnection("same", make(chan []byte, 1))
	old, ok := manager.Attach(oldConnection)
	require.True(t, ok)
	_, duplicate := manager.Attach(NewConnection("same", make(chan []byte, 1)))
	assert.False(t, duplicate)
	require.True(t, manager.Detach(old))

	newConnection := NewConnection("same", make(chan []byte, 1))
	replacement, ok := manager.Attach(newConnection)
	require.True(t, ok)
	t.Cleanup(func() { manager.Detach(replacement) })
	assert.False(t, manager.Detach(old))
	rpcErr := manager.HandleSubscribe(old, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	require.Nil(t, manager.HandleSubscribe(replacement, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true))
	assert.True(t, replacement.Snapshot().Has(types.SubLedger))
}

func TestDetachFencesCollectedDelivery(t *testing.T) {
	manager := NewManager()
	connection, registration := attach(t, manager, "fence", 2)
	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true))
	encodeEntered := make(chan struct{})
	releaseEncode := make(chan struct{})
	connection.SetEncodeOutbound(func(data []byte) []byte {
		close(encodeEntered)
		<-releaseEncode
		return data
	})
	broadcastDone := make(chan struct{})
	go func() {
		manager.BroadcastToStream(types.SubLedger, []byte("before"))
		close(broadcastDone)
	}()
	<-encodeEntered
	detachDone := make(chan bool, 1)
	go func() { detachDone <- manager.Detach(registration) }()
	tombstoned := make(chan struct{})
	go func() {
		for {
			manager.mu.RLock()
			detaching := registration.record.detaching
			manager.mu.RUnlock()
			if detaching {
				close(tombstoned)
				return
			}
			runtime.Gosched()
		}
	}()
	<-tombstoned
	_, duplicate := manager.Attach(NewConnection("fence", make(chan []byte, 1)))
	assert.False(t, duplicate)
	close(releaseEncode)
	<-broadcastDone
	require.True(t, <-detachDone)
	manager.BroadcastToStream(types.SubLedger, []byte("after"))
	assert.Equal(t, []byte("before"), <-connection.Outbound())
	select {
	case message := <-connection.Outbound():
		t.Fatalf("enqueue after detach: %q", message)
	default:
	}
	replacement, attached := manager.Attach(NewConnection("fence", make(chan []byte, 1)))
	require.True(t, attached)
	t.Cleanup(func() { manager.Detach(replacement) })
}

func TestConcurrentIndexLifecycleMaintainsInvariants(t *testing.T) {
	manager := NewManager()
	const connections = 24
	registrations := make([]*Registration, 0, connections)
	for i := range connections {
		connection := NewConnection("race-"+strconv.Itoa(i), make(chan []byte, 4))
		registration, attached := manager.Attach(connection)
		require.True(t, attached)
		registrations = append(registrations, registration)
	}
	bookRequest := decodeRequest(t, `{"books":[{"taker_pays":{"currency":"USD","issuer":"`+testIssuer+`"},"taker_gets":{"currency":"XRP"},"both":true}]}`)
	accountRequest := types.SubscriptionRequest{Accounts: []string{testIssuer}, Streams: []types.SubscriptionType{types.SubLedger}}
	start := make(chan struct{})
	var workers sync.WaitGroup
	for _, registration := range registrations {
		workers.Add(1)
		go func(registration *Registration) {
			defer workers.Done()
			<-start
			for range 40 {
				require.Nil(t, manager.HandleSubscribe(registration, accountRequest, true))
				require.Nil(t, manager.HandleSubscribe(registration, bookRequest, true))
				require.Nil(t, manager.HandleUnsubscribe(registration, bookRequest))
				require.Nil(t, manager.HandleUnsubscribe(registration, accountRequest))
			}
			require.True(t, manager.Detach(registration))
		}(registration)
	}
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for range 200 {
				manager.BroadcastToStream(types.SubLedger, []byte("ledger"))
				manager.BroadcastToAccountsVersioned([]byte("v1"), []byte("v2"), []string{testIssuer})
				manager.BroadcastToOrderBooksVersioned([]byte("v1"), []byte("v2"), []types.OrderBookSpec{{
					TakerPays: types.CurrencySpec{Currency: "USD", Issuer: testIssuer},
					TakerGets: types.CurrencySpec{Currency: "XRP"},
				}})
			}
		}()
	}
	close(start)
	workers.Wait()
	require.NoError(t, manager.checkInvariants())
	assert.Zero(t, manager.Metrics().Connections)
	assert.Zero(t, manager.items)
}

func TestIndexedFanoutUnionsTargetsExactlyOnce(t *testing.T) {
	manager := NewManager()
	connection, registration := attach(t, manager, "union", 4)
	account := testIssuer
	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{
		Accounts:         []string{account, account},
		AccountsProposed: []string{account},
	}, true))
	manager.BroadcastToAcceptedAccountsVersioned([]byte("v1"), []byte("v2"), []string{account, account})
	assert.Equal(t, []byte("v1"), <-connection.Outbound())
	select {
	case duplicate := <-connection.Outbound():
		t.Fatalf("duplicate delivery: %q", duplicate)
	default:
	}
}

func TestTransactionPayloadsFollowMatchingSubscribers(t *testing.T) {
	manager := NewManager()
	v2, reg := attach(t, manager, "v2", 4)
	require.Nil(t, manager.HandleSubscribe(reg, types.SubscriptionRequest{
		Streams:    []types.SubscriptionType{types.SubLedger},
		Accounts:   []string{testIssuer},
		ApiVersion: types.ApiVersion2,
	}, true))
	var prepared []int
	encode := func(version int) ([]byte, error) {
		prepared = append(prepared, version)
		return []byte{byte(version)}, nil
	}
	require.NoError(t, manager.BroadcastAcceptedTransaction(encode, []string{testAccountB}, nil, nil))
	require.NoError(t, manager.BroadcastProposedTransaction(encode, []string{testIssuer}))
	require.Empty(t, prepared)
	require.Empty(t, v2.Outbound())

	require.Nil(t, manager.HandleSubscribe(reg, types.SubscriptionRequest{
		Streams:    []types.SubscriptionType{types.SubTransactions},
		ApiVersion: types.ApiVersion2,
	}, true))
	require.NoError(t, manager.BroadcastAcceptedTransaction(encode, []string{testIssuer}, nil, nil))
	require.Equal(t, []int{types.ApiVersion2}, prepared)
	require.Len(t, v2.Outbound(), 2)

	v1, reg1 := attach(t, manager, "v1", 1)
	require.Nil(t, manager.HandleSubscribe(reg1, types.SubscriptionRequest{
		Streams:    []types.SubscriptionType{types.SubTransactionsProposed},
		ApiVersion: types.ApiVersion1,
	}, true))
	fail := errors.New("failed to encode v1")
	err := manager.BroadcastAcceptedTransaction(func(version int) ([]byte, error) {
		if version == types.ApiVersion1 {
			return nil, fail
		}
		return encode(version)
	}, nil, nil, nil)
	require.ErrorIs(t, err, fail)
	require.Empty(t, v1.Outbound())
	require.Len(t, v2.Outbound(), 2)
}

func TestTransactionDetachDuringEncoding(t *testing.T) {
	manager := NewManager()
	conn, reg := attach(t, manager, "detached", 1)
	require.Nil(t, manager.HandleSubscribe(reg, types.SubscriptionRequest{
		Streams: []types.SubscriptionType{types.SubTransactionsProposed},
	}, true))
	err := manager.BroadcastProposedTransaction(func(int) ([]byte, error) {
		require.True(t, manager.Detach(reg))
		return []byte("proposed"), nil
	}, nil)
	require.NoError(t, err)
	require.Empty(t, conn.Outbound())
}

func TestTransactionRefreshesSubscriptionsAfterEncoding(t *testing.T) {
	books := []types.OrderBookSpec{{
		TakerPays: types.CurrencySpec{Currency: "XRP"},
		TakerGets: types.CurrencySpec{Currency: "USD", Issuer: testIssuer},
	}}
	for name, body := range map[string]string{
		"stream":   `{"streams":["transactions"]}`,
		"proposed": `{"streams":["transactions_proposed"]}`,
		"account":  `{"accounts":["` + testIssuer + `"]}`,
		"issuance": `{"mpt_issuances":["` + testMPTA + `"]}`,
		"book":     `{"books":[{"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"USD","issuer":"` + testIssuer + `"}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewManager()
			old, oldReg := attach(t, manager, "old", 1)
			current, newReg := attach(t, manager, "current", 1)
			request := decodeRequest(t, body)
			request.ApiVersion = types.ApiVersion1
			require.Nil(t, manager.HandleSubscribe(oldReg, request, true))
			var prepared []int
			err := manager.BroadcastAcceptedTransaction(func(version int) ([]byte, error) {
				prepared = append(prepared, version)
				if version == types.ApiVersion1 {
					require.Nil(t, manager.HandleUnsubscribe(oldReg, request))
					request.ApiVersion = types.ApiVersion2
					require.Nil(t, manager.HandleSubscribe(newReg, request, true))
				}
				return []byte{byte(version)}, nil
			}, []string{testIssuer}, func() []string { return []string{testMPTA} }, books)
			require.NoError(t, err)
			require.Equal(t, []int{types.ApiVersion1, types.ApiVersion2}, prepared)
			require.Empty(t, old.Outbound())
			require.Len(t, current.Outbound(), 1)
			require.Equal(t, []byte{types.ApiVersion2}, <-current.Outbound())
		})
	}
}

func TestDeliverTransactionRechecksVersionAfterPreparation(t *testing.T) {
	manager := NewManager()
	connection, registration := attach(t, manager, "version-race", 2)
	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{
		Streams:    []types.SubscriptionType{types.SubTransactionsProposed},
		ApiVersion: types.ApiVersion1,
	}, true))
	var prepared []int
	err := manager.BroadcastProposedTransaction(func(apiVersion int) ([]byte, error) {
		prepared = append(prepared, apiVersion)
		if apiVersion == types.ApiVersion1 {
			connection.SetAPIVersion(types.ApiVersion2)
			return []byte("v1"), nil
		}
		return []byte("v2"), nil
	}, nil)

	require.NoError(t, err)
	assert.Equal(t, []int{types.ApiVersion1, types.ApiVersion2}, prepared)
	require.Len(t, connection.Outbound(), 1)
	assert.Equal(t, []byte("v2"), <-connection.Outbound())
}

func TestTransactionRefreshesAfterVersionChangeDuringEncoding(t *testing.T) {
	manager := NewManager()
	conn, reg := attach(t, manager, "changing", 1)
	request := types.SubscriptionRequest{
		Streams:    []types.SubscriptionType{types.SubTransactionsProposed},
		ApiVersion: types.ApiVersion1,
	}
	require.Nil(t, manager.HandleSubscribe(reg, request, true))
	err := manager.BroadcastProposedTransaction(func(version int) ([]byte, error) {
		if version == types.ApiVersion1 {
			conn.SetAPIVersion(types.ApiVersion2)
		} else {
			require.Nil(t, manager.HandleUnsubscribe(reg, request))
		}
		return []byte{byte(version)}, nil
	}, nil)
	require.NoError(t, err)
	require.False(t, reg.Snapshot().Has(types.SubTransactionsProposed))
	require.Empty(t, conn.Outbound())
}

func TestConcurrentSaturationDisconnectsExactlyOnce(t *testing.T) {
	connection := NewConnection("slow", make(chan []byte, 1))
	require.True(t, connection.TrySend([]byte("full")))
	var callbacks atomic.Int32
	connection.SetDisconnect(func() { callbacks.Add(1) })
	var workers sync.WaitGroup
	for range 64 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			connection.TrySend([]byte("drop"))
		}()
	}
	workers.Wait()
	stats := connection.Stats()
	assert.True(t, stats.Terminal)
	assert.Equal(t, uint64(1), stats.Disconnects)
	assert.Equal(t, int32(1), callbacks.Load())
}

func TestManagerMetricsAggregateDeliveryOutcomes(t *testing.T) {
	manager := NewManager()
	_, registration := attach(t, manager, "metrics", 1)
	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true))
	manager.BroadcastToStream(types.SubLedger, []byte("queued"))
	for range MaxConsecutiveDrops {
		manager.BroadcastToStream(types.SubLedger, []byte("dropped"))
	}
	metrics := manager.Metrics()
	assert.Equal(t, uint64(1), metrics.Connections)
	assert.Equal(t, uint64(1), metrics.Items)
	assert.Equal(t, uint64(1), metrics.DeliveriesQueued)
	assert.Equal(t, uint64(MaxConsecutiveDrops), metrics.DeliveriesDropped)
	assert.Equal(t, uint64(1), metrics.DeliveryDisconnects)
}

func BenchmarkIndexedStreamFanoutUnrelatedState(b *testing.B) {
	for _, unrelated := range []int{0, 10_000} {
		b.Run(strconv.Itoa(unrelated), func(b *testing.B) {
			manager := NewManager()
			_, target := attach(b, manager, "target", 1)
			require.Nil(b, manager.HandleSubscribe(target, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubLedger}}, true))
			for i := range unrelated {
				connection := NewConnection("other-"+strconv.Itoa(i), make(chan []byte, 1))
				registration, ok := manager.Attach(connection)
				require.True(b, ok)
				require.Nil(b, manager.HandleSubscribe(registration, types.SubscriptionRequest{Streams: []types.SubscriptionType{types.SubServer}}, true))
			}
			b.ResetTimer()
			for range b.N {
				manager.collectStreamTargets(types.SubLedger)
			}
		})
	}
}

func BenchmarkIndexedAccountFanoutUnrelatedState(b *testing.B) {
	for _, unrelated := range []int{0, 10_000} {
		b.Run(strconv.Itoa(unrelated), func(b *testing.B) {
			manager := NewManager()
			_, target := attach(b, manager, "target", 1)
			require.Nil(b, manager.HandleSubscribe(target, types.SubscriptionRequest{Accounts: []string{testIssuer}}, true))
			for i := range unrelated {
				connection := NewConnection("other-"+strconv.Itoa(i), make(chan []byte, 1))
				registration, ok := manager.Attach(connection)
				require.True(b, ok)
				require.Nil(b, manager.HandleSubscribe(registration, types.SubscriptionRequest{Accounts: []string{testAccountB}}, true))
			}
			b.ResetTimer()
			for range b.N {
				manager.collectAccountTargets(types.SubAccounts, []string{testIssuer})
			}
		})
	}
}

func BenchmarkIndexedBookFanoutUnrelatedState(b *testing.B) {
	targetBook := types.OrderBookSpec{
		TakerPays: types.CurrencySpec{Currency: "USD", Issuer: testIssuer},
		TakerGets: types.CurrencySpec{Currency: "XRP"},
	}
	for _, unrelated := range []int{0, 10_000} {
		b.Run(strconv.Itoa(unrelated), func(b *testing.B) {
			manager := NewManager()
			_, target := attach(b, manager, "target", 1)
			require.Nil(b, manager.HandleSubscribe(target, types.SubscriptionRequest{Books: []types.BookRequest{{
				TakerPays: json.RawMessage(`{"currency":"USD","issuer":"` + testIssuer + `"}`),
				TakerGets: json.RawMessage(`{"currency":"XRP"}`),
			}}}, true))
			for i := range unrelated {
				connection := NewConnection("other-"+strconv.Itoa(i), make(chan []byte, 1))
				registration, ok := manager.Attach(connection)
				require.True(b, ok)
				require.Nil(b, manager.HandleSubscribe(registration, types.SubscriptionRequest{Books: []types.BookRequest{{
					TakerPays: json.RawMessage(`{"currency":"EUR","issuer":"` + testIssuer + `"}`),
					TakerGets: json.RawMessage(`{"currency":"XRP"}`),
				}}}, true))
			}
			b.ResetTimer()
			for range b.N {
				manager.collectOrderBookTargets([]types.OrderBookSpec{targetBook})
			}
		})
	}
}

func (sm *Manager) checkInvariants() error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	total := 0
	for id, record := range sm.connections {
		if record == nil || record.conn == nil || record.conn.ID() != id {
			return fmt.Errorf("invalid connection record for %q", id)
		}
		if record.detaching {
			return fmt.Errorf("detaching connection remains registered: %q", id)
		}
		items := len(record.streams) + len(record.books) + len(record.history)
		for _, accounts := range record.accounts {
			items += len(accounts)
		}
		if items != record.items {
			return fmt.Errorf("connection %q items=%d, indexed=%d", id, record.items, items)
		}
		total += items
		for stream := range record.streams {
			if _, ok := sm.streamIndex[stream][record]; !ok {
				return fmt.Errorf("connection %q missing stream reverse edge %q", id, stream)
			}
		}
		for stream, accounts := range record.accounts {
			for account := range accounts {
				if _, ok := sm.accountIndex[stream][account][record]; !ok {
					return fmt.Errorf("connection %q missing account reverse edge %q/%q", id, stream, account)
				}
			}
		}
		for value := range record.books {
			if _, ok := sm.bookIndex[value][record]; !ok {
				return fmt.Errorf("connection %q missing book reverse edge", id)
			}
		}
	}
	if total != sm.items {
		return fmt.Errorf("manager items=%d, indexed=%d", sm.items, total)
	}
	for stream, listeners := range sm.streamIndex {
		if len(listeners) == 0 {
			return fmt.Errorf("empty stream index %q", stream)
		}
		for record := range listeners {
			if current := sm.connections[record.conn.ID()]; current != record {
				return fmt.Errorf("stream index %q contains unregistered record", stream)
			}
			if _, ok := record.streams[stream]; !ok {
				return fmt.Errorf("stream index %q missing connection edge", stream)
			}
		}
	}
	for stream, accounts := range sm.accountIndex {
		if len(accounts) == 0 {
			return fmt.Errorf("empty account stream index %q", stream)
		}
		for account, listeners := range accounts {
			if len(listeners) == 0 {
				return fmt.Errorf("empty account index %q/%q", stream, account)
			}
			for record := range listeners {
				if current := sm.connections[record.conn.ID()]; current != record {
					return fmt.Errorf("account index %q/%q contains unregistered record", stream, account)
				}
				if _, ok := record.accounts[stream][account]; !ok {
					return fmt.Errorf("account index %q/%q missing connection edge", stream, account)
				}
			}
		}
	}
	for value, listeners := range sm.bookIndex {
		if len(listeners) == 0 {
			return errors.New("empty book index")
		}
		for record := range listeners {
			if current := sm.connections[record.conn.ID()]; current != record {
				return errors.New("book index contains unregistered record")
			}
			if _, ok := record.books[value]; !ok {
				return errors.New("book index missing connection edge")
			}
		}
	}
	return nil
}
