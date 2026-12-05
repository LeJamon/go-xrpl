package mpt

import (
	"bytes"
	"encoding/hex"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/stretchr/testify/require"
)

func TestConfidentialIssuanceKeyEpochs(t *testing.T) {
	issuer, holder := [20]byte{1}, [20]byte{2}
	id := keylet.MakeMPTID(3, issuer)
	k := keylet.MPTIssuance(id)
	original := bytes.Repeat([]byte{1}, 33)
	i := &state.MPTokenIssuanceData{Issuer: issuer, Sequence: 3, IssuerEncryptionKey: original, Flags: entry.LsfMPTCanHoldConfidentialBalance, ConfidentialOutstandingAmount: 1}
	view := &confidentialAuthorizeView{entries: map[[32]byte][]byte{}, rules: amendment.NewRulesBuilder().Enable(amendment.FeatureDynamicMPT).Enable(amendment.FeatureConfidentialMPTKeyRotation).Build()}
	ctx := &tx.ApplyContext{View: view, Config: tx.EngineConfig{Rules: view.rules}}
	s := NewMPTokenIssuanceSet(state.EncodeAccountIDSafe(issuer), hex.EncodeToString(id[:]))
	// Epoch zero predates the epoch fields on both objects.
	h := &state.MPTokenData{Account: holder, MPTokenIssuanceID: id, IssuerEncryptedBalance: []byte{1}}
	require.True(t, mirrorsCurrent(i, h))
	for n := uint32(1); n <= 2; n++ {
		key := bytes.Repeat([]byte{byte(n + 1)}, 33)
		s.IssuerEncryptionKey = new(hex.EncodeToString(key))
		raw, err := state.SerializeMPTokenIssuance(i)
		require.NoError(t, err)
		view.entries[k.Key] = raw
		require.Equal(t, ter.TesSUCCESS, s.Preclaim(view, ctx.Config))
		require.Equal(t, ter.TesSUCCESS, s.setIssuance(ctx, k, i, 0))
		i, err = state.ParseMPTokenIssuance(view.entries[k.Key])
		require.NoError(t, err)
		require.Equal(t, n, *i.IssuerKeyEpoch)
		require.Equal(t, original, i.InitialIssuerEncryptionKey)
		require.Equal(t, key, i.IssuerEncryptionKey)
		require.False(t, mirrorsCurrent(i, h))
		setMirrorsCurrent(i, h)
		hraw, err := state.SerializeMPToken(h)
		require.NoError(t, err)
		h, err = state.ParseMPToken(hraw)
		require.NoError(t, err)
		require.Equal(t, key, h.IssuerMirrorEncryptionKey)
		require.True(t, mirrorsCurrent(i, h))
		require.Equal(t, ter.TecDUPLICATE, s.Preclaim(view, ctx.Config))
	}
	i.IssuerKeyEpoch = new(uint32(math.MaxUint32))
	s.IssuerEncryptionKey = new(hex.EncodeToString(original))
	require.Equal(t, ter.TecNO_PERMISSION, s.checkEncryptionKeys(i, true))
}

func TestCancelConfidentialKeyRecovery(t *testing.T) {
	issuer, holder := [20]byte{1}, [20]byte{2}
	id := keylet.MakeMPTID(3, issuer)
	ik := keylet.MPTIssuance(id)
	hk := keylet.MPToken(ik.Key, holder)
	i, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{Issuer: issuer, Sequence: 3, Flags: entry.LsfMPTCanHoldConfidentialBalance})
	require.NoError(t, err)
	token := &state.MPTokenData{Account: holder, MPTokenIssuanceID: id, RecoveryKey: []byte{1}, HolderEncryptionKey: []byte{2}, ConfidentialBalanceSpending: []byte{3}, ConfidentialBalanceInbox: []byte{4}}
	raw, err := state.SerializeMPToken(token)
	require.NoError(t, err)
	view := &confidentialAuthorizeView{entries: map[[32]byte][]byte{ik.Key: i, hk.Key: raw}}
	c := ConfidentialMPTHolderKeyUpdate{BaseTx: *tx.NewBaseTx(tx.TypeConfidentialMPTHolderKeyUpdate, state.EncodeAccountIDSafe(holder)), MPTokenIssuanceID: hex.EncodeToString(id[:])}
	c.SetFlags(tfCancelRecovery)
	require.Equal(t, ter.TesSUCCESS, c.Preclaim(view, tx.EngineConfig{}))
	require.Equal(t, ter.TesSUCCESS, c.Apply(&tx.ApplyContext{View: view, AccountID: holder}))
	got, err := state.ParseMPToken(view.entries[hk.Key])
	require.NoError(t, err)
	require.Nil(t, got.RecoveryKey)
	require.Equal(t, token.HolderEncryptionKey, got.HolderEncryptionKey)
	require.Equal(t, token.ConfidentialBalanceSpending, got.ConfidentialBalanceSpending)
	require.Equal(t, token.ConfidentialBalanceInbox, got.ConfidentialBalanceInbox)
	require.Equal(t, ter.TecNO_PERMISSION, c.Preclaim(view, tx.EngineConfig{}))
}
