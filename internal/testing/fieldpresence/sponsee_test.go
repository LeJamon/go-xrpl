package fieldpresence_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	sponsortx "github.com/LeJamon/go-xrpl/internal/tx/sponsor"
)

func TestSponsorshipTransferPresentEmptySponsee(t *testing.T) {
	for _, test := range []struct {
		name     string
		create   bool
		present  bool
		wantCode string
		claimed  bool
	}{
		{name: "end present empty", present: true, wantCode: "terNO_ACCOUNT"},
		{name: "end absent", wantCode: "tecNO_PERMISSION", claimed: true},
		{name: "create present empty", create: true, present: true, wantCode: "temMALFORMED"},
		{name: "create absent", create: true, wantCode: "terNO_PERMISSION"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("sponsee-alice")
			bob := jtx.NewAccount("sponsee-bob")
			env.Fund(alice, bob)
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

			transfer := sponsortx.NewSponsorshipTransfer(alice.Address)
			if test.create {
				transfer.SetFlags(sponsortx.SponsorshipTransferFlagCreate)
				transfer.ObjectID = strings.Repeat("AB", 32)
				flags := txcore.SpfSponsorReserve
				transfer.Sponsor = bob.Address
				transfer.SponsorFlags = &flags
			} else {
				transfer.SetFlags(sponsortx.SponsorshipTransferFlagEnd)
			}
			if test.present {
				transfer.SetPresentFields(map[string]bool{"Sponsee": true})
			}
			result := env.SubmitSignedBinary(transfer)

			if test.claimed {
				jtx.RequireTxClaimed(t, result, test.wantCode)
				require.Equal(t, beforeSequence+1, env.Seq(alice))
				require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(alice))
				return
			}
			jtx.RequireTxFail(t, result, test.wantCode)
			require.Equal(t, beforeSequence, env.Seq(alice))
			require.Equal(t, beforeBalance, env.Balance(alice))
		})
	}
}

func TestSponsorshipSetPresentEmptyPartyIsZeroAccount(t *testing.T) {
	for _, field := range []string{"Sponsee", "CounterpartySponsor"} {
		t.Run(field, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("sponsorship-alice")
			env.Fund(alice)
			env.Close()
			beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

			set := sponsortx.NewSponsorshipSet(alice.Address)
			if field == "Sponsee" {
				fee := txcore.NewXRPAmount(1)
				set.FeeAmountDelta = &fee
			} else {
				set.SetFlags(sponsortx.SponsorshipSetFlagDelete)
			}
			set.SetPresentFields(map[string]bool{field: true})
			result := env.SubmitSignedBinary(set)

			jtx.RequireTxClaimed(t, result, "tecNO_DST")
			require.Equal(t, beforeSequence+1, env.Seq(alice))
			require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(alice))
			require.Equal(t, uint32(0), env.OwnerCount(alice))
		})
	}
}
