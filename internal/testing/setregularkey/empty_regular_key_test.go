package setregularkey_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx/signerlist"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestSetRegularKeyPresentEmptyStoresDefaultAccount(t *testing.T) {
	for _, test := range []struct {
		name          string
		present       bool
		masterOff     bool
		wantCode      string
		wantClaimed   bool
		wantKeyBefore bool
		wantKey       string
	}{
		{name: "present empty", present: true, wantCode: "tesSUCCESS", wantKey: protocol.ZeroAccount},
		{name: "present empty master disabled", present: true, masterOff: true, wantCode: "tesSUCCESS", wantKeyBefore: true, wantKey: protocol.ZeroAccount},
		{name: "absent", wantCode: "tesSUCCESS", wantKeyBefore: true},
		{name: "absent master disabled", masterOff: true, wantCode: "tecNO_ALTERNATIVE_KEY", wantClaimed: true, wantKeyBefore: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			rk := jtx.NewAccount("rk")
			env.Fund(alice, rk)
			env.Close()
			signer := alice
			if test.wantKeyBefore {
				env.SetRegularKey(alice, rk)
				env.Close()
				signer = rk
			}
			if test.masterOff {
				env.DisableMasterKey(alice)
				env.Close()
			}
			before := env.AccountInfo(alice)

			setKey := signerlist.NewSetRegularKey(alice.Address)
			setKey.Fee = strconv.FormatUint(env.BaseFee(), 10)
			if test.present {
				setKey.SetPresentFields(map[string]bool{"RegularKey": true})
			}
			result := env.SubmitSignedBinaryWith(setKey, signer)

			after := env.AccountInfo(alice)
			require.Equal(t, before.Sequence+1, after.Sequence)
			require.Equal(t, before.Balance-env.BaseFee(), after.Balance)
			if test.wantClaimed {
				jtx.RequireTxClaimed(t, result, test.wantCode)
				require.Equal(t, rk.Address, after.RegularKey)
				return
			}
			jtx.RequireTxSuccess(t, result)
			require.Equal(t, test.wantKey, after.RegularKey)
		})
	}
}
