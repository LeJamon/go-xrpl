package mpt_test

import (
	"fmt"
	"math"
	"strconv"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/mpt"
	paybuilder "github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/stretchr/testify/require"
)

type mptPaymentConfig struct {
	v2, fixed, smallNumber bool
}

func (c mptPaymentConfig) String() string {
	return fmt.Sprintf("MPTokensV2=%v/fixCleanup3_5_0=%v/smallNumber=%v", c.v2, c.fixed, c.smallNumber)
}

func (c mptPaymentConfig) exact() bool {
	return c.v2 || c.fixed
}

func mptPaymentEnv(t *testing.T, c mptPaymentConfig) *jtx.TestEnv {
	t.Helper()
	env := jtx.NewTestEnv(t)
	for feature, enabled := range map[string]bool{
		"MPTokensV2":       c.v2,
		"fixCleanup3_5_0":  c.fixed,
		"SingleAssetVault": !c.smallNumber,
		"LendingProtocol":  !c.smallNumber,
	} {
		if enabled {
			env.EnableFeature(feature)
		} else {
			env.DisableFeature(feature)
		}
	}
	env.Close()
	return env
}

func transferFeeMPT(t *testing.T, env *jtx.TestEnv, transferFee uint16, maxAmount *uint64) (*mpt.MPTTester, *jtx.Account, *jtx.Account, *jtx.Account) {
	t.Helper()
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")
	token := mpt.NewMPTTester(t, env, alice, mpt.MPTInit{Holders: []*jtx.Account{bob, carol}})
	token.Create(mpt.CreateOpts{
		MaxAmt:      maxAmount,
		TransferFee: &transferFee,
		OwnerCount:  mpt.PtrUint32(1),
		HolderCount: mpt.PtrUint32(0),
		Flags:       mpt.TfMPTCanTransfer,
	})
	token.Authorize(mpt.AuthorizeOpts{Account: bob})
	token.Authorize(mpt.AuthorizeOpts{Account: carol})
	return token, alice, bob, carol
}

func mptPayment(token *mpt.MPTTester, src, dst *jtx.Account, amount, sendMax int64, partial bool) *paybuilder.PaymentBuilder {
	builder := paybuilder.PayIssued(src, dst, token.MPTAmount(amount)).SendMax(token.MPTAmount(sendMax))
	if partial {
		builder = builder.PartialPayment()
	}
	return builder
}

func TestMPTPaymentCleanup350PartialRounding(t *testing.T) {
	for _, c := range []mptPaymentConfig{
		{v2: true, fixed: true},
		{fixed: true},
		{},
		{fixed: true, smallNumber: true},
		{smallNumber: true},
	} {
		t.Run(c.String(), func(t *testing.T) {
			env := mptPaymentEnv(t, c)
			token, alice, bob, carol := transferFeeMPT(t, env, 10_000, nil)
			token.Pay(alice, bob, 780)

			jtx.RequireTxSuccess(t, env.Submit(mptPayment(token, bob, carol, 100, 90, true).Build()))

			want := int64(82)
			if c.exact() {
				want = 81
			}
			token.RequireMPTokenAmount(bob, 690)
			token.RequireMPTokenAmount(carol, want)
		})
	}
}

func TestMPTPaymentCleanup350DivideOverflow(t *testing.T) {
	maxAmount := uint64(math.MaxInt64)

	for _, c := range []mptPaymentConfig{{v2: true, fixed: true}, {fixed: true}, {}} {
		fixed := c.exact()
		t.Run(c.String(), func(t *testing.T) {
			t.Run("divide wraps to zero", func(t *testing.T) {
				const sendMax int64 = 184_472_974_760_317_629
				const delivered int64 = 184_467_440_737_095_516

				env := mptPaymentEnv(t, c)
				token, alice, bob, carol := transferFeeMPT(t, env, 3, &maxAmount)
				token.Pay(alice, bob, sendMax)

				result := env.Submit(mptPayment(token, bob, carol, sendMax, sendMax, true).Build())
				jtx.RequireTxSuccess(t, result)
				require.NotNil(t, result.Metadata)
				require.NotNil(t, result.Metadata.DeliveredAmount)
				if !fixed {
					token.RequireMPTokenAmount(bob, sendMax)
					token.RequireMPTokenAmount(carol, 0)
					require.Equal(t, uint64(sendMax), token.IssuanceOutstandingAmount())
					require.Equal(t, "0", result.Metadata.DeliveredAmount.Value())
					return
				}
				token.RequireMPTokenAmount(bob, 0)
				token.RequireMPTokenAmount(carol, delivered)
				require.Equal(t, uint64(delivered), token.IssuanceOutstandingAmount())
				require.Equal(t, strconv.FormatInt(delivered, 10), result.Metadata.DeliveredAmount.Value())
			})

			t.Run("divide overflows", func(t *testing.T) {
				const sendMax int64 = 200_000_000_000_000_000
				const delivered int64 = 199_994_000_179_994_600

				env := mptPaymentEnv(t, c)
				token, alice, bob, carol := transferFeeMPT(t, env, 3, &maxAmount)
				token.Pay(alice, bob, sendMax)

				result := env.Submit(mptPayment(token, bob, carol, sendMax, sendMax, true).Build())
				if !fixed {
					jtx.RequireTxFail(t, result, "tefEXCEPTION")
					token.RequireMPTokenAmount(bob, sendMax)
					token.RequireMPTokenAmount(carol, 0)
					require.Equal(t, uint64(sendMax), token.IssuanceOutstandingAmount())
					return
				}
				jtx.RequireTxSuccess(t, result)
				token.RequireMPTokenAmount(carol, delivered)
				token.RequireMPTokenAmount(bob, 0)
				require.Equal(t, uint64(delivered), token.IssuanceOutstandingAmount())
			})

			t.Run("cost overflows", func(t *testing.T) {
				env := mptPaymentEnv(t, c)
				token, alice, bob, carol := transferFeeMPT(t, env, 3, &maxAmount)
				token.Pay(alice, bob, 1_000)

				fullCode, partialCode := "tefEXCEPTION", "tefEXCEPTION"
				if fixed {
					fullCode, partialCode = jtx.TecPATH_PARTIAL, jtx.TesSUCCESS
				}
				result := env.Submit(mptPayment(token, bob, carol, math.MaxInt64, 1_000, false).Build())
				require.Equal(t, fullCode, result.Code)
				token.RequireMPTokenAmount(bob, 1_000)
				token.RequireMPTokenAmount(carol, 0)

				result = env.Submit(mptPayment(token, bob, carol, math.MaxInt64, 1_000, true).Build())
				require.Equal(t, partialCode, result.Code)
				if fixed {
					token.RequireMPTokenAmount(bob, 0)
					token.RequireMPTokenAmount(carol, 999)
				} else {
					token.RequireMPTokenAmount(bob, 1_000)
					token.RequireMPTokenAmount(carol, 0)
				}
			})

			if c.v2 || !c.fixed {
				return
			}
			t.Run("zero delivery fails", func(t *testing.T) {
				env := mptPaymentEnv(t, c)
				token, alice, bob, carol := transferFeeMPT(t, env, 3, nil)
				token.Pay(alice, bob, 10)

				result := env.Submit(mptPayment(token, bob, carol, 10, 1, true).Build())
				jtx.RequireTxClaimed(t, result, jtx.TecPATH_PARTIAL)
				token.RequireMPTokenAmount(bob, 10)
				token.RequireMPTokenAmount(carol, 0)
			})
		})
	}
}

func TestMPTPaymentCleanup350SendMax(t *testing.T) {
	const sendMax int64 = 122_354_741_735_175_090
	maxAmount := uint64(math.MaxInt64)

	for _, c := range []mptPaymentConfig{
		{fixed: true, smallNumber: true},
		{smallNumber: true},
		{v2: true, fixed: true, smallNumber: true},
		{v2: true, smallNumber: true},
		{v2: true, fixed: true},
		{fixed: true},
		{},
	} {
		t.Run(c.String(), func(t *testing.T) {
			env := mptPaymentEnv(t, c)
			token, alice, bob, carol := transferFeeMPT(t, env, 3, &maxAmount)
			token.Pay(alice, bob, sendMax+1_000)

			jtx.RequireTxSuccess(t, env.Submit(mptPayment(token, bob, carol, sendMax, sendMax, true).Build()))
			wantBob, wantCarol := int64(1_000), int64(122_351_071_203_038_998)
			if !c.exact() {
				wantCarol++
				if c.smallNumber {
					wantBob -= 10
				}
			}
			token.RequireMPTokenAmount(bob, wantBob)
			token.RequireMPTokenAmount(carol, wantCarol)
		})
	}
}

func TestMPTPaymentCleanup350FeeRoundedUp(t *testing.T) {
	for _, c := range []mptPaymentConfig{{v2: true, fixed: true}, {fixed: true}, {}} {
		t.Run(c.String(), func(t *testing.T) {
			env := mptPaymentEnv(t, c)
			token, alice, bob, carol := transferFeeMPT(t, env, 100, nil)
			token.Pay(alice, bob, 1_000)

			if !c.exact() {
				token.Pay(bob, carol, 50)
				token.RequireMPTokenAmount(carol, 50)
				return
			}
			token.Pay(bob, carol, 50, jtx.TecPATH_PARTIAL)
			token.PayWithFlags(bob, carol, 50, mpt.TfPartialPayment)
			token.RequireMPTokenAmount(carol, 49)
		})
	}
}
