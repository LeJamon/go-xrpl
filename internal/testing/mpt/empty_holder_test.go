package mpt_test

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/mpt"
	mpttx "github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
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

func TestMPTokenIssuanceSetPresentEmptyHolder(t *testing.T) {
	metadata := "AB"
	for _, test := range []struct {
		name       string
		present    bool
		zeroFunded bool
		metadata   *string
		wantCode   string
		wantLocked bool
	}{
		{name: "lock present empty", present: true, wantCode: "tecNO_DST"},
		{name: "lock present empty zero account funded", present: true, zeroFunded: true, wantCode: "tecOBJECT_NOT_FOUND"},
		{name: "lock absent", wantCode: "tesSUCCESS", wantLocked: true},
		{name: "mutate present empty", present: true, metadata: &metadata, wantCode: "temMALFORMED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			bob := jtx.NewAccount("bob")
			tester := mpt.NewMPTTester(t, env, alice, mpt.MPTInit{Holders: []*jtx.Account{bob}})
			tester.Create(mpt.CreateOpts{Flags: mpt.TfMPTCanLock})
			tester.Authorize(mpt.AuthorizeOpts{Account: bob})
			if test.zeroFunded {
				env.InsertZeroAccount()
			}
			env.Close()
			before := env.AccountInfo(alice)

			set := mpttx.NewMPTokenIssuanceSet(alice.Address, tester.IssuanceID())
			if test.metadata != nil {
				set.MPTokenMetadata = test.metadata
			} else {
				set.SetFlags(mpttx.MPTokenIssuanceSetFlagLock)
			}
			if test.present {
				set.SetPresentFields(map[string]bool{"Holder": true})
			}
			result := env.SubmitSignedBinary(set)

			after := env.AccountInfo(alice)
			wantFlags := mpt.TfMPTCanLock
			if test.wantLocked {
				wantFlags |= entry.LsfMPTLocked
			}
			tester.CheckIssuanceFlags(wantFlags)
			switch test.wantCode {
			case "tesSUCCESS":
				jtx.RequireTxSuccess(t, result)
			case "temMALFORMED":
				jtx.RequireTxFail(t, result, test.wantCode)
				require.Equal(t, before.Sequence, after.Sequence)
				require.Equal(t, before.Balance, after.Balance)
				return
			default:
				jtx.RequireTxClaimed(t, result, test.wantCode)
			}
			require.Equal(t, before.Sequence+1, after.Sequence)
			require.Equal(t, before.Balance-env.BaseFee(), after.Balance)
		})
	}
}
