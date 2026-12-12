package nftoken

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestNFTTrustlineAuthorizationForIssuer(t *testing.T) {
	issuer := [20]byte{1}
	view := newMockView()
	require.Equal(t, ter.TecNO_ISSUER, checkNFTTrustlineAuthorized(view, issuer, "USD", issuer, tx.EngineConfig{}))

	root, err := state.SerializeAccountRoot(&state.AccountRoot{
		Account: state.EncodeAccountIDSafe(issuer),
		Flags:   state.LsfRequireAuth,
	})
	require.NoError(t, err)
	view.store[keylet.Account(issuer).Key] = root
	require.Equal(t, ter.TesSUCCESS, checkNFTTrustlineAuthorized(view, issuer, "USD", issuer, tx.EngineConfig{}))
}
