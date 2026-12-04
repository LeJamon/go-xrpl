package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bookOffersMock wraps mockLedgerService to provide custom GetBookOffers behavior
type bookOffersMock struct {
	*mockLedgerService
	getBookOffersFn   func(takerGets, takerPays types.Amount, taker, domain, ledgerIndex string, limit uint32, marker string, withProofs bool) (*types.BookOffersResult, error)
	getLedgerByHashFn func(hash [32]byte) (types.LedgerReader, error)
}

func (m *bookOffersMock) GetBookOffers(_ context.Context, takerGets, takerPays types.Amount, taker, domain, ledgerIndex string, limit uint32, marker string, withProofs bool) (*types.BookOffersResult, error) {
	if m.getBookOffersFn != nil {
		return m.getBookOffersFn(takerGets, takerPays, taker, domain, ledgerIndex, limit, marker, withProofs)
	}
	return nil, errors.New("not implemented")
}

func (m *bookOffersMock) GetLedgerByHash(hash [32]byte) (types.LedgerReader, error) {
	if m.getLedgerByHashFn != nil {
		return m.getLedgerByHashFn(hash)
	}
	return nil, errors.New("ledger not found")
}

func newBookOffersMock() *bookOffersMock {
	return &bookOffersMock{
		mockLedgerService: newMockLedgerService(),
	}
}

// newBookOffersTestServices builds a *types.ServiceContainer wrapping the mock.
func newBookOffersTestServices(mock *bookOffersMock) *types.ServiceGraph {
	return types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})
}

// TestBookOffersErrorValidation tests error handling for invalid inputs
// Based on rippled Book_test.cpp testBookOfferErrors()
func TestBookOffersErrorValidation(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name          string
		params        any
		expectedError string
		expectedCode  int
	}{
		// The order of cases mirrors rippled Book_test.cpp testBookOfferErrors
		// (BookOffersRPC Errors testcase), and the order in which fields are
		// validated matches BookOffers.cpp:51-199 exactly so clients can rely
		// on the same precedence rippled emits.

		{
			// Book_test.cpp:1338-1346 — taker_pays missing fires first.
			name:          "Missing taker_pays - empty params",
			params:        map[string]any{},
			expectedError: "Missing field 'taker_pays'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name:          "Missing taker_pays - nil params",
			params:        nil,
			expectedError: "Missing field 'taker_pays'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1348-1357 — taker_gets missing fires once pays present.
			name: "Missing taker_gets when taker_pays present",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
			},
			expectedError: "Missing field 'taker_gets'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Pays-missing fires before gets-missing per rippled order.
			name: "Missing taker_pays when only taker_gets present",
			params: map[string]any{
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			},
			expectedError: "Missing field 'taker_pays'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// M2: rippled BookOffers.cpp:45-49 calls RPC::lookupLedger BEFORE
			// per-field validation. A bogus numeric ledger_index combined
			// with missing taker_pays must surface lgrNotFound, not
			// invalidParams (Book_test.cpp:1329-1336).
			name: "Bogus numeric ledger_index pre-empts missing-field errors",
			params: map[string]any{
				"ledger_index": "99999999",
			},
			expectedError: "ledgerNotFound",
			expectedCode:  rpcerrors.RpcLGR_NOT_FOUND,
		},
		{
			// Book_test.cpp:1359-1370 — taker_pays string → not object.
			name: "taker_pays not object - integer",
			params: map[string]any{
				"taker_pays": 12345,
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			},
			expectedError: "Invalid field 'taker_pays', not object.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "taker_pays not object - boolean",
			params: map[string]any{
				"taker_pays": true,
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			},
			expectedError: "Invalid field 'taker_pays', not object.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "taker_pays not object - array",
			params: map[string]any{
				"taker_pays": []string{"XRP"},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			},
			expectedError: "Invalid field 'taker_pays', not object.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1372-1383 — taker_gets string → not object.
			name: "taker_gets not object - integer",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": 12345,
			},
			expectedError: "Invalid field 'taker_gets', not object.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			name: "taker_gets not object - boolean",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": true,
			},
			expectedError: "Invalid field 'taker_gets', not object.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1385-1395 — empty pays object → missing currency.
			name: "Missing taker_pays.currency",
			params: map[string]any{
				"taker_pays": map[string]any{},
				"taker_gets": map[string]any{"currency": "XRP"},
			},
			expectedError: "Missing field 'taker_pays.currency'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1398-1409 — pays currency non-string.
			name: "taker_pays.currency not string",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": 1},
				"taker_gets": map[string]any{},
			},
			expectedError: "Invalid field 'taker_pays.currency', not string.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1411-1422 — pays currency ok but gets currency missing.
			name: "Missing taker_gets.currency",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{},
			},
			expectedError: "Missing field 'taker_gets.currency'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1424-1435 — gets currency non-string.
			name: "taker_gets.currency not string",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{"currency": 1},
			},
			expectedError: "Invalid field 'taker_gets.currency', not string.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1437-1447 — bad pay currency.
			name: "Bad taker_pays.currency returns srcCurMalformed",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "NOT_VALID"},
				"taker_gets": map[string]any{"currency": "XRP"},
			},
			expectedError: "Invalid field 'taker_pays.currency', bad currency.",
			expectedCode:  rpcerrors.RpcSRC_CUR_MALFORMED,
		},
		{
			// Book_test.cpp:1450-1461 — bad get currency returns
			// rpcDST_AMT_MALFORMED (not src*).
			name: "Bad taker_gets.currency returns dstAmtMalformed",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{"currency": "NOT_VALID"},
			},
			expectedError: "Invalid field 'taker_gets.currency', bad currency.",
			expectedCode:  rpcerrors.RpcDST_AMT_MALFORMED,
		},
		{
			// 3-char code with a character outside rippled's isoCharSet
			// (UintTypes.cpp:39-43) must be rejected.
			name: "taker_pays.currency 3-char with non-isoCharSet rune",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "a/b"},
				"taker_gets": map[string]any{"currency": "XRP"},
			},
			expectedError: "Invalid field 'taker_pays.currency', bad currency.",
			expectedCode:  rpcerrors.RpcSRC_CUR_MALFORMED,
		},
		{
			name: "taker_gets.currency 3-char with non-isoCharSet rune",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{"currency": "a/b"},
			},
			expectedError: "Invalid field 'taker_gets.currency', bad currency.",
			expectedCode:  rpcerrors.RpcDST_AMT_MALFORMED,
		},
		{
			// Book_test.cpp:1463-1475 — gets.issuer non-string.
			name: "taker_gets.issuer not string",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{"currency": "USD", "issuer": 1},
			},
			expectedError: "Invalid field 'taker_gets.issuer', not string.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1477-1489 — pays.issuer non-string.
			name: "taker_pays.issuer not string",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP", "issuer": 1},
				"taker_gets": map[string]any{"currency": "USD"},
			},
			expectedError: "Invalid field 'taker_pays.issuer', not string.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1491-1503 — pays.issuer unparseable base58 →
			// srcIsrMalformed "bad issuer." (NOT account one).
			name: "Bad taker_pays.issuer string",
			params: map[string]any{
				"taker_pays": map[string]any{
					"currency": "XRP",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyThDEAD",
				},
				"taker_gets": map[string]any{"currency": "USD"},
			},
			expectedError: "Invalid field 'taker_pays.issuer', bad issuer.",
			expectedCode:  rpcerrors.RpcSRC_ISR_MALFORMED,
		},
		{
			// Book_test.cpp:1505-1517 — pays.issuer == noAccount() (ACCOUNT_ONE)
			// returns srcIsrMalformed with the "account one" message.
			name: "taker_pays.issuer == ACCOUNT_ONE",
			params: map[string]any{
				"taker_pays": map[string]any{
					"currency": "XRP",
					"issuer":   "rrrrrrrrrrrrrrrrrrrrBZbvji",
				},
				"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			},
			expectedError: "Invalid field 'taker_pays.issuer', bad issuer account one.",
			expectedCode:  rpcerrors.RpcSRC_ISR_MALFORMED,
		},
		{
			// Book_test.cpp:1519-1531 — gets.issuer unparseable.
			name: "Bad taker_gets.issuer string",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyThDEAD",
				},
			},
			expectedError: "Invalid field 'taker_gets.issuer', bad issuer.",
			expectedCode:  rpcerrors.RpcDST_ISR_MALFORMED,
		},
		{
			// Book_test.cpp:1533-1545 — gets.issuer == ACCOUNT_ONE.
			name: "taker_gets.issuer == ACCOUNT_ONE",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rrrrrrrrrrrrrrrrrrrrBZbvji",
				},
			},
			expectedError: "Invalid field 'taker_gets.issuer', bad issuer account one.",
			expectedCode:  rpcerrors.RpcDST_ISR_MALFORMED,
		},
		{
			// Book_test.cpp:1547-1561 — Unneeded issuer for XRP pay currency.
			name: "XRP pay with non-XRP issuer is unneeded",
			params: map[string]any{
				"taker_pays": map[string]any{
					"currency": "XRP",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
				"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			},
			expectedError: "Unneeded field 'taker_pays.issuer' for XRP currency specification.",
			expectedCode:  rpcerrors.RpcSRC_ISR_MALFORMED,
		},
		{
			// Book_test.cpp:1563-1576 — non-XRP currency with XRP issuer.
			name: "Non-XRP pay with XRP issuer",
			params: map[string]any{
				"taker_pays": map[string]any{
					"currency": "USD",
					"issuer":   "rrrrrrrrrrrrrrrrrrrrrhoLvTp",
				},
				"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			},
			expectedError: "Invalid field 'taker_pays.issuer', expected non-XRP issuer.",
			expectedCode:  rpcerrors.RpcSRC_ISR_MALFORMED,
		},
		{
			// Mirror of the pays-side test for gets.issuer.
			name: "XRP get with non-XRP issuer is unneeded",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"taker_gets": map[string]any{
					"currency": "XRP",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			},
			expectedError: "Unneeded field 'taker_gets.issuer' for XRP currency specification.",
			expectedCode:  rpcerrors.RpcDST_ISR_MALFORMED,
		},
		{
			// Book_test.cpp:1651-1665 — non-XRP get with XRP issuer.
			name: "Non-XRP get with XRP issuer",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"taker_gets": map[string]any{"currency": "EUR", "issuer": "rrrrrrrrrrrrrrrrrrrrrhoLvTp"},
			},
			expectedError: "Invalid field 'taker_gets.issuer', expected non-XRP issuer.",
			expectedCode:  rpcerrors.RpcDST_ISR_MALFORMED,
		},
		{
			// Book_test.cpp:1578-1591 — taker non-string.
			name: "taker not string",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"taker":      1,
			},
			expectedError: "Invalid field 'taker', not string.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1593-1604 — taker base58 decode failure.
			name: "Invalid taker - not a base58 address",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
				"taker": "not-a-valid-address",
			},
			expectedError: "Invalid field 'taker'.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
		{
			// Book_test.cpp:1666-1678 — bad domain string emits rippled's
			// override message, not the ErrorCodes.cpp default.
			name: "Bad domain string",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"taker_gets": map[string]any{"currency": "EUR", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"domain":     "badString",
			},
			expectedError: "Unable to parse domain.",
			expectedCode:  rpcerrors.RpcDOMAIN_MALFORMED,
		},
		{
			// Explicit empty-string domain — parseHex("") fails the length check.
			name: "Empty-string domain is malformed",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"taker_gets": map[string]any{"currency": "EUR", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"domain":     "",
			},
			expectedError: "Unable to parse domain.",
			expectedCode:  rpcerrors.RpcDOMAIN_MALFORMED,
		},
		{
			// Non-string domain follows the same path in rippled (line 179).
			name: "Non-string domain",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"taker_gets": map[string]any{"currency": "EUR", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"domain":     12345,
			},
			expectedError: "Unable to parse domain.",
			expectedCode:  rpcerrors.RpcDOMAIN_MALFORMED,
		},
		{
			// Book_test.cpp:1606-1618 — same currency+issuer is rejected as
			// bad market.
			name: "Same currency and issuer is badMarket",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			},
			expectedError: "No such market.",
			expectedCode:  rpcerrors.RpcBAD_MARKET,
		},
		{
			// Canonical form: XRP currency on both sides where one side spells
			// the XRP issuer explicitly (rrrrrrrrrrrrrrrrrrrrrhoLvTp) and the
			// other omits it. Both fold to the zero AccountID and the request
			// is bad-market.
			name: "Canonical XRP/XRP with explicit zero issuer is badMarket",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{
					"currency": "XRP",
					"issuer":   "rrrrrrrrrrrrrrrrrrrrrhoLvTp",
				},
			},
			expectedError: "No such market.",
			expectedCode:  rpcerrors.RpcBAD_MARKET,
		},
		{
			// rippled toCurrency parses the 40-hex all-zero code as XRP, so an
			// issuer on it is unneeded.
			name: "Hex zero pay currency with issuer is unneeded",
			params: map[string]any{
				"taker_pays": map[string]any{
					"currency": "0000000000000000000000000000000000000000",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
				"taker_gets": map[string]any{"currency": "XRP"},
			},
			expectedError: "Unneeded field 'taker_pays.issuer' for XRP currency specification.",
			expectedCode:  rpcerrors.RpcSRC_ISR_MALFORMED,
		},
		{
			name: "Hex zero pay currency with nonzero hex issuer is unneeded",
			params: map[string]any{
				"taker_pays": map[string]any{
					"currency": "0000000000000000000000000000000000000000\x00ignored",
					"issuer":   "0102030405060708090A0B0C0D0E0F1011121314\x00ignored",
				},
				"taker_gets": map[string]any{"currency": "XRP"},
			},
			expectedError: "Unneeded field 'taker_pays.issuer' for XRP currency specification.",
			expectedCode:  rpcerrors.RpcSRC_ISR_MALFORMED,
		},
		{
			name: "Hex zero currency against XRP is badMarket",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "0000000000000000000000000000000000000000"},
				"taker_gets": map[string]any{"currency": "XRP"},
			},
			expectedError: "No such market.",
			expectedCode:  rpcerrors.RpcBAD_MARKET,
		},
		{
			// Book_test.cpp:1620-1634 — string-typed limit is rejected with
			// rippled's specific message instead of a generic JSON-parse error.
			name: "Limit as string returns expected_field message",
			params: map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"limit":      "0",
			},
			expectedError: "Invalid field 'limit', not unsigned integer.",
			expectedCode:  rpcerrors.RpcINVALID_PARAMS,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var paramsJSON json.RawMessage
			if tc.params != nil {
				var err error
				paramsJSON, err = json.Marshal(tc.params)
				require.NoError(t, err)
			}

			result, rpcErr := method.Handle(ctx, paramsJSON)

			assert.Nil(t, result, "Expected nil result for error case")
			require.NotNil(t, rpcErr, "Expected RPC error")
			assert.Contains(t, rpcErr.Message, tc.expectedError,
				"Error message should contain expected text")
			assert.Equal(t, tc.expectedCode, rpcErr.Code,
				"Error code should match expected")
		})
	}
}

// TestBookOffersXRPAmountHandling tests that XRP amounts are correctly parsed
// In rippled, XRP amounts in book_offers use {currency: "XRP"} object format
func TestBookOffersXRPAmountHandling(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Track what arguments are passed to GetBookOffers
	var capturedGets, capturedPays types.Amount
	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		capturedGets = takerGets
		capturedPays = takerPays
		return &types.BookOffersResult{
			LedgerIndex: 2,
			Offers:      []types.BookOffer{},
			Validated:   true,
		}, nil
	}

	tests := []struct {
		name         string
		takerGets    any
		takerPays    any
		expectedGets types.Amount
		expectedPays types.Amount
	}{
		{
			name: "XRP taker_pays object, IOU taker_gets object",
			takerPays: map[string]any{
				"currency": "XRP",
			},
			takerGets: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			expectedPays: types.Amount{Currency: "XRP"},
			expectedGets: types.Amount{Currency: "USD", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
		},
		{
			name: "literal zero taker_pays is canonical XRP",
			takerPays: map[string]any{
				"currency": "0",
			},
			takerGets: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			expectedPays: types.Amount{Currency: "XRP"},
			expectedGets: types.Amount{Currency: "USD", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
		},
		{
			name: "zero hex taker_gets is canonical XRP",
			takerPays: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			takerGets: map[string]any{
				"currency": "0000000000000000000000000000000000000000",
			},
			expectedPays: types.Amount{Currency: "USD", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			expectedGets: types.Amount{Currency: "XRP"},
		},
		{
			name: "IOU taker_pays, XRP taker_gets",
			takerPays: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			takerGets: map[string]any{
				"currency": "XRP",
			},
			expectedPays: types.Amount{Currency: "USD", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			expectedGets: types.Amount{Currency: "XRP"},
		},
		{
			name: "Both IOU amounts",
			takerPays: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			takerGets: map[string]any{
				"currency": "EUR",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			expectedPays: types.Amount{Currency: "USD", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			expectedGets: types.Amount{Currency: "EUR", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
		},
		{
			name: "Hex zero taker_pays currency is XRP",
			takerPays: map[string]any{
				"currency": "0000000000000000000000000000000000000000",
			},
			takerGets: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			expectedPays: types.Amount{Currency: "XRP"},
			expectedGets: types.Amount{Currency: "USD", Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{
				"taker_gets": tc.takerGets,
				"taker_pays": tc.takerPays,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)

			require.Nil(t, rpcErr, "Expected no RPC error, got: %v", rpcErr)
			require.NotNil(t, result, "Expected result")

			assert.Equal(t, tc.expectedGets.Currency, capturedGets.Currency, "taker_gets currency mismatch")
			assert.Equal(t, tc.expectedGets.Issuer, capturedGets.Issuer, "taker_gets issuer mismatch")
			assert.Equal(t, tc.expectedPays.Currency, capturedPays.Currency, "taker_pays currency mismatch")
			assert.Equal(t, tc.expectedPays.Issuer, capturedPays.Issuer, "taker_pays issuer mismatch")
		})
	}
}

func TestBookOffersAssetStringsTruncateNULAndCanonicalize(t *testing.T) {
	const (
		classicIssuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		hexIssuer     = "0102030405060708090A0B0C0D0E0F1011121314"
		zeroCurrency  = "0000000000000000000000000000000000000000"
		iouCurrency   = "0000000000000000000000000000000000000001"
		mptID         = "000000010102030405060708090A0B0C0D0E0F1011121314"
	)

	issuerID, ok := types.ParseIssuer(hexIssuer)
	require.True(t, ok)
	canonicalIssuer := state.EncodeAccountIDSafe(issuerID)

	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	var capturedGets, capturedPays types.Amount
	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		capturedGets = takerGets
		capturedPays = takerPays
		return &types.BookOffersResult{LedgerIndex: 2, Offers: []types.BookOffer{}, Validated: true}, nil
	}

	tests := []struct {
		name         string
		takerPays    map[string]any
		takerGets    map[string]any
		expectedPays types.Amount
		expectedGets types.Amount
	}{
		{
			name: "zero currency with zero issuer and NUL suffix",
			takerPays: map[string]any{
				"currency": zeroCurrency + "\x00ignored",
				"issuer":   "0",
			},
			takerGets:    map[string]any{"currency": "USD", "issuer": classicIssuer},
			expectedPays: types.Amount{Currency: "XRP"},
			expectedGets: types.Amount{Currency: "USD", Issuer: classicIssuer},
		},
		{
			name: "IOU currency and hex issuer with NUL suffix",
			takerPays: map[string]any{
				"currency": iouCurrency + "\x00ignored",
				"issuer":   hexIssuer + "\x00ignored",
			},
			takerGets:    map[string]any{"currency": "XRP"},
			expectedPays: types.Amount{Currency: iouCurrency, Issuer: canonicalIssuer},
			expectedGets: types.Amount{Currency: "XRP"},
		},
		{
			name:         "MPT identifier with NUL suffix",
			takerPays:    map[string]any{"mpt_issuance_id": mptID + "\x00ignored"},
			takerGets:    map[string]any{"currency": "XRP"},
			expectedPays: types.Amount{MPTIssuanceID: mptID},
			expectedGets: types.Amount{Currency: "XRP"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{
				"taker_pays": test.takerPays,
				"taker_gets": test.takerGets,
			})
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, params)
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
			assert.Equal(t, test.expectedPays, capturedPays)
			assert.Equal(t, test.expectedGets, capturedGets)
		})
	}
}

// TestBookOffersDomainForwarding pins handler→service `domain` threading for
// PermissionedDEX-aware book lookups (issue #526). rippled
// BookOffers.cpp:175-214 decodes the hex uint256 and forwards it via the Book
// struct; the literal "0" normalises to 64-zero hex per base_uint.h:228.
func TestBookOffersDomainForwarding(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	var capturedDomain string
	mock.getBookOffersFn = func(_, _ types.Amount, _, domain, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		capturedDomain = domain
		return &types.BookOffersResult{
			LedgerIndex: 2,
			Offers:      []types.BookOffer{},
			Validated:   true,
		}, nil
	}

	baseParams := func() map[string]any {
		return map[string]any{
			"taker_pays": map[string]any{"currency": "XRP"},
			"taker_gets": map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
		}
	}

	const zeroHex = "0000000000000000000000000000000000000000000000000000000000000000"
	const domainHex = "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789"

	tests := []struct {
		name           string
		setParam       func(map[string]any)
		expectedDomain string
	}{
		{
			name:           "Absent domain - open-market book",
			setParam:       func(p map[string]any) {},
			expectedDomain: "",
		},
		{
			name:           "Literal \"0\" normalizes to 64-zero hex",
			setParam:       func(p map[string]any) { p["domain"] = "0" },
			expectedDomain: zeroHex,
		},
		{
			name:           "Domain ends at NUL",
			setParam:       func(p map[string]any) { p["domain"] = domainHex + "\x00suffix" },
			expectedDomain: domainHex,
		},
		{
			name:           "Valid non-zero 64-hex forwarded verbatim",
			setParam:       func(p map[string]any) { p["domain"] = domainHex },
			expectedDomain: domainHex,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capturedDomain = "<unset>"
			params := baseParams()
			tc.setParam(params)
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Expected no RPC error, got: %v", rpcErr)
			require.NotNil(t, result, "Expected result")
			assert.Equal(t, tc.expectedDomain, capturedDomain,
				"domain forwarded to GetBookOffers should match the decoded uint256 hex")
		})
	}
}

// TestBookOffersValidRequestWithOffers tests a valid request with offers returned
// Based on rippled Book_test.cpp testTrackOffers() book_offers call
func TestBookOffersValidRequestWithOffers(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	expectedOffers := []types.BookOffer{
		{
			Account:         "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9",
			BookDirectory:   "7E5F614417C2D0A7CEFEB73C4AA773ED24566DC3C5A3A0C7D4B3A4DEADBEEF01",
			BookNode:        "0",
			Flags:           0,
			LedgerEntryType: "Offer",
			OwnerNode:       "0",
			Sequence:        5,
			TakerGets: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"value":    "10",
			},
			TakerPays:  "4000000000", // 4000 XRP in drops
			Index:      "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789",
			Quality:    "400000000",
			OwnerFunds: "100",
		},
		{
			Account:         "rPMh7Pi9ct699iZUTWzJCN8JKRWoGSMPqa",
			BookDirectory:   "7E5F614417C2D0A7CEFEB73C4AA773ED24566DC3C5A3A0C7D4B3A4DEADBEEF01",
			BookNode:        "0",
			Flags:           0,
			LedgerEntryType: "Offer",
			OwnerNode:       "0",
			Sequence:        5,
			TakerGets: map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"value":    "5",
			},
			TakerPays:  "2000000000", // 2000 XRP in drops
			Index:      "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF",
			Quality:    "400000000",
			OwnerFunds: "50",
		},
	}

	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return &types.BookOffersResult{
			LedgerIndex: 2,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B, 0x0D, 0x85, 0x15, 0xD3, 0xEA, 0xAE, 0x1E, 0x74, 0xB2, 0x9A, 0x95, 0x80, 0x43, 0x46, 0xC4, 0x91, 0xEE, 0x1A, 0x95, 0xBF, 0x25, 0xE4, 0xAA, 0xB8, 0x54, 0xA6, 0xA6, 0x52},
			Offers:      expectedOffers,
			Validated:   true,
		}, nil
	}

	params := map[string]any{
		"taker_pays": map[string]any{
			"currency": "XRP",
		},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
		"ledger_index": "validated",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr, "Expected no RPC error, got: %v", rpcErr)
	require.NotNil(t, result, "Expected result")

	// Convert result to map for validation
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// Check offers array
	offers, ok := resp["offers"].([]any)
	require.True(t, ok, "offers should be an array")
	assert.Equal(t, 2, len(offers), "Expected 2 offers")

	// Validate first offer fields (matching rippled testTrackOffers assertions)
	firstOffer := offers[0].(map[string]any)
	assert.Equal(t, "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9", firstOffer["Account"])
	assert.Equal(t, "7E5F614417C2D0A7CEFEB73C4AA773ED24566DC3C5A3A0C7D4B3A4DEADBEEF01", firstOffer["BookDirectory"])
	assert.Equal(t, "0", firstOffer["BookNode"])
	assert.Equal(t, float64(0), firstOffer["Flags"])
	assert.Equal(t, "Offer", firstOffer["LedgerEntryType"])
	assert.Equal(t, "0", firstOffer["OwnerNode"])
	assert.Equal(t, float64(5), firstOffer["Sequence"])
	assert.Equal(t, "400000000", firstOffer["quality"])
	assert.Equal(t, "100", firstOffer["owner_funds"])

	// Check TakerGets is IOU object
	takerGets := firstOffer["TakerGets"].(map[string]any)
	assert.Equal(t, "USD", takerGets["currency"])
	assert.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", takerGets["issuer"])
	assert.Equal(t, "10", takerGets["value"])

	// Check TakerPays is XRP drops string
	assert.Equal(t, "4000000000", firstOffer["TakerPays"])

	// Validate second offer
	secondOffer := offers[1].(map[string]any)
	assert.Equal(t, "rPMh7Pi9ct699iZUTWzJCN8JKRWoGSMPqa", secondOffer["Account"])
	assert.Equal(t, "50", secondOffer["owner_funds"])
}

// TestBookOffersLedgerShape verifies the lookupLedger response-shape contract:
// an open ("current") query emits only ledger_current_index, while a closed
// ("validated") query emits ledger_hash + ledger_index.
func TestBookOffersLedgerShape(t *testing.T) {
	mock := newBookOffersMock()
	mock.currentLedgerIndex = 9
	mock.closedLedgerIndex = 8
	mock.validatedLedgerIndex = 8
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	bookParams := func(ledgerIndex string) map[string]any {
		return map[string]any{
			"taker_pays":   map[string]any{"currency": "XRP"},
			"taker_gets":   map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			"ledger_index": ledgerIndex,
		}
	}

	t.Run("current ledger emits ledger_current_index only", func(t *testing.T) {
		mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
			return &types.BookOffersResult{
				LedgerIndex: 9,
				LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
				Offers:      []types.BookOffer{},
				Validated:   false,
			}, nil
		}

		paramsJSON, _ := json.Marshal(bookParams("current"))
		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		resultJSON, _ := json.Marshal(result)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(resultJSON, &resp))

		assert.Equal(t, float64(9), resp["ledger_current_index"])
		assert.NotContains(t, resp, "ledger_hash")
		assert.NotContains(t, resp, "ledger_index")
		assert.Equal(t, false, resp["validated"])
	})

	t.Run("validated ledger emits ledger_hash and ledger_index", func(t *testing.T) {
		mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
			return &types.BookOffersResult{
				LedgerIndex: 8,
				LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
				Offers:      []types.BookOffer{},
				Validated:   true,
			}, nil
		}

		paramsJSON, _ := json.Marshal(bookParams("validated"))
		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr)
		resultJSON, _ := json.Marshal(result)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(resultJSON, &resp))

		assert.Contains(t, resp, "ledger_hash")
		assert.Equal(t, float64(8), resp["ledger_index"])
		assert.NotContains(t, resp, "ledger_current_index")
		assert.Equal(t, true, resp["validated"])
	})
}

// TestBookOffersEmptyOrderBook tests behavior when no offers exist in the order book
// Based on rippled Book_test.cpp testOneSideEmptyBook() - empty offers array
func TestBookOffersEmptyOrderBook(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return &types.BookOffersResult{
			LedgerIndex: mock.currentLedgerIndex,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B},
			Offers:      []types.BookOffer{},
			Validated:   false,
		}, nil
	}

	params := map[string]any{
		"taker_pays": map[string]any{
			"currency": "XRP",
		},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr, "Expected no RPC error")
	require.NotNil(t, result, "Expected result")

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// offers should be present and empty
	offers, ok := resp["offers"].([]any)
	require.True(t, ok, "offers should be an array")
	assert.Equal(t, 0, len(offers), "Expected empty offers array")
	assert.Equal(t, false, resp["validated"])
	// A bare query targets the open ledger, so lookupLedger emits only
	// ledger_current_index.
	assert.Contains(t, resp, "ledger_current_index")
	assert.NotContains(t, resp, "ledger_index")
	assert.NotContains(t, resp, "ledger_hash")
}

// TestBookOffersLimitParameter tests the limit parameter handling
// Based on rippled Book_test.cpp testBookOfferLimits()
func TestBookOffersLimitParameter(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Track the limit passed to GetBookOffers
	var capturedLimit uint32
	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		capturedLimit = limit
		// Return as many offers as requested (up to our mock max)
		offers := []types.BookOffer{}
		numOffers := int(limit)
		if numOffers == 0 || numOffers > 5 {
			numOffers = 5
		}
		for i := 0; i < numOffers; i++ {
			offers = append(offers, types.BookOffer{
				Account:         "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9",
				Flags:           0,
				LedgerEntryType: "Offer",
				Sequence:        uint32(i + 1),
				TakerGets:       "1000000",
				TakerPays:       "1000000",
				Quality:         "1",
			})
		}
		return &types.BookOffersResult{
			LedgerIndex: 2,
			Offers:      offers,
			Validated:   true,
		}, nil
	}

	tests := []struct {
		name          string
		limit         any
		expectedLimit uint32
	}{
		{
			name:          "Limit of 1",
			limit:         1,
			expectedLimit: 1,
		},
		{
			name:          "Limit of 10",
			limit:         10,
			expectedLimit: 10,
		},
		{
			name:          "No limit specified",
			limit:         nil,
			expectedLimit: 60, // rippled rdefault (60) when user omits limit
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capturedLimit = 0
			params := map[string]any{
				"taker_pays": map[string]any{
					"currency": "XRP",
				},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			}
			if tc.limit != nil {
				params["limit"] = tc.limit
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Expected no RPC error, got: %v", rpcErr)
			require.NotNil(t, result, "Expected result")

			assert.Equal(t, tc.expectedLimit, capturedLimit, "Limit passed to service should match")

			// limit is echoed only on paginated responses (alongside marker),
			// matching rippled's account_offers convention. With no marker
			// returned by the mock above, the response must omit limit.
			resultJSON, err := json.Marshal(result)
			require.NoError(t, err)
			var resp map[string]any
			err = json.Unmarshal(resultJSON, &resp)
			require.NoError(t, err)
			assert.NotContains(t, resp, "limit", "limit must not be echoed when no marker is returned")
		})
	}

	// rippled 3.1.3 readLimitField rejects an explicit limit=0 for every role
	// (bookOffers rmin also bumped 0->1). Reference: RPCHelpers.cpp readLimitField.
	t.Run("Explicit limit 0 is rejected", func(t *testing.T) {
		params := map[string]any{
			"taker_pays": map[string]any{"currency": "XRP"},
			"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			"limit":      0,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr, "limit=0 must be rejected")
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'limit'.", rpcErr.Message)
	})
}

// TestBookOffersResponseStructure tests the response structure
// Based on rippled book_offers response format (offers array, ledger_index, validated)
func TestBookOffersResponseStructure(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return &types.BookOffersResult{
			LedgerIndex: 2,
			LedgerHash:  [32]byte{0x4B, 0xC5, 0x0C, 0x9B, 0x0D, 0x85, 0x15, 0xD3, 0xEA, 0xAE, 0x1E, 0x74, 0xB2, 0x9A, 0x95, 0x80, 0x43, 0x46, 0xC4, 0x91, 0xEE, 0x1A, 0x95, 0xBF, 0x25, 0xE4, 0xAA, 0xB8, 0x54, 0xA6, 0xA6, 0x52},
			Offers: []types.BookOffer{
				{
					Account:         "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9",
					BookDirectory:   "7E5F614417C2D0A7CEFEB73C4AA773ED24566DC3C5A3A0C7D4B3A4DEADBEEF01",
					BookNode:        "0",
					Flags:           0,
					LedgerEntryType: "Offer",
					OwnerNode:       "0",
					Sequence:        5,
					TakerGets:       "200000000", // 200 XRP in drops
					TakerPays: map[string]any{
						"currency": "USD",
						"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
						"value":    "100",
					},
					Index:      "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789",
					Quality:    "500000",
					OwnerFunds: "1000",
				},
			},
			Validated: true,
		}, nil
	}

	params := map[string]any{
		"taker_pays": map[string]any{
			"currency": "XRP",
		},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
		"ledger_index": "validated",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	// Required top-level fields
	assert.Contains(t, resp, "offers", "Response must contain offers array")
	assert.Contains(t, resp, "ledger_index", "Response must contain ledger_index")
	assert.Contains(t, resp, "ledger_hash", "Response must contain ledger_hash")
	assert.Contains(t, resp, "validated", "Response must contain validated flag")

	// Validate types
	offers, ok := resp["offers"].([]any)
	require.True(t, ok, "offers must be an array")
	assert.Equal(t, 1, len(offers))

	ledgerIndex, ok := resp["ledger_index"].(float64)
	require.True(t, ok, "ledger_index must be a number")
	assert.Equal(t, float64(2), ledgerIndex)

	validated, ok := resp["validated"].(bool)
	require.True(t, ok, "validated must be a boolean")
	assert.True(t, validated)

	ledgerHash, ok := resp["ledger_hash"].(string)
	require.True(t, ok, "ledger_hash must be a string")
	assert.NotEmpty(t, ledgerHash)
}

// TestBookOffersOfferFields tests individual offer field structure
// Based on rippled Book_test.cpp testTrackOffers() field assertions
func TestBookOffersOfferFields(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return &types.BookOffersResult{
			LedgerIndex: 2,
			LedgerHash:  [32]byte{0x01, 0x02},
			Offers: []types.BookOffer{
				{
					Account:         "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9",
					BookDirectory:   "7E5F614417C2D0A7CEFEB73C4AA773ED24566DC3C5A3A0C7D4B3A4DEADBEEF01",
					BookNode:        "0",
					Flags:           131072, // lsfPassive
					LedgerEntryType: "Offer",
					OwnerNode:       "0",
					Sequence:        42,
					TakerGets: map[string]any{
						"currency": "USD",
						"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
						"value":    "10",
					},
					TakerPays:  "4000000000",
					Index:      "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789",
					Quality:    "400000000",
					OwnerFunds: "100",
				},
			},
			Validated: true,
		}, nil
	}

	params := map[string]any{
		"taker_pays": map[string]any{
			"currency": "XRP",
		},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	offers := resp["offers"].([]any)
	require.Equal(t, 1, len(offers))

	offer := offers[0].(map[string]any)

	// Validate all expected fields from rippled response
	t.Run("Account field", func(t *testing.T) {
		assert.Equal(t, "rN7n3473SaZBCG4dFL83w7a1RXtXtbk2D9", offer["Account"])
	})

	t.Run("BookDirectory field", func(t *testing.T) {
		assert.Equal(t, "7E5F614417C2D0A7CEFEB73C4AA773ED24566DC3C5A3A0C7D4B3A4DEADBEEF01", offer["BookDirectory"])
	})

	t.Run("BookNode field", func(t *testing.T) {
		assert.Equal(t, "0", offer["BookNode"])
	})

	t.Run("Flags field", func(t *testing.T) {
		assert.Equal(t, float64(131072), offer["Flags"])
	})

	t.Run("LedgerEntryType field", func(t *testing.T) {
		assert.Equal(t, "Offer", offer["LedgerEntryType"])
	})

	t.Run("OwnerNode field", func(t *testing.T) {
		assert.Equal(t, "0", offer["OwnerNode"])
	})

	t.Run("Sequence field", func(t *testing.T) {
		assert.Equal(t, float64(42), offer["Sequence"])
	})

	t.Run("TakerGets IOU field", func(t *testing.T) {
		takerGets := offer["TakerGets"].(map[string]any)
		assert.Equal(t, "USD", takerGets["currency"])
		assert.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", takerGets["issuer"])
		assert.Equal(t, "10", takerGets["value"])
	})

	t.Run("TakerPays XRP drops field", func(t *testing.T) {
		assert.Equal(t, "4000000000", offer["TakerPays"])
	})

	t.Run("quality field", func(t *testing.T) {
		assert.Equal(t, "400000000", offer["quality"])
	})

	t.Run("owner_funds field", func(t *testing.T) {
		assert.Equal(t, "100", offer["owner_funds"])
	})

	t.Run("index field", func(t *testing.T) {
		assert.Equal(t, "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789", offer["index"])
	})
}

// TestBookOffersServiceUnavailable tests behavior when ledger service is not available
func TestBookOffersServiceUnavailable(t *testing.T) {
	method := &handlers.BookOffersMethod{}

	params := map[string]any{
		"taker_pays": map[string]any{
			"currency": "XRP",
		},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	t.Run("Services is nil", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   nil,
		}

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})

	t.Run("Ledger is nil", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleGuest,
			ApiVersion: types.ApiVersion1,
			Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: nil}),
		}

		result, rpcErr := method.Handle(ctx, paramsJSON)

		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
		assert.Equal(t, "Internal error.", rpcErr.Message)
	})
}

// TestBookOffersServiceError tests behavior when GetBookOffers returns an error
func TestBookOffersServiceError(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return nil, errors.New("ledger not found")
	}

	params := map[string]any{
		"taker_pays": map[string]any{
			"currency": "XRP",
		},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)

	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINTERNAL, rpcErr.Code)
	assert.Equal(t, "Internal error.", rpcErr.Message)
	assert.NotContains(t, rpcErr.Message, "ledger not found")
}

func TestBookOffersMarkerIgnored(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	var capturedMarker string
	var capturedLimit uint32
	const reqMarker = "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"
	const respMarker = "FEDCBA9876543210FEDCBA9876543210FEDCBA9876543210FEDCBA9876543210"
	mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, limit uint32, marker string, _ bool) (*types.BookOffersResult, error) {
		capturedMarker = marker
		capturedLimit = limit
		return &types.BookOffersResult{LedgerIndex: 5, Offers: []types.BookOffer{}, Validated: true, Marker: respMarker}, nil
	}

	params := map[string]any{
		"taker_pays": map[string]any{"currency": "XRP"},
		"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
		"marker":     reqMarker,
		"limit":      7,
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)
	assert.Empty(t, capturedMarker)
	assert.Equal(t, uint32(7), capturedLimit)
	resp, ok := result.(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, resp, "marker")
	assert.NotContains(t, resp, "limit")

	mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return &types.BookOffersResult{LedgerIndex: 6, Offers: []types.BookOffer{}, Validated: true}, nil
	}
	delete(params, "marker")
	paramsJSON, err = json.Marshal(params)
	require.NoError(t, err)
	result, rpcErr = method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	resp = result.(map[string]any)
	_, hasMarker := resp["marker"]
	assert.False(t, hasMarker, "response must omit marker when service returned none")
	_, hasLimit := resp["limit"]
	assert.False(t, hasLimit, "response must omit limit when no marker is emitted")
}

func TestBookOffersStaleMarkerMapping(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return nil, svcerr.ErrStaleMarker
	}

	params := map[string]any{
		"taker_pays": map[string]any{"currency": "XRP"},
		"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
		"marker":     "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF",
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)

	// Sanity: the malformed-marker branch still produces the invalid_field
	// shape so callers can distinguish the two on the wire.
	mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return nil, svcerr.ErrInvalidMarker
	}
	result, rpcErr = method.Handle(ctx, paramsJSON)
	assert.Nil(t, result)
	require.NotNil(t, rpcErr)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
}

func TestBookOffersMarkerValuesIgnored(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}
	var capturedMarker string
	mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, _ uint32, marker string, _ bool) (*types.BookOffersResult, error) {
		capturedMarker = marker
		return &types.BookOffersResult{Offers: []types.BookOffer{}}, nil
	}

	cases := []struct {
		name   string
		marker any
	}{
		{"non-string", 123},
		{"short", "ABCD"},
		{"non-hex", "GG23456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capturedMarker = "not called"
			params := map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
				"marker":     tc.marker,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)
			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr)
			require.NotNil(t, result)
			assert.Empty(t, capturedMarker)
		})
	}
}

// TestBookOffersMethodMetadata tests the method's metadata functions
func TestBookOffersMethodMetadata(t *testing.T) {
	method := &handlers.BookOffersMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleGuest, method.RequiredRole(),
			"book_offers should be accessible to guests")
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := method.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// TestBookOffersLedgerIndexPassthrough tests that the ledger_index is forwarded to the service
func TestBookOffersLedgerIndexPassthrough(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	var capturedLedgerIndex string
	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		capturedLedgerIndex = ledgerIndex
		return &types.BookOffersResult{
			LedgerIndex: 2,
			Offers:      []types.BookOffer{},
			Validated:   true,
		}, nil
	}

	tests := []struct {
		name          string
		ledgerIndex   any
		expectedIndex string
	}{
		{
			name:          "validated",
			ledgerIndex:   "validated",
			expectedIndex: "2",
		},
		{
			name:          "current (default)",
			ledgerIndex:   nil,
			expectedIndex: "3",
		},
		{
			name:          "closed",
			ledgerIndex:   "closed",
			expectedIndex: "2",
		},
		{
			name:          "numeric sequence",
			ledgerIndex:   2,
			expectedIndex: "2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capturedLedgerIndex = ""
			params := map[string]any{
				"taker_pays": map[string]any{
					"currency": "XRP",
				},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			}
			if tc.ledgerIndex != nil {
				params["ledger_index"] = tc.ledgerIndex
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Expected no RPC error, got: %v", rpcErr)
			require.NotNil(t, result)

			assert.Equal(t, tc.expectedIndex, capturedLedgerIndex,
				"Ledger index passed to service should match")
		})
	}
}

// TestBookOffersNilOffersArray tests that nil offers are serialized as an empty array
func TestBookOffersNilOffersArray(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)

	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	mock.getBookOffersFn = func(takerGets, takerPays types.Amount, _, _ string, ledgerIndex string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return &types.BookOffersResult{
			LedgerIndex: 2,
			Offers:      nil, // nil slice
			Validated:   true,
		}, nil
	}

	params := map[string]any{
		"taker_pays": map[string]any{
			"currency": "XRP",
		},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
	}
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)

	result, rpcErr := method.Handle(ctx, paramsJSON)
	require.Nil(t, rpcErr)
	require.NotNil(t, result)

	// The response should still contain offers key (even if null or empty array)
	resultJSON, err := json.Marshal(result)
	require.NoError(t, err)
	var resp map[string]any
	err = json.Unmarshal(resultJSON, &resp)
	require.NoError(t, err)

	assert.Contains(t, resp, "offers", "Response must contain offers key even when nil")
}

// TestBookOffersLimitClampingConformance pins the rippled
// `readLimitField(rmin=0, rdefault=60, rmax=100)` semantics from
// RPCHelpers.cpp:703-712, exercised by Book_test.cpp testBookOfferLimits.
// Non-admin callers see the value clamped into [0, 100]; admin/unlimited
// callers bypass the upper bound entirely.
// The existing TestBookOffersLimitParameter covers the lower end (0 / default
// / small values); this case nails down the upper-bound clamp and the
// asAdmin=true bypass — the part of testBookOfferLimits that varies behaviour
// based on role.
func TestBookOffersLimitClampingConformance(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}

	var capturedLimit uint32
	mock.getBookOffersFn = func(_, _ types.Amount, _, _, _ string, limit uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		capturedLimit = limit
		return &types.BookOffersResult{LedgerIndex: 2, Offers: []types.BookOffer{}, Validated: true}, nil
	}

	tests := []struct {
		name          string
		role          types.Role
		limit         any
		expectedLimit uint32
	}{
		{
			// Book_test.cpp:1718-1723 — limit rmax+1 (101) clamps to rmax (100)
			// for non-admin callers (asAdmin=false branch).
			name:          "rmax+1 clamps to rmax for guest",
			role:          types.RoleGuest,
			limit:         101,
			expectedLimit: 100,
		},
		{
			// Book_test.cpp:1718-1723 — same value passes through for admin
			// (asAdmin=true branch).
			name:          "rmax+1 passes through for admin",
			role:          types.RoleAdmin,
			limit:         101,
			expectedLimit: 101,
		},
		{
			// Far-above-rmax for non-admin still clamps to rmax — the clamp
			// is unconditional, not a "soft" hint.
			name:          "large limit clamps to rmax for guest",
			role:          types.RoleGuest,
			limit:         100000,
			expectedLimit: 100,
		},
		{
			// Book_test.cpp:1725-1730 — null/omitted limit yields rdefault (60)
			// for either role.
			name:          "omitted limit yields default for admin",
			role:          types.RoleAdmin,
			limit:         nil,
			expectedLimit: 60,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capturedLimit = 0
			ctx := &types.RpcContext{
				Context:    context.Background(),
				Role:       tc.role,
				ApiVersion: types.ApiVersion1,
				Services:   services,
			}
			params := map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
			}
			if tc.limit != nil {
				params["limit"] = tc.limit
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			require.Nil(t, rpcErr, "Expected no RPC error, got: %v", rpcErr)
			require.NotNil(t, result)
			assert.Equal(t, tc.expectedLimit, capturedLimit,
				"Limit passed to service should match clamp/passthrough rule")
		})
	}

	// rippled 3.1.3: limit=0 is rejected before the isUnlimited clamp, so admin
	// (unlimited) callers are rejected too. Reference: RPCHelpers.cpp readLimitField.
	t.Run("limit 0 rejected even for admin", func(t *testing.T) {
		ctx := &types.RpcContext{
			Context:    context.Background(),
			Role:       types.RoleAdmin,
			ApiVersion: types.ApiVersion1,
			Services:   services,
		}
		params := map[string]any{
			"taker_pays": map[string]any{"currency": "XRP"},
			"taker_gets": map[string]any{"currency": "USD", "issuer": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"},
			"limit":      0,
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		_, rpcErr := method.Handle(ctx, paramsJSON)
		require.NotNil(t, rpcErr, "admin limit=0 must be rejected")
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'limit'.", rpcErr.Message)
	})
}

// TestBookOffersTakerXAddressRejected nails down that the `taker` field rejects
// X-addresses. rippled BookOffers.cpp:170 calls `parseBase58<AccountID>(taker)`
// which only accepts classic addresses (X-address parsing is a separate code
// path it never invokes). goxrpl mirrors this via
// DecodeClassicAddressToAccountID, which fails on the "X" / "T" prefix.
// Pinning this behaviour with a real X-address row prevents a regression that
// might silently accept X-addresses and resolve them to their classic form —
// a no-op for mainnet but an information-leak for testnet/tags.
func TestBookOffersTakerXAddressRejected(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	tests := []struct {
		name  string
		taker string
	}{
		// Standard mainnet X-address (no tag).
		{name: "mainnet X-address", taker: "X7AcgcsBL6XDcUb289X4mJ8djcdyKaB5hJDWMArnXr61cqZ"},
		// Testnet T-address.
		{name: "testnet T-address", taker: "T7v6j4nJpDtCT6F6tWzCcdpHGiE2qLeUFG29CnFmaR7Pj1J"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{
				"taker_pays": map[string]any{"currency": "XRP"},
				"taker_gets": map[string]any{
					"currency": "USD",
					"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				},
				"taker": tc.taker,
			}
			paramsJSON, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := method.Handle(ctx, paramsJSON)
			assert.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code,
				"X-address taker must surface invalidParams")
			assert.Contains(t, rpcErr.Message, "Invalid field 'taker'",
				"error message should match rippled BookOffers.cpp:172")
		})
	}
}

// TestBookOffersLedgerHashBranches exercises the three rippled
// RPC::lookupLedger outcomes for `ledger_hash` (BookOffers.cpp:45-49 →
// LookupLedger):
//   - malformed (non-hex or wrong length) → field-specific invalidParams
//   - well-formed but not found             → lgrNotFound "ledgerNotFound"
//   - well-formed and found                 → falls through to per-field validation
//
// The pre-resolve happens BEFORE taker_pays/taker_gets validation, so a
// malformed ledger_hash combined with missing taker_pays must still surface
// the ledger_hash error first — matching the M2 path proven for ledger_index
// elsewhere in this file.
func TestBookOffersLedgerHashBranches(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Stub a "found" ledger only for one specific hash — every other valid hex
	// hash falls through to the "not found" branch.
	const foundHashHex = "4BC50C9B0D8515D3EAAE1E74B29A95804346C491EE1A95BF25E4AAB854A6A652"
	var foundHash [32]byte
	for i := range 32 {
		_, _ = fmt.Sscanf(foundHashHex[i*2:i*2+2], "%x", &foundHash[i])
	}
	mock.getLedgerByHashFn = func(hash [32]byte) (types.LedgerReader, error) {
		if hash == foundHash {
			return &mockLedgerReader{seq: 2, hash: foundHash, closed: true, validated: true}, nil
		}
		return nil, svcerr.ErrLedgerNotFound
	}
	mock.getBookOffersFn = func(_, _ types.Amount, _, _, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
		return &types.BookOffersResult{LedgerIndex: 2, Offers: []types.BookOffer{}, Validated: true}, nil
	}

	t.Run("malformed ledger_hash returns invalidParams", func(t *testing.T) {
		// 63 hex chars (one short) — wrong length, hex.DecodeString won't even
		// try (we return the message early on length mismatch).
		params := map[string]any{
			"ledger_hash": "4BC50C9B0D8515D3EAAE1E74B29A95804346C491EE1A95BF25E4AAB854A6A65",
			"taker_pays":  map[string]any{"currency": "XRP"},
			"taker_gets": map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Invalid field 'ledger_hash', not hex string.", rpcErr.Message)
	})

	t.Run("malformed ledger_hash pre-empts missing-field errors", func(t *testing.T) {
		// Wrong length + missing taker_pays. rippled checks lookupLedger
		// BEFORE taker_pays validation, so the ledger error must win.
		params := map[string]any{
			"ledger_hash": "DEADBEEF",
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Invalid field 'ledger_hash', not hex string.", rpcErr.Message)
	})

	t.Run("non-hex ledger_hash returns invalidParams", func(t *testing.T) {
		// Length-64 but contains non-hex characters.
		params := map[string]any{
			"ledger_hash": "ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ",
			"taker_pays":  map[string]any{"currency": "XRP"},
			"taker_gets": map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, "Invalid field 'ledger_hash', not hex string.", rpcErr.Message)
	})

	t.Run("valid ledger_hash not found returns lgrNotFound", func(t *testing.T) {
		// Length-64, valid hex, but not the hash the mock stubs as found.
		params := map[string]any{
			"ledger_hash": "0000000000000000000000000000000000000000000000000000000000000001",
			"taker_pays":  map[string]any{"currency": "XRP"},
			"taker_gets": map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		assert.Nil(t, result)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcLGR_NOT_FOUND, rpcErr.Code)
		assert.Contains(t, rpcErr.Message, "ledgerNotFound")
	})

	t.Run("valid ledger_hash found falls through to query", func(t *testing.T) {
		params := map[string]any{
			"ledger_hash": foundHashHex,
			"taker_pays":  map[string]any{"currency": "XRP"},
			"taker_gets": map[string]any{
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
		}
		paramsJSON, err := json.Marshal(params)
		require.NoError(t, err)

		result, rpcErr := method.Handle(ctx, paramsJSON)
		require.Nil(t, rpcErr, "found hash should pass pre-resolve; got %v", rpcErr)
		require.NotNil(t, result)
	})
}

func TestBookOffersProofIsIgnored(t *testing.T) {
	mock := newBookOffersMock()
	services := newBookOffersTestServices(mock)
	method := &handlers.BookOffersMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	var captured bool
	mock.getBookOffersFn = func(_, _ types.Amount, _, _ string, _ string, _ uint32, _ string, withProofs bool) (*types.BookOffersResult, error) {
		captured = withProofs
		return &types.BookOffersResult{LedgerIndex: 1, Offers: []types.BookOffer{}, Validated: true}, nil
	}

	base := map[string]any{
		"taker_pays": map[string]any{"currency": "XRP"},
		"taker_gets": map[string]any{
			"currency": "USD",
			"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		},
	}

	cases := []struct {
		name      string
		proof     any
		omitProof bool
	}{
		{name: "absent", omitProof: true},
		{name: "false", proof: false},
		{name: "true", proof: true},
		{name: "non-bool", proof: "yes"},
		{name: "null", proof: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captured = false
			params := map[string]any{}
			maps.Copy(params, base)
			if !tc.omitProof {
				params["proof"] = tc.proof
			}
			body, err := json.Marshal(params)
			require.NoError(t, err)

			_, rpcErr := method.Handle(ctx, body)
			require.Nil(t, rpcErr)
			assert.False(t, captured)
		})
	}
}
