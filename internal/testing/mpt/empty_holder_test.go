package mpt_test

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/mpt"
	mpttx "github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/LeJamon/go-xrpl/keylet"
)

func mptokenKeylet(t *testing.T, issuanceID string, holder *jtx.Account) keylet.Keylet {
	t.Helper()
	raw, err := hex.DecodeString(issuanceID)
	require.NoError(t, err)
	require.Len(t, raw, 24)
	return keylet.MPToken(keylet.MPTIssuance([24]byte(raw)).Key, holder.ID)
}

func TestMPTokenAuthorizePresentEmptyHolder(t *testing.T) {
	for _, test := range []struct {
		name       string
		present    bool
		zeroFunded bool
		wantCode   string
	}{
		{name: "present empty", present: true, wantCode: "tecNO_DST"},
		{name: "present empty zero account funded", present: true, zeroFunded: true, wantCode: "tecNO_PERMISSION"},
		{name: "absent", wantCode: "tesSUCCESS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			tester := mpt.NewMPTTester(t, env, alice, mpt.MPTInit{Holders: []*jtx.Account{bob}})
			tester.Create(mpt.CreateOpts{})
			if test.zeroFunded {
				env.InsertZeroAccount()
			}
			env.Close()
			before := env.AccountInfo(bob)

			authorize := mpttx.NewMPTokenAuthorize(bob.Address, tester.IssuanceID())
			if test.present {
				authorize.SetPresentFields(map[string]bool{"Holder": true})
			}
			result := env.SubmitSignedBinary(authorize)

			after := env.AccountInfo(bob)
			require.Equal(t, before.Sequence+1, after.Sequence)
			require.Equal(t, before.Balance-env.BaseFee(), after.Balance)
			tokenExists := env.LedgerEntryExists(mptokenKeylet(t, tester.IssuanceID(), bob))
			if test.wantCode != "tesSUCCESS" {
				jtx.RequireTxClaimed(t, result, test.wantCode)
				require.False(t, tokenExists)
				require.Equal(t, before.OwnerCount, after.OwnerCount)
				return
			}
			jtx.RequireTxSuccess(t, result)
			require.True(t, tokenExists)
			require.Equal(t, before.OwnerCount+1, after.OwnerCount)
		})
	}
}
