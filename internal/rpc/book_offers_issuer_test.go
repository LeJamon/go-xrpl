package rpc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestBookOffersHexIssuer(t *testing.T) {
	const classic = "r9QxhA9RghPZBbUchA9HkrmLKaWvkLXU29"
	const hexID = "5C488AAC5813270850685FFD89F4A4A8F4CD4C83"
	xrp := types.Amount{Currency: "XRP"}
	usd := types.Amount{Currency: "USD", Issuer: classic}
	mock := newBookOffersMock()
	mock.getLedgerByHashFn = func([32]byte) (types.LedgerReader, error) {
		return nil, svcerr.ErrLedgerNotFound
	}
	ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleGuest, Services: newBookOffersTestServices(mock)}
	method := &handlers.BookOffersMethod{}
	for _, side := range []string{"taker_gets", "taker_pays"} {
		t.Run(side, func(t *testing.T) {
			other, malformed := "taker_pays", rpcerrors.RpcErrorDstIsrMalformed
			wantGets, wantPays := usd, xrp
			if side == "taker_pays" {
				other, malformed = "taker_gets", rpcerrors.RpcErrorSrcIsrMalformed
				wantGets, wantPays = xrp, usd
			}
			offers := []types.BookOffer{{Account: classic, Sequence: 5, OwnerFunds: "20"}}
			mock.getBookOffersFn = func(gets, pays types.Amount, _, _, _ string, _ uint32, _ string, _ bool) (*types.BookOffersResult, error) {
				require.Equal(t, wantGets, gets)
				require.Equal(t, wantPays, pays)
				return &types.BookOffersResult{Offers: offers}, nil
			}
			query := func(issuer any, extra map[string]any) (any, *rpcerrors.RpcError) {
				issue := map[string]any{"currency": "USD"}
				if issuer != nil {
					issue["issuer"] = issuer
				}
				params := map[string]any{side: issue, other: xrp}
				for key, value := range extra {
					params[key] = value
				}
				data, err := json.Marshal(params)
				require.NoError(t, err)
				return method.Handle(ctx, data)
			}
			for _, issuer := range []string{classic, hexID, strings.ToLower(hexID)} {
				for _, zero := range []string{"", "0", strings.Repeat("0", 40)} {
					result, err := query(issuer, map[string]any{other: types.Amount{Currency: "XRP", Issuer: zero}})
					require.Nil(t, err)
					require.Equal(t, offers, result.(map[string]any)["offers"])
				}
			}
			field := side + ".issuer"
			for _, tc := range []struct {
				issuer any
				extra  map[string]any
				want   *rpcerrors.RpcError
			}{
				{nil, nil, malformed("Invalid field '" + field + "', expected non-XRP issuer.")},
				{"0", nil, malformed("Invalid field '" + field + "', expected non-XRP issuer.")},
				{strings.Repeat("0", 39) + "1", nil, malformed("Invalid field '" + field + "', bad issuer account one.")},
				{hexID[1:], nil, malformed("Invalid field '" + field + "', bad issuer.")},
				{1, nil, rpcerrors.RpcErrorExpectedField(field, "string")},
				{hexID, map[string]any{other: usd, "limit": "bad"}, rpcerrors.RpcErrorBadMarket()},
				{hexID, map[string]any{"limit": "bad"}, rpcerrors.RpcErrorExpectedField("limit", "unsigned integer")},
				{hexID, map[string]any{"taker": hexID}, rpcerrors.RpcErrorInvalidField("taker")},
				{"bad", map[string]any{"taker_gets": types.Amount{Currency: "BAD!"}}, rpcerrors.RpcErrorDstAmtMalformed("Invalid field 'taker_gets.currency', bad currency.")},
				{"bad", map[string]any{"ledger_hash": strings.Repeat("A", 64)}, rpcerrors.RpcErrorLgrNotFound("ledgerNotFound")},
			} {
				_, err := query(tc.issuer, tc.extra)
				require.Equal(t, tc.want, err)
			}
		})
	}
}
