package permissioneddex

import (
	"fmt"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/offer"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

const offerDomainHybrid uint32 = 0x00100000

func TestOfferCreateZeroDomainBeforeBody(t *testing.T) {
	maker, bank := jtx.NewAccount("od-maker"), jtx.NewAccount("od-bank")
	xrp, usd := tx.NewXRPAmount(10_000_000), bank.IOU("USD", 10)
	reserved := tx.NewIssuedAmountFromFloat64(10, "0000000000000000000000005852500000000000", bank.Address)
	const both = offer.OfferCreateFlagImmediateOrCancel | offer.OfferCreateFlagFillOrKill
	zero := new(uint32)
	profiles := []struct{ cleanup, mptV2 bool }{
		{false, false}, {false, true}, {true, false}, {true, true},
	}
	for _, tc := range []struct {
		name                 string
		gets, pays           tx.Amount
		expiration, sequence *uint32
		flags                uint32
		beforeCleanup        ter.Result
	}{
		{"expiration", xrp, usd, zero, nil, 0, ter.TemBAD_EXPIRATION},
		{"cancel sequence", xrp, usd, nil, zero, 0, ter.TemBAD_SEQUENCE},
		{"expiration and sequence", xrp, usd, zero, zero, 0, ter.TemBAD_EXPIRATION},
		{"two native amounts", xrp, xrp, nil, nil, 0, ter.TemBAD_OFFER},
		{"same issue", usd, usd, nil, nil, 0, ter.TemREDUNDANT},
		{"zero amount", tx.NewXRPAmount(0), usd, nil, nil, 0, ter.TemBAD_OFFER},
		{"IOC and FOK", xrp, usd, nil, nil, both, ter.TemINVALID_FLAG},
		{"flags and zero fields", xrp, usd, zero, zero, both, ter.TemINVALID_FLAG},
		{"reserved gets", reserved, xrp, nil, nil, 0, ter.TemBAD_CURRENCY},
		{"reserved pays", xrp, reserved, nil, nil, 0, ter.TemBAD_CURRENCY},
	} {
		for _, mode := range []uint32{0, offerDomainHybrid} {
			for _, profile := range profiles {
				name := fmt.Sprintf("%s/hybrid=%t/cleanup=%t/MPTokensV2=%t", tc.name, mode != 0, profile.cleanup, profile.mptV2)
				t.Run(name, func(t *testing.T) {
					env := jtx.NewTestEnv(t)
					if !profile.cleanup {
						env.DisableFeature("fixCleanup3_2_0")
					}
					if profile.mptV2 {
						env.EnableFeature("MPTokensV2")
					} else {
						env.DisableFeature("MPTokensV2")
					}
					env.Fund(maker, bank)
					env.Close()
					o := offer.NewOfferCreate(maker.Address, tc.gets, tc.pays)
					o.DomainID = &[32]byte{}
					o.Expiration, o.OfferSequence = tc.expiration, tc.sequence
					o.SetFlags(tc.flags | mode)
					want := tc.beforeCleanup
					if profile.cleanup {
						want = ter.TemMALFORMED
					}
					requireOfferDomainRejection(t, env, maker, o, want)
					err, ok := ter.AsResultError(o.Validate())
					require.True(t, ok)
					require.Equal(t, tc.beforeCleanup, err.Code)
				})
			}
		}
	}
}

func TestOfferCreateZeroDomainGates(t *testing.T) {
	zero, nonzero := &[32]byte{}, &[32]byte{31: 1}
	for _, tc := range []struct {
		name       string
		domain     *[32]byte
		flags      uint32
		expiration *uint32
		disable    string
		want       ter.Result
	}{
		{"isolated", zero, 0, nil, "", ter.TemMALFORMED},
		{"absent", nil, 0, new(uint32), "", ter.TemBAD_EXPIRATION},
		{"missing hybrid domain", nil, offerDomainHybrid, new(uint32), "", ter.TemINVALID_FLAG},
		{"nonzero", nonzero, 0, new(uint32), "", ter.TemBAD_EXPIRATION},
		{"nonzero hybrid", nonzero, offerDomainHybrid, new(uint32), "", ter.TemBAD_EXPIRATION},
		{"invalid flag", zero, 1, new(uint32), "", ter.TemINVALID_FLAG},
		{"unknown hybrid flag", zero, 1 | offerDomainHybrid, new(uint32), "", ter.TemINVALID_FLAG},
		{"disabled", zero, 0, new(uint32), "PermissionedDEX", ter.TemDISABLED},
		{"disabled before flags", zero, 1 | offerDomainHybrid, new(uint32), "PermissionedDEX", ter.TemDISABLED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			if tc.disable != "" {
				env.DisableFeature(tc.disable)
			}
			maker, bank := jtx.NewAccount("od-maker"), jtx.NewAccount("od-bank")
			env.Fund(maker, bank)
			env.Close()
			o := offer.NewOfferCreate(maker.Address, tx.NewXRPAmount(10_000_000), bank.IOU("USD", 10))
			o.DomainID = tc.domain
			o.Expiration = tc.expiration
			o.SetFlags(tc.flags)
			requireOfferDomainRejection(t, env, maker, o, tc.want)
		})
	}
}

func requireOfferDomainRejection(t *testing.T, env *jtx.TestEnv, maker *jtx.Account, o *offer.OfferCreate, want ter.Result) {
	t.Helper()
	balance, seq := env.Balance(maker), env.Seq(maker)
	result := env.SubmitSignedBinary(o)
	require.Equal(t, want.String(), result.Code)
	require.False(t, result.Applied)
	require.False(t, result.ApplyInvoked)
	require.Zero(t, result.Fee)
	require.Nil(t, result.Metadata)
	require.Equal(t, balance, env.Balance(maker))
	require.Equal(t, seq, env.Seq(maker))
	require.Zero(t, env.Ledger().TxCount())
	preflight := engine.NewEngineForLedger(env.Ledger(), tx.EngineConfig{Rules: env.Rules()})
	require.Equal(t, want, preflight.Preflight(o))
}
