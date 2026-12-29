package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestGatewayBalancesIOURounding(t *testing.T) {
	gateway, issuer := addressFromBytes(t, 0x10)
	destination, dest := addressFromBytes(t, 0x20)

	for _, tc := range []struct{ a, b, want string }{
		{"1000000000", "0.0000004", "1000000000"},
		{"1000000000", "0.0000005", "1000000000"},
		{"1000000000", "0.0000006", "1000000000.000001"},
		{"1000000000.000001", "0.0000005", "1000000000.000002"},
		{"1000000000", "1.23456789", "1000000001.234568"},
		{"9000000000000000", "1000000000000007", "1000000000000001e1"},
		{"0.1", "0.2", "0.3"},
		{"15", "1.25", "16.25"},
	} {
		for _, values := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
			t.Run(values[0]+"+"+values[1], func(t *testing.T) {
				l := newTestLedger(t)
				insertAccountRoot(t, l, gateway, 1_000_000_000, 0)
				insertAccountRoot(t, l, destination, 1_000_000_000, 0)
				var holders [2]string
				for i, value := range values {
					holder, id := addressFromBytes(t, 0x30+byte(i))
					holders[i] = holder
					insertAccountRoot(t, l, holder, 1_000_000_000, 0)
					insertLineRaw(t, l, gateway, holder, "CAD", "-"+value, "0", "10000000000000000", 0)
					amount, err := state.NewIssuedAmountFromDecimalString(value, "EUR", gateway)
					require.NoError(t, err)
					data, err := state.SerializeEscrow(id, dest, amount, 0, 0, 0, true, 0, true, nil, nil, "", nil, nil, nil, nil, nil)
					require.NoError(t, err)
					k := keylet.Escrow(id, 1)
					require.NoError(t, l.Insert(k, data))
					for _, account := range [][20]byte{id, dest, issuer} {
						_, err = state.DirInsert(l, keylet.OwnerDir(account), k.Key, false, nil)
						require.NoError(t, err)
					}
				}
				total, err := GatewayBalances(t.Context(), l, true, gateway, nil)
				require.NoError(t, err)
				assert.Equal(t, tc.want, total.Obligations["CAD"])
				assert.Equal(t, tc.want, total.Locked["EUR"])
				received, err := GatewayBalances(t.Context(), l, false, destination, nil)
				require.NoError(t, err)
				assert.Equal(t, tc.want, received.Locked["EUR"])
				for i, holder := range holders {
					sent, err := GatewayBalances(t.Context(), l, false, holder, nil)
					require.NoError(t, err)
					filtered, err := GatewayBalances(t.Context(), l, true, gateway, []string{holders[1-i]})
					require.NoError(t, err)
					require.NotEmpty(t, sent.Locked["EUR"])
					assert.Equal(t, sent.Locked["EUR"], filtered.Obligations["CAD"])
					assert.Equal(t, tc.want, filtered.Locked["EUR"])
				}
			})
		}
	}
}

func TestGatewayBalancesIOUSaturation(t *testing.T) {
	issuer, _ := addressFromBytes(t, 0x10)
	maximum := state.NewIssuedAmountFromValue(state.MaxMantissa, state.MaxExponent, "CAD", issuer)
	require.Equal(t, maximum, addIssuedSaturating(maximum, maximum))
}
