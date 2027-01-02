package rpc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

// The WS path_find session must enforce the same post-parse amount guards as
// rippled's PathRequest::parseJson (and as the ripple_path_find RPC handler):
// a non-convert-all destination_amount must be > 0, send_max requires
// convert-all (destination_amount == -1), and a send_max must be > 0 unless it
// is itself -1.
func TestParseAndCreateSession_AmountGuards(t *testing.T) {
	const acct = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	params := func(dstAmt, sendMax string) json.RawMessage {
		s := `{"source_account":"` + acct + `","destination_account":"` + acct +
			`","destination_amount":` + dstAmt
		if sendMax != "" {
			s += `,"send_max":` + sendMax
		}
		return json.RawMessage(s + `}`)
	}

	reject := []struct {
		name    string
		dstAmt  string
		sendMax string
		token   string
	}{
		{"negative destination_amount", `"-5"`, "", "dstAmtMalformed"},
		{"zero destination_amount", `"0"`, "", "dstAmtMalformed"},
		{"send_max without convert-all", `"1000000"`, `"5"`, "dstAmtMalformed"},
		{"non-positive send_max with convert-all", `"-1"`, `"0"`, "sendMaxMalformed"},
	}
	for _, tt := range reject {
		t.Run(tt.name, func(t *testing.T) {
			_, rpcErr := ParseAndCreateSession(params(tt.dstAmt, tt.sendMax), nil)
			if rpcErr == nil || rpcErr.ErrorString != tt.token {
				t.Fatalf("got %v, want %s", rpcErr, tt.token)
			}
		})
	}

	accept := []struct {
		name    string
		dstAmt  string
		sendMax string
	}{
		{"positive destination_amount", `"1000000"`, ""},
		{"convert-all with positive send_max", `"-1"`, `"10"`},
	}
	for _, tt := range accept {
		t.Run(tt.name, func(t *testing.T) {
			session, rpcErr := ParseAndCreateSession(params(tt.dstAmt, tt.sendMax), nil)
			if rpcErr != nil {
				t.Fatalf("unexpected error: %v", rpcErr)
			}
			if session == nil {
				t.Fatal("want session, got nil")
			}
		})
	}
}

func TestParseAndCreateSession_MPTSourceWithSendMax(t *testing.T) {
	const holder = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const issuance = "00000004AE123A8556F3CF91154711376AFB0F894F832B3D"
	for _, tt := range []struct {
		name        string
		sourceAsset map[string]string
		wantError   string
	}{
		{"holder", map[string]string{"mpt_issuance_id": issuance}, ""},
		{"explicit issuer", map[string]string{"mpt_issuance_id": issuance, "issuer": holder}, "srcCurMalformed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{
				"source_account": holder, "destination_account": holder, "destination_amount": "-1",
				"send_max":          map[string]string{"mpt_issuance_id": issuance, "value": "10"},
				"source_currencies": []map[string]string{tt.sourceAsset},
			})
			require.NoError(t, err)
			session, rpcErr := ParseAndCreateSession(params, nil)
			if tt.wantError != "" {
				require.NotNil(t, rpcErr)
				require.Equal(t, tt.wantError, rpcErr.ErrorString)
				return
			}
			require.Nil(t, rpcErr)
			require.NotNil(t, session)
			require.Len(t, session.srcCurrencies, 1)
			require.True(t, session.srcCurrencies[0].IsMPT)
		})
	}
}

func TestParseAndCreateSession_MPTSourceCurrencyUsesIssuanceIssuer(t *testing.T) {
	var issuer, holder [20]byte
	issuer[19] = 1
	holder[19] = 2
	mptID := mptutil.EncodeID(keylet.MakeMPTID(1, issuer))
	params := json.RawMessage(`{"source_account":"` + state.EncodeAccountIDSafe(holder) +
		`","destination_account":"` + state.EncodeAccountIDSafe(holder) +
		`","destination_amount":"-1","send_max":{"mpt_issuance_id":"` + mptID +
		`","value":"10"},"source_currencies":[{"mpt_issuance_id":"` + mptID + `"}]}`)

	session, rpcErr := ParseAndCreateSession(params, nil)
	if rpcErr != nil {
		t.Fatalf("unexpected error: %v", rpcErr)
	}
	if session == nil || len(session.srcCurrencies) != 1 || !session.srcCurrencies[0].IsMPT || session.srcCurrencies[0].MPTID != keylet.MakeMPTID(1, issuer) {
		t.Fatalf("source currencies = %#v, want the matching MPT issuance", session)
	}
}

func TestParseAndCreateSession_MPTSourceIssuerIsCurrencyMalformed(t *testing.T) {
	var issuer, holder [20]byte
	issuer[19] = 1
	holder[19] = 2
	mptID := mptutil.EncodeID(keylet.MakeMPTID(1, issuer))
	params := json.RawMessage(`{"source_account":"` + state.EncodeAccountIDSafe(holder) +
		`","destination_account":"` + state.EncodeAccountIDSafe(holder) +
		`","destination_amount":"1000000","source_currencies":[{"mpt_issuance_id":"` + mptID +
		`","issuer":"` + state.EncodeAccountIDSafe(issuer) + `"}]}`)

	_, rpcErr := ParseAndCreateSession(params, nil)
	if rpcErr == nil || rpcErr.ErrorString != "srcCurMalformed" {
		t.Fatalf("MPT issuer error = %v, want srcCurMalformed", rpcErr)
	}
}

func TestParseAndCreateSession_DecodeErrorIsFixed(t *testing.T) {
	_, rpcErr := ParseAndCreateSession(json.RawMessage(`{"private":"decoder-detail"`), nil)
	if rpcErr == nil {
		t.Fatal("expected invalid parameters error")
	}
	if rpcErr.ErrorString != "invalidParams" || rpcErr.Message != "Invalid parameters." {
		t.Fatalf("error = %#v, want fixed invalidParams message", rpcErr)
	}
}

func TestParseAndCreateSession_Domain(t *testing.T) {
	const acct = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	const domain = "AB"
	base := `{"source_account":"` + acct + `","destination_account":"` + acct + `","destination_amount":"1000000"`

	params := func(value string) json.RawMessage {
		return json.RawMessage(base + `,"domain":` + value + `}`)
	}

	t.Run("absent is unrestricted", func(t *testing.T) {
		session, rpcErr := ParseAndCreateSession(json.RawMessage(base+`}`), nil)
		if rpcErr != nil {
			t.Fatalf("unexpected error: %v", rpcErr)
		}
		if session.domainID != nil {
			t.Fatalf("domainID = %v, want nil", session.domainID)
		}
	})

	for _, test := range []struct {
		name  string
		value string
		want  *[32]byte
	}{
		{name: `"0" uses zero-value uint256 exception`, value: `"0"`, want: &[32]byte{}},
		{name: "full hex domain", value: `"` + strings.Repeat(domain, 32) + `"`, want: func() *[32]byte {
			var id [32]byte
			for i := range id {
				id[i] = 0xab
			}
			return &id
		}()},
		{name: "NUL suffix is truncated", value: `"` + strings.Repeat(domain, 32) + `\u0000suffix"`, want: func() *[32]byte {
			var id [32]byte
			for i := range id {
				id[i] = 0xab
			}
			return &id
		}()},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, rpcErr := ParseAndCreateSession(params(test.value), nil)
			if rpcErr != nil {
				t.Fatalf("unexpected error: %v", rpcErr)
			}
			if session.domainID == nil {
				t.Fatal("domainID = nil")
			}
			if *session.domainID != *test.want {
				t.Fatalf("domainID = %x, want %x", session.domainID, test.want)
			}
		})
	}

	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "short hex", value: `"` + strings.Repeat("AB", 31) + `"`},
		{name: "long hex", value: `"` + strings.Repeat("AB", 33) + `"`},
		{name: "invalid hex", value: `"not-hex"`},
		{name: "number", value: `12345`},
		{name: "boolean", value: `true`},
		{name: "null", value: `null`},
		{name: "object", value: `{}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, rpcErr := ParseAndCreateSession(params(test.value), nil)
			if session != nil {
				t.Fatal("got session for malformed domain")
			}
			if rpcErr == nil {
				t.Fatal("expected domainMalformed error")
			}
			if rpcErr.Code != rpcerrors.RpcDOMAIN_MALFORMED || rpcErr.ErrorString != "domainMalformed" || rpcErr.Message != "Domain is malformed." {
				t.Fatalf("error = %#v, want rpcDOMAIN_MALFORMED/domainMalformed/Domain is malformed.", rpcErr)
			}
		})
	}
}

func TestParseAndCreateSessionTruncatesAccountAtEmbeddedNUL(t *testing.T) {
	const acct = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	params := json.RawMessage(`{"source_account":"` + acct + `\u0000suffix","destination_account":"` + acct + `","destination_amount":"1000"}`)
	session, rpcErr := ParseAndCreateSession(params, nil)
	if rpcErr != nil || session == nil {
		t.Fatalf("error = %v, session = %v, want account prefix to decode", rpcErr, session)
	}
	if session.srcAccountStr != acct {
		t.Fatalf("source account = %q, want %q", session.srcAccountStr, acct)
	}
}
