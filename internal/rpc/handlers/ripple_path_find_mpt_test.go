package handlers

import (
	"encoding/json"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestRipplePathFindRejectsMPTWithZeroIssuer(t *testing.T) {
	const (
		acct  = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
		badID = "000000010000000000000000000000000000000000000000"
	)
	badAmount := `{"mpt_issuance_id":"` + badID + `","value":"10"}`

	tests := []struct {
		name   string
		params json.RawMessage
		token  string
	}{
		{
			name: "destination_amount",
			params: json.RawMessage(`{"source_account":"` + acct +
				`","destination_account":"` + acct +
				`","destination_amount":` + badAmount + `}`),
			token: "dstAmtMalformed",
		},
		{
			name: "send_max",
			params: json.RawMessage(`{"source_account":"` + acct +
				`","destination_account":"` + acct +
				`","destination_amount":"-1","send_max":` + badAmount + `}`),
			token: "sendMaxMalformed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, rpcErr := (&ripplePathFindMethod{}).Handle(&types.RpcContext{
				Services: types.NewTestServiceGraph(&types.ServiceContainer{
					Ledger:       &pathFindTestLedger{info: freshPathFindInfo(), view: &pathFindTestView{}},
					Capabilities: types.RPCCapabilities{PathSearchMax: 3},
				}),
			}, test.params)
			require.NotNil(t, rpcErr)
			require.Equal(t, test.token, rpcErr.ErrorString)
		})
	}
}

func TestParseSourceCurrenciesMPTSendMaxMatchesIssuance(t *testing.T) {
	var issuer, holder [20]byte
	issuer[19] = 1
	holder[19] = 2
	id := keylet.MakeMPTID(1, issuer)
	idString := mptutil.EncodeID(id)
	sendMax := state.NewMPTAmountWithIssuanceID(10, state.EncodeAccountIDSafe(issuer), idString)
	rawSourceCurrencies := json.RawMessage(`[{"mpt_issuance_id":"` + idString + `"}]`)

	issues, rpcErr := parseSourceCurrencies(rawSourceCurrencies, holder, &sendMax)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.Equal(t, id, issues[0].MPTID)
}

func TestParseSourceCurrenciesIOUSendMaxKeepsResolvedIssue(t *testing.T) {
	var source, issuer [20]byte
	source[19] = 2
	issuer[19] = 3
	sendMax := state.NewIssuedAmountFromFloat64(
		10, "USD", state.EncodeAccountIDSafe(issuer),
	)
	sourceCurrencies := json.RawMessage(`[{"currency":"USD"}]`)

	issues, rpcErr := parseSourceCurrencies(sourceCurrencies, source, &sendMax)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.Equal(t, issuer, issues[0].Issuer)
}

func TestPathFindAmountCanonicalizesWideIOUMantissa(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"18446744073709551579", "-37"},
		{"-18446744073709551579", "37"},
	} {
		raw := json.RawMessage(`{"currency":"USD","issuer":"0000000000000000000000000000000000000003","value":"` + tc.value + `"}`)
		amount, err := parsePathFindAmount(raw)
		require.NoError(t, err)
		require.Equal(t, tc.want, amount.Value())
	}
}

func TestPathFindAmountStringsTruncateNUL(t *testing.T) {
	const issuerHex = "0000000000000000000000000000000000000003"
	var issuer [20]byte
	issuer[19] = 3

	amount, err := parsePathFindAmount(json.RawMessage(`{"currency":"USD\u0000suffix","issuer":"` + issuerHex + `\u0000suffix","value":"1\u0000suffix"}`))
	require.NoError(t, err)
	require.Equal(t, "USD", amount.Currency)
	require.Equal(t, state.EncodeAccountIDSafe(issuer), amount.Issuer)
	require.Equal(t, "1", amount.Value())

	native, err := parsePathFindAmount(json.RawMessage(`"1\u0000suffix"`))
	require.NoError(t, err)
	require.Equal(t, "1", native.Value())
}

func TestPathFindNormalizesEquivalentIOUAssets(t *testing.T) {
	const currency = "0000000000000000000000005553440000000000"
	const issuer = "0000000000000000000000000000000000000003"
	amount, err := parsePathFindAmount(json.RawMessage(`{"currency":"` + currency + `","issuer":"` + issuer + `","value":"1"}`))
	require.NoError(t, err)
	require.Equal(t, "USD", amount.Currency)

	source, err := state.DecodeAccountID(amount.Issuer)
	require.NoError(t, err)
	raw := json.RawMessage(`[{"currency":"USD","issuer":"` + issuer + `"},{"currency":"` + currency + `","issuer":"` + amount.Issuer + `"},{"currency":"USD","issuer":"0"}]`)
	issues, rpcErr := parseSourceCurrencies(raw, source, &amount)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.Equal(t, "USD", issues[0].Currency)
	require.Equal(t, source, issues[0].Issuer)
}

func TestParseSourceCurrenciesAcceptsZeroMPTLiteral(t *testing.T) {
	sourceCurrencies := json.RawMessage(`[{"mpt_issuance_id":"0"}]`)

	issues, rpcErr := parseSourceCurrencies(sourceCurrencies, [20]byte{1}, nil)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.True(t, issues[0].IsMPT)
	require.Equal(t, [24]byte{}, issues[0].MPTID)
}

func TestParseSourceCurrenciesMPTIssuerIsCurrencyMalformed(t *testing.T) {
	rawSourceCurrencies := json.RawMessage(`[{"mpt_issuance_id":"0","issuer":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}]`)
	_, rpcErr := parseSourceCurrencies(rawSourceCurrencies, [20]byte{1}, nil)
	require.NotNil(t, rpcErr)
	require.Equal(t, "srcCurMalformed", rpcErr.ErrorString)
}

func TestParseSourceCurrenciesInvalidMPTPrecedesIssuer(t *testing.T) {
	rawSourceCurrencies := json.RawMessage(`[{"mpt_issuance_id":"not-an-id","issuer":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}]`)
	_, rpcErr := parseSourceCurrencies(rawSourceCurrencies, [20]byte{1}, nil)
	require.NotNil(t, rpcErr)
	require.Equal(t, "srcCurMalformed", rpcErr.ErrorString)
}

func TestParseSourceCurrenciesRequiresStringAssetFields(t *testing.T) {
	for _, raw := range []json.RawMessage{
		json.RawMessage(`[{"currency":null}]`),
		json.RawMessage(`[{"currency":0}]`),
		json.RawMessage(`[{"currency":"USD","issuer":null}]`),
		json.RawMessage(`[{"mpt_issuance_id":null}]`),
	} {
		_, rpcErr := parseSourceCurrencies(raw, [20]byte{1}, nil)
		require.NotNil(t, rpcErr)
		require.Contains(t, []string{"srcCurMalformed", "srcIsrMalformed"}, rpcErr.ErrorString)
	}
}

func TestParseSourceCurrenciesCanonicalizesNativeAliases(t *testing.T) {
	const zeroCurrency = "0000000000000000000000000000000000000000"
	for _, currency := range []string{"", "0", "XRP", zeroCurrency} {
		raw := json.RawMessage(`[{"currency":"` + currency + `"}]`)
		if currency == "" {
			raw = json.RawMessage(`[{"currency":""}]`)
		}
		issues, rpcErr := parseSourceCurrencies(raw, [20]byte{1}, nil)
		require.Nil(t, rpcErr)
		require.Len(t, issues, 1)
		require.Equal(t, "XRP", issues[0].Currency)
		require.Equal(t, [20]byte{}, issues[0].Issuer)
	}
}

func TestParseSourceCurrenciesAcceptsHexAndZeroIssuers(t *testing.T) {
	const issuerHex = "B5F762798A53D543A014CAF8B297CFF8F2F937E8"
	wantIssuer := [20]byte{0xB5, 0xF7, 0x62, 0x79, 0x8A, 0x53, 0xD5, 0x43, 0xA0, 0x14, 0xCA, 0xF8, 0xB2, 0x97, 0xCF, 0xF8, 0xF2, 0xF9, 0x37, 0xE8}

	issues, rpcErr := parseSourceCurrencies(json.RawMessage(`[{"currency":"USD","issuer":"`+issuerHex+`"}]`), [20]byte{1}, nil)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.Equal(t, wantIssuer, issues[0].Issuer)

	issues, rpcErr = parseSourceCurrencies(json.RawMessage(`[{"currency":"USD","issuer":"0"}]`), [20]byte{1}, nil)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.Equal(t, [20]byte{1}, issues[0].Issuer)
}

func TestParseSourceCurrenciesTruncatesEmbeddedNUL(t *testing.T) {
	const issuerHex = "B5F762798A53D543A014CAF8B297CFF8F2F937E8"
	issues, rpcErr := parseSourceCurrencies(json.RawMessage(`[{"currency":"USD\u0000suffix","issuer":"`+issuerHex+`\u0000suffix"}]`), [20]byte{1}, nil)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.Equal(t, "USD", issues[0].Currency)

	issues, rpcErr = parseSourceCurrencies(json.RawMessage(`[{"mpt_issuance_id":"0\u0000suffix"}]`), [20]byte{1}, nil)
	require.Nil(t, rpcErr)
	require.Len(t, issues, 1)
	require.True(t, issues[0].IsMPT)
	require.Equal(t, [24]byte{}, issues[0].MPTID)
}
