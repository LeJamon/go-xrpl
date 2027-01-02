// Package paychan contains integration tests for payment channel behavior.
// Tests ported from rippled's PayChan_test.cpp for 100% parity.
package paychan

import (
	"encoding/hex"
	"fmt"
	"math"
	"testing"
	"time"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/testing/accountset"
	"github.com/LeJamon/go-xrpl/internal/testing/credential"
	"github.com/LeJamon/go-xrpl/internal/testing/depositpreauth"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/stretchr/testify/require"
)

func TestPayChan_ZeroExpirationIsPresent(t *testing.T) {
	const closeTime = uint32(631_154_000)
	for _, fixOn := range []bool{false, true} {
		for _, setBy := range []string{"claim", "fund"} {
			for _, closedBy := range []string{"claim", "fund"} {
				t.Run(fmt.Sprintf("fixOn=%v/setBy=%s/closedBy=%s", fixOn, setBy, closedBy), func(t *testing.T) {
					env := jtx.NewTestEnv(t)
					if !fixOn {
						env.DisableFeature("fixCleanup3_2_0")
					}
					alice, bob := jtx.NewAccount("alice"), jtx.NewAccount("bob")
					env.FundAmount(alice, uint64(jtx.XRP(10000)))
					env.FundAmount(bob, uint64(jtx.XRP(10000)))
					env.Close()
					channel := chanKeylet(alice, bob, env.Seq(alice))
					id := hex.EncodeToString(channel.Key[:])
					jtx.RequireTxSuccess(t, env.Submit(
						ChannelCreate(alice, bob, xrp(1000), math.MaxUint32-closeTime+1, alice.PublicKeyHex()).Build()))
					env.Close()
					env.CloseToParentCloseTime(closeTime)

					wantExpiration := uint32(0)
					if fixOn {
						wantExpiration = math.MaxUint32
					}
					txs := map[string]tx.Transaction{
						"claim": ChannelClaim(alice, id).Close().Build(),
						"fund":  ChannelFund(alice, id, xrp(1)).ExpirationRipple(wantExpiration).Build(),
					}
					jtx.RequireTxSuccess(t, env.Submit(txs[setBy]))
					expiration, present := chanExpiration(env, channel)
					require.True(t, present)
					require.Equal(t, wantExpiration, expiration)

					txs = map[string]tx.Transaction{
						"claim": ChannelClaim(bob, id).Build(),
						"fund":  ChannelFund(alice, id, xrp(1)).Build(),
					}
					jtx.RequireTxSuccess(t, env.Submit(txs[closedBy]))
					require.Equal(t, fixOn, chanExists(env, channel))
				})
			}
		}
	}
}

// TestPayChan_FixCleanup3_2_0 exercises the fixCleanup3_2_0-gated PaymentChannel
// changes in both amendment states: apply-time signature/expiration failures
// become tecNO_PERMISSION, and a zero Channel is rejected at preflight.
func TestPayChan_FixCleanup3_2_0(t *testing.T) {
	setup := func(t *testing.T, fixOn bool) (*jtx.TestEnv, *jtx.Account, *jtx.Account, string) {
		env := jtx.NewTestEnv(t)
		if !fixOn {
			env.DisableFeature("fixCleanup3_2_0")
		}
		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.Close()
		pk := alice.PublicKeyHex()
		chanK := chanKeylet(alice, bob, env.Seq(alice))
		res := env.Submit(ChannelCreate(alice, bob, xrp(1000), 3600, pk).Build())
		jtx.RequireTxSuccess(t, res)
		env.Close()
		return env, alice, bob, hex.EncodeToString(chanK.Key[:])
	}

	const zeroChannel = "0000000000000000000000000000000000000000000000000000000000000000"

	t.Run("ZeroChannel", func(t *testing.T) {
		for _, fixOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("fixOn=%v", fixOn), func(t *testing.T) {
				env, _, bob, _ := setup(t, fixOn)
				resClaim := env.Submit(ChannelClaim(bob, zeroChannel).Build())
				resFund := env.Submit(ChannelFund(bob, zeroChannel, xrp(100)).Build())
				if fixOn {
					require.Equal(t, "temMALFORMED", resClaim.Code)
					require.Equal(t, "temMALFORMED", resFund.Code)
				} else {
					require.NotEqual(t, "temMALFORMED", resClaim.Code)
					require.NotEqual(t, "temMALFORMED", resFund.Code)
				}
			})
		}
	})

	t.Run("DestClaimNoSignature", func(t *testing.T) {
		for _, fixOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("fixOn=%v", fixOn), func(t *testing.T) {
				env, _, bob, chanIDHex := setup(t, fixOn)
				res := env.Submit(ChannelClaim(bob, chanIDHex).Balance(xrp(100)).Amount(xrp(100)).Build())
				if fixOn {
					require.Equal(t, "tecNO_PERMISSION", res.Code)
				} else {
					require.Equal(t, "temBAD_SIGNATURE", res.Code)
				}
			})
		}
	})

	t.Run("BadSigner", func(t *testing.T) {
		for _, fixOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("fixOn=%v", fixOn), func(t *testing.T) {
				env, _, bob, chanIDHex := setup(t, fixOn)
				sig := signClaimAuth(bob, chanIDHex, uint64(xrp(100)))
				res := env.Submit(ChannelClaim(bob, chanIDHex).Balance(xrp(100)).Amount(xrp(100)).
					Signature(sig).PublicKey(bob.PublicKeyHex()).Build())
				if fixOn {
					require.Equal(t, "tecNO_PERMISSION", res.Code)
				} else {
					require.Equal(t, "temBAD_SIGNER", res.Code)
				}
			})
		}
	})

	t.Run("InvalidStoredKey", func(t *testing.T) {
		env, alice, bob, channelID := setup(t, true)
		id, err := hex.DecodeString(channelID)
		require.NoError(t, err)
		key := keylet.PayChannelByID([32]byte(id))
		fields := chanSLEFields(t, env, key)
		fields["PublicKey"] = "00"
		data, err := binarycodec.EncodeDecodedFields(fields)
		require.NoError(t, err)
		require.NoError(t, env.Ledger().Update(key, data))

		amount := xrp(100)
		sig := signClaimAuth(alice, channelID, uint64(amount))
		result := env.Submit(ChannelClaim(bob, channelID).Balance(amount).Amount(amount).
			Signature(sig).PublicKey(alice.PublicKeyHex()).Build())
		require.Equal(t, "tefBAD_LEDGER", result.Code)
	})

	t.Run("FundBadExpiration", func(t *testing.T) {
		for _, fixOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("fixOn=%v", fixOn), func(t *testing.T) {
				env, alice, _, chanIDHex := setup(t, fixOn)
				closeTime := ToRippleTime(env.Now())
				minExpiration := closeTime + 3600
				jtx.RequireTxSuccess(t, env.Submit(ChannelClaim(alice, chanIDHex).Close().Build()))
				res := env.Submit(ChannelFund(alice, chanIDHex, drops(1_000_000)).
					ExpirationRipple(minExpiration - 50).Build())
				if fixOn {
					require.Equal(t, "tecNO_PERMISSION", res.Code)
				} else {
					require.Equal(t, "temBAD_EXPIRATION", res.Code)
				}
			})
		}
	})
}

// TestPayChan_Simple tests basic payment channel creation and operations.
// From rippled: PayChan_test::testSimple
func TestPayChan_Simple(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(100)
	createSeq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, createSeq)

	result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	require.Equal(t, uint64(0), chanBalance(env, chanK), "channelBalance should be 0")
	require.Equal(t, uint64(xrp(1000)), chanAmount(env, chanK), "channelAmount should be 1000 XRP")

	// Fund the channel
	{
		chanIDHex := hex.EncodeToString(chanK.Key[:])
		preAlice := env.Balance(alice)
		result := env.Submit(ChannelFund(alice, chanIDHex, xrp(1000)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.Equal(t, preAlice-uint64(xrp(1000))-10, env.Balance(alice))
	}

	chanBal := chanBalance(env, chanK)
	chanAmt := chanAmount(env, chanK)
	require.Equal(t, uint64(0), chanBal)
	require.Equal(t, uint64(xrp(2000)), chanAmt)

	chanIDHex := hex.EncodeToString(chanK.Key[:])

	// Bad amounts (negative amounts)
	// Note: IOU amounts tested via direct tx construction in rippled;
	// the Go builder only accepts drops so we test negative amounts here.
	submitExpect(t, env, ChannelCreate(alice, bob, -xrp(1000), settleDelay, pk).Build(), "temBAD_AMOUNT")
	submitExpect(t, env, ChannelFund(alice, chanIDHex, -xrp(1000)).Build(), "temBAD_AMOUNT")

	// Invalid destination
	noAccount := jtx.NewAccount("noAccount")
	submitExpect(t, env, ChannelCreate(alice, noAccount, xrp(1000), settleDelay, pk).Build(), "tecNO_DST")

	// Can't create channel to same account
	submitExpect(t, env, ChannelCreate(alice, alice, xrp(1000), settleDelay, pk).Build(), "temDST_IS_SRC")

	// Invalid channel (fund non-existent channel). Uses a non-zero absent
	// channel ID: a zero channel is rejected earlier as temMALFORMED under
	// fixCleanup3_2_0 (covered by TestPayChan_ZeroChannel).
	submitExpect(t, env, ChannelFund(alice, "1111111111111111111111111111111111111111111111111111111111111111", xrp(1000)).Build(), "tecNO_ENTRY")

	// Not enough funds
	submitExpect(t, env, ChannelCreate(alice, bob, xrp(10000), settleDelay, pk).Build(), "tecUNFUNDED")

	// No signature claim with bad amounts (negative and non-xrp)
	// We test the no-sig claim temBAD_AMOUNT cases
	{
		negXRP := drops(-100_000_000)
		posXRP := drops(100_000_000)

		// neg balance, neg amount
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).Balance(negXRP).Amount(negXRP).Build(), "temBAD_AMOUNT")
		// pos balance, neg amount
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).Balance(posXRP).Amount(negXRP).Build(), "temBAD_AMOUNT")
		// neg balance, pos amount
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).Balance(negXRP).Amount(posXRP).Build(), "temBAD_AMOUNT")
	}

	// No signature claim more than authorized (reqBal > authAmt)
	{
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal - xrp(100)
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).Balance(reqBal).Amount(authAmt).Build(), "temBAD_AMOUNT")
	}

	// No signature needed since the owner is claiming
	{
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal + xrp(100)

		result := env.Submit(ChannelClaim(alice, chanIDHex).Balance(reqBal).Amount(authAmt).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob+uint64(delta), env.Balance(bob))
		chanBal = uint64(reqBal)
	}

	// Claim with signature
	{
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal + xrp(100)

		sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))

		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob+uint64(delta)-10, env.Balance(bob))
		chanBal = uint64(reqBal)

		// Claim again same amount
		preBob = env.Balance(bob)
		result = env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Signature(sig).PublicKey(pk).Build())
		require.Equal(t, "tecUNFUNDED_PAYMENT", result.Code)
		env.Close()

		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob-10, env.Balance(bob))
	}

	// Try to claim more than authorized
	{
		preBob := env.Balance(bob)
		authAmt := int64(chanBal) + xrp(500)
		reqAmt := authAmt + 1 // 1 drop more than authorized

		sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))

		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqAmt).Amount(authAmt).
			Signature(sig).PublicKey(pk).Build())
		require.Equal(t, "temBAD_AMOUNT", result.Code)

		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob, env.Balance(bob))
	}

	// Dst tries to fund the channel
	{
		result := env.Submit(ChannelFund(bob, chanIDHex, xrp(1000)).Build())
		require.Equal(t, "tecNO_PERMISSION", result.Code)

		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
	}

	// Wrong signing key
	{
		sig := signClaimAuth(bob, chanIDHex, uint64(xrp(1500)))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(xrp(1500)).Amount(xrp(1500)).
			Signature(sig).PublicKey(bob.PublicKeyHex()).Build())
		require.Equal(t, "tecNO_PERMISSION", result.Code)

		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
	}

	// Bad signature
	{
		sig := signClaimAuth(bob, chanIDHex, uint64(xrp(1500)))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(xrp(1500)).Amount(xrp(1500)).
			Signature(sig).PublicKey(pk).Build())
		require.Equal(t, "temBAD_SIGNATURE", result.Code)

		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
	}

	// Dst closes channel
	{
		preAlice := env.Balance(alice)
		preBob := env.Balance(bob)

		result := env.Submit(ChannelClaim(bob, chanIDHex).Close().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.False(t, chanExists(env, chanK))
		delta := chanAmt - chanBal
		require.Equal(t, preAlice+delta, env.Balance(alice))
		require.Equal(t, preBob-10, env.Balance(bob))
	}
}

// TestPayChan_DisallowIncoming tests the DisallowIncoming flag.
// From rippled: PayChan_test::testDisallowIncoming
func TestPayChan_DisallowIncoming(t *testing.T) {
	t.Run("MainFlow", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		cho := jtx.NewAccount("cho")

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.FundAmount(cho, uint64(jtx.XRP(10000)))
		env.Close()

		pk := alice.PublicKeyHex()
		settleDelay := uint32(100)

		// Set flag on bob only
		env.EnableDisallowIncomingPayChan(bob)
		env.Close()

		// Channel creation from alice to bob is disallowed
		{
			seq := env.Seq(alice)
			chanK := chanKeylet(alice, bob, seq)
			submitExpect(t, env, ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build(), "tecNO_PERMISSION")
			require.False(t, chanExists(env, chanK))
		}

		// Set flag on alice also
		env.EnableDisallowIncomingPayChan(alice)
		env.Close()

		// Channel creation from bob to alice is now disallowed
		{
			seq := env.Seq(bob)
			chanK := chanKeylet(bob, alice, seq)
			submitExpect(t, env, ChannelCreate(bob, alice, xrp(1000), settleDelay, pk).Build(), "tecNO_PERMISSION")
			require.False(t, chanExists(env, chanK))
		}

		// Remove flag from bob
		env.DisableDisallowIncomingPayChan(bob)
		env.Close()

		// Now the channel from alice to bob can exist
		{
			seq := env.Seq(alice)
			chanK := chanKeylet(alice, bob, seq)
			result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()
			require.True(t, chanExists(env, chanK))
		}

		// A channel from cho to alice isn't allowed
		{
			seq := env.Seq(cho)
			chanK := chanKeylet(cho, alice, seq)
			submitExpect(t, env, ChannelCreate(cho, alice, xrp(1000), settleDelay, pk).Build(), "tecNO_PERMISSION")
			require.False(t, chanExists(env, chanK))
		}

		// Remove flag from alice
		env.DisableDisallowIncomingPayChan(alice)
		env.Close()

		// Now a channel from cho to alice is allowed
		{
			seq := env.Seq(cho)
			chanK := chanKeylet(cho, alice, seq)
			result := env.Submit(ChannelCreate(cho, alice, xrp(1000), settleDelay, pk).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()
			require.True(t, chanExists(env, chanK))
		}
	})
}

// TestPayChan_CancelAfter tests the CancelAfter field behavior.
// From rippled: PayChan_test::testCancelAfter
func TestPayChan_CancelAfter(t *testing.T) {
	// If dst claims after cancel after, channel closes
	t.Run("DstClaimAfterCancelAfter", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.Close()

		pk := alice.PublicKeyHex()
		settleDelay := uint32(100)
		cancelAfterTime := ToRippleTime(env.Now()) + 3600

		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		chanIDHex := hex.EncodeToString(chanK.Key[:])
		channelFunds := xrp(1000)

		result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).
			CancelAfterRipple(cancelAfterTime).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.True(t, chanExists(env, chanK))

		// Advance past cancelAfter
		env.AdvanceTime(3601 * time.Second)
		env.Close()

		// dst claims after cancelAfter → channel auto-closes
		chanBal := chanBalance(env, chanK)
		chanAmt := chanAmount(env, chanK)
		preAlice := env.Balance(alice)
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal + xrp(100)
		_ = chanAmt

		sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))
		result = env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.False(t, chanExists(env, chanK))
		require.Equal(t, preBob-10, env.Balance(bob))
		require.Equal(t, preAlice+uint64(channelFunds), env.Balance(alice))
	})

	// Third party can close after cancel after
	t.Run("ThirdPartyCloseAfterCancelAfter", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		carol := jtx.NewAccount("carol")

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.FundAmount(carol, uint64(jtx.XRP(10000)))
		env.Close()

		pk := alice.PublicKeyHex()
		settleDelay := uint32(100)
		cancelAfterTime := ToRippleTime(env.Now()) + 3600
		channelFunds := xrp(1000)

		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		chanIDHex := hex.EncodeToString(chanK.Key[:])

		result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).
			CancelAfterRipple(cancelAfterTime).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.True(t, chanExists(env, chanK))

		// Third party close before cancelAfter
		submitExpect(t, env, ChannelClaim(carol, chanIDHex).Close().Build(), "tecNO_PERMISSION")
		require.True(t, chanExists(env, chanK))

		// Advance past cancelAfter
		env.AdvanceTime(3601 * time.Second)
		env.Close()

		// Third party close after cancelAfter → succeeds
		preAlice := env.Balance(alice)
		result = env.Submit(ChannelClaim(carol, chanIDHex).Close().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.False(t, chanExists(env, chanK))
		require.Equal(t, preAlice+uint64(channelFunds), env.Balance(alice))
	})

	// fixPayChanCancelAfter: CancelAfter should be greater than close time
	t.Run("FixPayChanCancelAfter_LessThan", func(t *testing.T) {
		for _, withFix := range []bool{true, false} {
			label := "WithFix"
			if !withFix {
				label = "WithoutFix"
			}
			t.Run(label, func(t *testing.T) {
				env := jtx.NewTestEnv(t)
				if !withFix {
					env.DisableFeature("fixPayChanCancelAfter")
				}

				alice := jtx.NewAccount("alice")
				bob := jtx.NewAccount("bob")
				env.FundAmount(alice, uint64(jtx.XRP(10000)))
				env.FundAmount(bob, uint64(jtx.XRP(10000)))
				env.Close()

				pk := alice.PublicKeyHex()
				settleDelay := uint32(100)
				channelFunds := xrp(1000)
				// CancelAfter < parentCloseTime
				cancelAfterTime := ToRippleTime(env.Now()) - 1

				expectedCode := "tesSUCCESS"
				if withFix {
					expectedCode = "tecEXPIRED"
				}
				submitExpect(t, env, ChannelCreate(alice, bob, channelFunds, settleDelay, pk).
					CancelAfterRipple(cancelAfterTime).Build(), expectedCode)
			})
		}
	})

	// fixPayChanCancelAfter: CancelAfter can be equal to the close time
	t.Run("FixPayChanCancelAfter_Equal", func(t *testing.T) {
		for _, withFix := range []bool{true, false} {
			label := "WithFix"
			if !withFix {
				label = "WithoutFix"
			}
			t.Run(label, func(t *testing.T) {
				env := jtx.NewTestEnv(t)
				if !withFix {
					env.DisableFeature("fixPayChanCancelAfter")
				}

				alice := jtx.NewAccount("alice")
				bob := jtx.NewAccount("bob")
				env.FundAmount(alice, uint64(jtx.XRP(10000)))
				env.FundAmount(bob, uint64(jtx.XRP(10000)))
				env.Close()

				pk := alice.PublicKeyHex()
				settleDelay := uint32(100)
				channelFunds := xrp(1000)
				// CancelAfter == parentCloseTime
				cancelAfterTime := ToRippleTime(env.Now())

				result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).
					CancelAfterRipple(cancelAfterTime).Build())
				jtx.RequireTxSuccess(t, result)
			})
		}
	})

	// A zero CancelAfter is rejected with fixPayChanCancelAfter. Without it the
	// channel stores CancelAfter as present-zero, so the next Fund closes it.
	t.Run("FixPayChanCancelAfter_Zero", func(t *testing.T) {
		for _, withFix := range []bool{true, false} {
			label := "WithFix"
			if !withFix {
				label = "WithoutFix"
			}
			t.Run(label, func(t *testing.T) {
				env := jtx.NewTestEnv(t)
				if !withFix {
					env.DisableFeature("fixPayChanCancelAfter")
				}

				alice := jtx.NewAccount("alice")
				bob := jtx.NewAccount("bob")
				env.FundAmount(alice, uint64(jtx.XRP(10000)))
				env.FundAmount(bob, uint64(jtx.XRP(10000)))
				env.Close()

				chanK := chanKeylet(alice, bob, env.Seq(alice))
				create := ChannelCreate(alice, bob, xrp(1000), 100, alice.PublicKeyHex()).
					CancelAfterRipple(0).Build()
				if withFix {
					submitExpect(t, env, create, "tecEXPIRED")
					require.False(t, chanExists(env, chanK))
					return
				}
				jtx.RequireTxSuccess(t, env.Submit(create))
				env.Close()

				cancelAfter, present := chanCancelAfter(env, chanK)
				require.True(t, present)
				require.Zero(t, cancelAfter)

				preAlice := env.Balance(alice)
				result := env.Submit(ChannelFund(alice, hex.EncodeToString(chanK.Key[:]), xrp(1000)).Build())
				jtx.RequireTxSuccess(t, result)
				env.Close()
				require.False(t, chanExists(env, chanK))
				require.Equal(t, preAlice+uint64(xrp(1000))-env.BaseFee(), env.Balance(alice))
			})
		}
	})
}

// TestPayChan_SettleDelay tests the settle delay behavior.
// From rippled: PayChan_test::testSettleDelay
func TestPayChan_SettleDelay(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(3600)
	channelFunds := xrp(1000)

	// Compute settle timepoint before creating channel
	settleTimepoint := env.Now().Add(time.Duration(settleDelay) * time.Second)

	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK))

	// Owner closes, will close after settleDelay
	result = env.Submit(ChannelClaim(alice, chanIDHex).Close().Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK))

	// Advance to half of settle delay — receiver can still claim
	halfSettle := settleTimepoint.Add(-time.Duration(settleDelay/2) * time.Second)
	env.SetTime(halfSettle)
	env.Close()
	{
		chanBal := chanBalance(env, chanK)
		chanAmt := chanAmount(env, chanK)
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal + xrp(100)
		require.LessOrEqual(t, uint64(reqBal), chanAmt)

		sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob+uint64(delta)-10, env.Balance(bob))
	}

	// Advance past settle time — channel will close. fixCleanup3_2_0 makes the
	// expiry comparison strict (parentCloseTime > expiration), so advance a full
	// settle delay beyond to land strictly past the channel's expiration.
	env.SetTime(settleTimepoint.Add(time.Duration(settleDelay) * time.Second))
	env.Close()
	{
		chanBal := chanBalance(env, chanK)
		chanAmt := chanAmount(env, chanK)
		preAlice := env.Balance(alice)
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal + xrp(100)
		require.LessOrEqual(t, uint64(reqBal), chanAmt)

		sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.False(t, chanExists(env, chanK))
		require.Equal(t, preAlice+(chanAmt-chanBal), env.Balance(alice))
		require.Equal(t, preBob-10, env.Balance(bob))
	}
}

// TestPayChan_Expiration tests the Expiration field behavior.
// From rippled: PayChan_test::testExpiration
func TestPayChan_Expiration(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.FundAmount(carol, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(3600)
	// Capture closeTime before create for CancelAfter (must be in the future)
	preCloseTime := ToRippleTime(env.Now())
	cancelAfterTime := preCloseTime + 7200
	channelFunds := xrp(1000)

	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).
		CancelAfterRipple(cancelAfterTime).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK))

	// No expiration initially
	_, hasExp := chanExpiration(env, chanK)
	require.False(t, hasExp, "channel should not have expiration initially")

	// In rippled, all these operations happen in the same ledger with same parentCloseTime.
	// We capture closeTime right before the operations to match.
	closeTime := ToRippleTime(env.Now())
	minExpiration := closeTime + settleDelay

	// Owner closes, will close after settleDelay
	result = env.Submit(ChannelClaim(alice, chanIDHex).Close().Build())
	jtx.RequireTxSuccess(t, result)

	// Expiration should now be set to closeTime + settleDelay
	exp, hasExp := chanExpiration(env, chanK)
	require.True(t, hasExp, "channel should have expiration after owner close")
	require.Equal(t, minExpiration, exp, "expiration should equal minExpiration")

	// Increase the expiration time
	result = env.Submit(ChannelFund(alice, chanIDHex, drops(1_000_000)).
		ExpirationRipple(minExpiration + 100).Build())
	jtx.RequireTxSuccess(t, result)

	exp, hasExp = chanExpiration(env, chanK)
	require.True(t, hasExp)
	require.Equal(t, minExpiration+100, exp)

	// Decrease the expiration, but still above minExpiration
	result = env.Submit(ChannelFund(alice, chanIDHex, drops(1_000_000)).
		ExpirationRipple(minExpiration + 50).Build())
	jtx.RequireTxSuccess(t, result)

	exp, hasExp = chanExpiration(env, chanK)
	require.True(t, hasExp)
	require.Equal(t, minExpiration+50, exp)

	// Decrease expiration below minExpiration → tecNO_PERMISSION (fixCleanup3_2_0)
	submitExpect(t, env, ChannelFund(alice, chanIDHex, drops(1_000_000)).
		ExpirationRipple(minExpiration-50).Build(), "tecNO_PERMISSION")

	exp, hasExp = chanExpiration(env, chanK)
	require.True(t, hasExp)
	require.Equal(t, minExpiration+50, exp)

	// Bob tries tfRenew → tecNO_PERMISSION
	submitExpect(t, env, ChannelClaim(bob, chanIDHex).Renew().Build(), "tecNO_PERMISSION")

	exp, hasExp = chanExpiration(env, chanK)
	require.True(t, hasExp)
	require.Equal(t, minExpiration+50, exp)

	// Owner renews → expiration cleared
	result = env.Submit(ChannelClaim(alice, chanIDHex).Renew().Build())
	jtx.RequireTxSuccess(t, result)

	_, hasExp = chanExpiration(env, chanK)
	require.False(t, hasExp, "expiration should be cleared after renew")

	// Decrease expiration below minExpiration after renew → tecNO_PERMISSION (fixCleanup3_2_0)
	submitExpect(t, env, ChannelFund(alice, chanIDHex, drops(1_000_000)).
		ExpirationRipple(minExpiration-50).Build(), "tecNO_PERMISSION")

	_, hasExp = chanExpiration(env, chanK)
	require.False(t, hasExp)

	// Set expiration at minExpiration → success
	result = env.Submit(ChannelFund(alice, chanIDHex, drops(1_000_000)).
		ExpirationRipple(minExpiration).Build())
	jtx.RequireTxSuccess(t, result)

	exp, hasExp = chanExpiration(env, chanK)
	require.True(t, hasExp)
	require.Equal(t, minExpiration, exp)

	// Advance past expiration
	env.SetTime(time.Unix(int64(minExpiration)+protocol.RippleEpochUnix, 0))
	env.Close()

	// Try to extend the expiration after the expiration has already passed
	env.Submit(ChannelFund(alice, chanIDHex, drops(1_000_000)).
		ExpirationRipple(minExpiration + 1000).Build())
	// Channel auto-closes
	require.False(t, chanExists(env, chanK))
}

// TestPayChan_CloseDry tests closing a dry channel.
// From rippled: PayChan_test::testCloseDry
func TestPayChan_CloseDry(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(3600)
	channelFunds := xrp(1000)

	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK))

	// Owner tries to close channel, but it will remain open (settle delay)
	result = env.Submit(ChannelClaim(alice, chanIDHex).Close().Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK))

	// Claim the entire amount
	{
		preBob := env.Balance(bob)
		result := env.Submit(ChannelClaim(alice, chanIDHex).
			Balance(channelFunds).Amount(channelFunds).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, uint64(channelFunds), chanBalance(env, chanK))
		require.Equal(t, preBob+uint64(channelFunds), env.Balance(bob))
	}

	preAlice := env.Balance(alice)
	// Channel is now dry, can close before expiration date
	result = env.Submit(ChannelClaim(alice, chanIDHex).Close().Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	require.False(t, chanExists(env, chanK))
	require.Equal(t, preAlice-10, env.Balance(alice))
}

// TestPayChan_DefaultAmount tests that auth amount defaults to balance if not present.
// From rippled: PayChan_test::testDefaultAmount
func TestPayChan_DefaultAmount(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(3600)
	channelFunds := xrp(1000)

	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK))

	// Owner tries to close channel, but it will remain open (settle delay)
	result = env.Submit(ChannelClaim(alice, chanIDHex).Close().Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK))

	// First claim: auth amount defaults to balance (std::nullopt in C++)
	{
		chanBal := chanBalance(env, chanK)
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta

		// Auth amount == reqBal (rippled defaults auth amount to balance when omitted)
		sig := signClaimAuth(alice, chanIDHex, uint64(reqBal))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
		require.Equal(t, preBob+uint64(delta)-10, env.Balance(bob))
	}

	// Second claim
	{
		chanBal := chanBalance(env, chanK)
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta

		sig := signClaimAuth(alice, chanIDHex, uint64(reqBal))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
		require.Equal(t, preBob+uint64(delta)-10, env.Balance(bob))
	}
}

// TestPayChan_DisallowXRP tests the DisallowXRP flag behavior.
// From rippled: PayChan_test::testDisallowXRP
func TestPayChan_DisallowXRP(t *testing.T) {
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	// Create channel where dst disallows XRP — the flag is advisory.
	t.Run("CreateWithDepositAuth", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.Close()

		result := env.Submit(accountset.AccountSet(bob).DisallowXRP().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)

		result = env.Submit(ChannelCreate(alice, bob, xrp(1000), 3600, alice.PublicKeyHex()).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.True(t, chanExists(env, chanK))
	})

	// Claim to a channel where dst disallows XRP — the flag is advisory.
	t.Run("ClaimWithDepositAuth", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.Close()

		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		chanIDHex := hex.EncodeToString(chanK.Key[:])

		result := env.Submit(ChannelCreate(alice, bob, xrp(1000), 3600, alice.PublicKeyHex()).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.True(t, chanExists(env, chanK))

		result = env.Submit(accountset.AccountSet(bob).DisallowXRP().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		reqBal := xrp(500)
		result = env.Submit(ChannelClaim(alice, chanIDHex).
			Balance(reqBal).Amount(reqBal).Build())
		jtx.RequireTxSuccess(t, result)
	})
}

// TestPayChan_DstTag tests the DestinationTag behavior.
// From rippled: PayChan_test::testDstTag
func TestPayChan_DstTag(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	env.EnableRequireDest(bob)
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(3600)
	channelFunds := xrp(1000)

	// Without destination tag → tecDST_TAG_NEEDED
	{
		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		submitExpect(t, env, ChannelCreate(alice, bob, channelFunds, settleDelay, pk).Build(), "tecDST_TAG_NEEDED")
		require.False(t, chanExists(env, chanK))
	}

	// With destination tag → success
	{
		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).DestTag(1).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.True(t, chanExists(env, chanK))
	}
}

// TestPayChan_DepositAuth tests the DepositAuth flag behavior.
// From rippled: PayChan_test::testDepositAuth
func TestPayChan_DepositAuth(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.FundAmount(carol, uint64(jtx.XRP(10000)))
	env.Close()

	env.EnableDepositAuth(bob)
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(100)
	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	require.Equal(t, uint64(0), chanBalance(env, chanK))
	require.Equal(t, uint64(xrp(1000)), chanAmount(env, chanK))

	// Alice can add more funds even though bob has DepositAuth
	result = env.Submit(ChannelFund(alice, chanIDHex, xrp(1000)).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// alice claims. Fails because bob's lsfDepositAuth flag is set.
	submitExpect(t, env, ChannelClaim(alice, chanIDHex).
		Balance(xrp(500)).Amount(xrp(500)).Build(), "tecNO_PERMISSION")
	env.Close()

	// Claim with signature
	baseFee := uint64(10)
	preBob := env.Balance(bob)
	{
		delta := xrp(500)
		sig := signClaimAuth(alice, chanIDHex, uint64(delta))

		// alice claims with signature. Fails since bob has lsfDepositAuth.
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			Signature(sig).PublicKey(pk).Build(), "tecNO_PERMISSION")
		env.Close()
		require.Equal(t, preBob, env.Balance(bob))

		// bob claims but omits the signature. Fails because only alice can claim without sig.
		submitExpect(t, env, ChannelClaim(bob, chanIDHex).
			Balance(delta).Amount(delta).Build(), "tecNO_PERMISSION")
		env.Close()

		// bob claims with signature. Succeeds since bob submitted the transaction.
		result = env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(delta).Amount(delta).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		// Two baseFees: the no-signature claim now fails with tecNO_PERMISSION
		// (fee charged) under fixCleanup3_2_0 rather than temBAD_SIGNATURE (no fee).
		require.Equal(t, preBob+uint64(delta)-2*baseFee, env.Balance(bob))
	}

	{
		// Explore the limits of deposit preauthorization
		delta := xrp(600)
		sig := signClaimAuth(alice, chanIDHex, uint64(delta))

		// carol claims and fails. Only channel participants may claim.
		submitExpect(t, env, ChannelClaim(carol, chanIDHex).
			Balance(delta).Amount(delta).
			Signature(sig).PublicKey(pk).Build(), "tecNO_PERMISSION")
		env.Close()

		// bob preauthorizes carol for deposit. But carol still can't claim.
		env.Preauthorize(bob, carol)
		env.Close()

		submitExpect(t, env, ChannelClaim(carol, chanIDHex).
			Balance(delta).Amount(delta).
			Signature(sig).PublicKey(pk).Build(), "tecNO_PERMISSION")

		// Since alice is not preauthorized she also may not claim for bob.
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			Signature(sig).PublicKey(pk).Build(), "tecNO_PERMISSION")
		env.Close()

		// bob preauthorizes alice → she can now submit a claim
		env.Preauthorize(bob, alice)
		env.Close()

		result = env.Submit(ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			Signature(sig).PublicKey(pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Four baseFees: bob's two preauthorizations plus the two block-1 claims
		// he submitted, one of which (no signature) now costs a fee under
		// fixCleanup3_2_0 (tecNO_PERMISSION) instead of being rejected fee-free.
		require.Equal(t, preBob+uint64(delta)-(4*baseFee), env.Balance(bob))
	}

	{
		// bob removes preauthorization of alice
		delta := xrp(800)

		env.Unauthorize(bob, alice)
		env.Close()

		// alice claims and fails since she is no longer preauthorized
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).Build(), "tecNO_PERMISSION")
		env.Close()

		// bob clears lsfDepositAuth. Now alice can claim.
		env.DisableDepositAuth(bob)
		env.Close()

		// alice claims successfully
		result = env.Submit(ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		// One more baseFee than pre-fix: the block-1 no-signature claim now costs
		// a fee (tecNO_PERMISSION) under fixCleanup3_2_0.
		require.Equal(t, preBob+uint64(xrp(800))-(6*baseFee), env.Balance(bob))
	}
}

// TestPayChan_DepositAuthCreds tests deposit auth with credentials.
// From rippled: PayChan_test::testDepositAuthCreds
func TestPayChan_DepositAuthCreds(t *testing.T) {
	credType := "abcde"

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")
	dillon := jtx.NewAccount("dillon")
	zelda := jtx.NewAccount("zelda")

	// Main test
	t.Run("MainFlow", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.FundAmount(carol, uint64(jtx.XRP(10000)))
		env.FundAmount(dillon, uint64(jtx.XRP(10000)))
		env.FundAmount(zelda, uint64(jtx.XRP(10000)))
		env.Close()

		pk := alice.PublicKeyHex()
		settleDelay := uint32(100)
		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		chanIDHex := hex.EncodeToString(chanK.Key[:])

		result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Alice adds funds
		result = env.Submit(ChannelFund(alice, chanIDHex, xrp(1000)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		credBadIdx := "D007AE4B6E1274B4AF872588267B810C2F82716726351D1C7D38D3E5499FC6E1"
		delta := xrp(500)

		// Create credentials with expiration
		{
			expTime := ToRippleTime(env.Now()) + 100
			result := env.Submit(credential.CredentialCreateText(carol, alice, credType).
				Expiration(expTime).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()
		}

		credIdx := depositpreauth.CredentialIndexHex(alice, carol, credType)

		// Bob requires preauthorization
		env.EnableDepositAuth(bob)
		env.Close()

		// Fail, credentials not accepted
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			CredentialIDs([]string{credIdx}).Build(), "tecBAD_CREDENTIALS")
		env.Close()

		// Accept credentials
		result = env.Submit(credential.CredentialAcceptText(alice, carol, credType).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Fail, no depositPreauth object
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			CredentialIDs([]string{credIdx}).Build(), "tecNO_PERMISSION")
		env.Close()

		// Setup deposit authorization with credentials
		result = env.Submit(depositpreauth.AuthCredentials(bob, []depositpreauth.AuthorizeCredentials{
			{Issuer: carol, CredTypeText: credType},
		}).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		// Fail, credentials don't belong to dillon
		submitExpect(t, env, ChannelClaim(dillon, chanIDHex).
			Balance(delta).Amount(delta).
			CredentialIDs([]string{credIdx}).Build(), "tecBAD_CREDENTIALS")

		// Fails because bob's lsfDepositAuth flag is set (no credentials provided)
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).Build(), "tecNO_PERMISSION")

		// Fail, bad credentials index
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			CredentialIDs([]string{credBadIdx}).Build(), "tecBAD_CREDENTIALS")

		// Fail, empty credentials
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			CredentialIDs([]string{}).Build(), "temMALFORMED")

		// Claim fails because of expired credentials
		{
			// Advance time past credential expiration (every Close ~+10sec)
			for range 10 {
				env.Close()
			}

			submitExpect(t, env, ChannelClaim(alice, chanIDHex).
				Balance(delta).Amount(delta).
				CredentialIDs([]string{credIdx}).Build(), "tecEXPIRED")
			env.Close()
		}

		// Create credentials once more (without expiration)
		{
			result := env.Submit(credential.CredentialCreateText(carol, alice, credType).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()

			result = env.Submit(credential.CredentialAcceptText(alice, carol, credType).Build())
			jtx.RequireTxSuccess(t, result)
			env.Close()

			credIdx2 := depositpreauth.CredentialIndexHex(alice, carol, credType)

			// Success
			result = env.Submit(ChannelClaim(alice, chanIDHex).
				Balance(delta).Amount(delta).
				CredentialIDs([]string{credIdx2}).Build())
			jtx.RequireTxSuccess(t, result)
		}
	})

	// Succeed without DepositAuth set (credentials are just advisory)
	t.Run("WithoutDepositAuth", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.FundAmount(carol, uint64(jtx.XRP(10000)))
		env.FundAmount(dillon, uint64(jtx.XRP(10000)))
		env.FundAmount(zelda, uint64(jtx.XRP(10000)))
		env.Close()

		pk := alice.PublicKeyHex()
		settleDelay := uint32(100)
		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		chanIDHex := hex.EncodeToString(chanK.Key[:])

		result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		result = env.Submit(ChannelFund(alice, chanIDHex, xrp(1000)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		delta := xrp(500)

		// Create and accept credentials
		result = env.Submit(credential.CredentialCreateText(carol, alice, credType).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		result = env.Submit(credential.CredentialAcceptText(alice, carol, credType).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		credIdx := depositpreauth.CredentialIndexHex(alice, carol, credType)

		// Succeed, lsfDepositAuth is not set
		result = env.Submit(ChannelClaim(alice, chanIDHex).
			Balance(delta).Amount(delta).
			CredentialIDs([]string{credIdx}).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})

	// Credentials amendment not enabled
	t.Run("AmendmentDisabled", func(t *testing.T) {
		env := jtx.NewTestEnv(t)
		env.DisableFeature("Credentials")

		env.FundAmount(alice, uint64(jtx.XRP(5000)))
		env.FundAmount(bob, uint64(jtx.XRP(5000)))
		env.Close()

		pk := alice.PublicKeyHex()
		settleDelay := uint32(100)
		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		chanIDHex := hex.EncodeToString(chanK.Key[:])

		result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		result = env.Submit(ChannelFund(alice, chanIDHex, xrp(1000)).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		credIdx := "48004829F915654A81B11C4AB8218D96FED67F209B58328A72314FB6EA288BE4"

		// Set DepositAuth and preauth alice
		env.EnableDepositAuth(bob)
		env.Close()
		env.Preauthorize(bob, alice)
		env.Close()

		// Can't use credentials — feature disabled
		submitExpect(t, env, ChannelClaim(alice, chanIDHex).
			Balance(xrp(500)).Amount(xrp(500)).
			CredentialIDs([]string{credIdx}).Build(), "temDISABLED")
	})
}

// TestPayChan_Multiple tests multiple channels to the same account.
// From rippled: PayChan_test::testMultiple
func TestPayChan_Multiple(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(3600)
	channelFunds := xrp(1000)

	seq1 := env.Seq(alice)
	chanK1 := chanKeylet(alice, bob, seq1)
	result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK1))

	seq2 := env.Seq(alice)
	chanK2 := chanKeylet(alice, bob, seq2)
	result = env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.True(t, chanExists(env, chanK2))

	require.NotEqual(t, chanK1.Key, chanK2.Key)
}

// TestPayChan_OptionalFields tests optional fields in payment channels.
// From rippled: PayChan_test::testOptionalFields
func TestPayChan_OptionalFields(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.FundAmount(carol, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(3600)
	channelFunds := xrp(1000)

	// Channel without destination tag
	{
		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		result := env.Submit(ChannelCreate(alice, bob, channelFunds, settleDelay, pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.True(t, chanExists(env, chanK))
	}

	// Channel with destination tag = 42
	{
		seq := env.Seq(alice)
		chanK := chanKeylet(alice, carol, seq)
		result := env.Submit(ChannelCreate(alice, carol, channelFunds, settleDelay, pk).
			DestTag(42).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		require.True(t, chanExists(env, chanK))
	}
}

// TestPayChan_MalformedPK tests malformed public key handling.
// From rippled: PayChan_test::testMalformedPK
func TestPayChan_MalformedPK(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(100)

	// Create: pk missing first 2 chars
	submitExpect(t, env, ChannelCreate(alice, bob, xrp(1000), settleDelay, pk[2:]).Build(), "temMALFORMED")

	// Create: pk missing last 2 chars
	submitExpect(t, env, ChannelCreate(alice, bob, xrp(1000), settleDelay, pk[:len(pk)-2]).Build(), "temMALFORMED")

	// Create: bad prefix (ff)
	badPrefix := "ff" + pk[2:]
	submitExpect(t, env, ChannelCreate(alice, bob, xrp(1000), settleDelay, badPrefix).Build(), "temMALFORMED")

	// Create with valid pk → success
	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])
	result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	authAmt := xrp(100)
	sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))

	// Claim: pk missing first 2 chars
	submitExpect(t, env, ChannelClaim(bob, chanIDHex).
		Balance(authAmt).Amount(authAmt).
		Signature(sig).PublicKey(pk[2:]).Build(), "temMALFORMED")

	// Claim: pk missing last 2 chars
	submitExpect(t, env, ChannelClaim(bob, chanIDHex).
		Balance(authAmt).Amount(authAmt).
		Signature(sig).PublicKey(pk[:len(pk)-2]).Build(), "temMALFORMED")

	// Claim: bad prefix (ff)
	submitExpect(t, env, ChannelClaim(bob, chanIDHex).
		Balance(authAmt).Amount(authAmt).
		Signature(sig).PublicKey(badPrefix).Build(), "temMALFORMED")

	// Claim: missing public key (has sig but no PK)
	submitExpect(t, env, ChannelClaim(bob, chanIDHex).
		Balance(authAmt).Amount(authAmt).
		Signature(sig).Build(), "temMALFORMED")
}

// TestPayChan_MetaAndOwnership tests metadata and ownership behavior.
// From rippled: PayChan_test::testMetaAndOwnership
func TestPayChan_MetaAndOwnership(t *testing.T) {
	pk := jtx.NewAccount("alice").PublicKeyHex()
	settleDelay := uint32(100)

	// The channel is added to the recipient's owner directory too.
	t.Run("RecipientOwnerDir", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.Close()

		seq := env.Seq(alice)
		chanK := chanKeylet(alice, bob, seq)
		chanIDHex := hex.EncodeToString(chanK.Key[:])

		result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.True(t, inOwnerDir(env, alice, chanK.Key))
		require.Equal(t, 1, ownerDirCount(env, alice))
		require.True(t, inOwnerDir(env, bob, chanK.Key))
		require.Equal(t, 1, ownerDirCount(env, bob))

		// Close the channel
		result = env.Submit(ChannelClaim(bob, chanIDHex).Close().Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.False(t, chanExists(env, chanK))
		require.False(t, inOwnerDir(env, alice, chanK.Key))
		require.Equal(t, 0, ownerDirCount(env, alice))
		require.False(t, inOwnerDir(env, bob, chanK.Key))
		require.Equal(t, 0, ownerDirCount(env, bob))
	})
}

// TestPayChan_AccountDelete tests account delete with payment channels.
// From rippled: PayChan_test::testAccountDelete
func TestPayChan_AccountDelete(t *testing.T) {
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")

	env := jtx.NewTestEnv(t)

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.FundAmount(carol, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(100)

	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	require.Equal(t, uint64(0), chanBalance(env, chanK))
	require.Equal(t, uint64(xrp(1000)), chanAmount(env, chanK))

	// Alice can't be deleted because she owns the channel.
	rmAccount(t, env, alice, carol, "tecHAS_OBLIGATIONS")

	// Bob can't be deleted either: the channel is in his owner directory.
	rmAccount(t, env, bob, carol, "tecHAS_OBLIGATIONS")

	chanBal := chanBalance(env, chanK)
	chanAmt := chanAmount(env, chanK)
	require.Equal(t, uint64(0), chanBal)
	require.Equal(t, uint64(xrp(1000)), chanAmt)

	preBob := env.Balance(bob)
	delta := xrp(50)
	reqBal := int64(chanBal) + delta
	authAmt := reqBal + xrp(100)
	baseFee := uint64(10)

	// Claim succeeds; bob still exists.
	result = env.Submit(ChannelClaim(alice, chanIDHex).
		Balance(reqBal).Amount(authAmt).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
	require.Equal(t, chanAmt, chanAmount(env, chanK))
	require.Equal(t, preBob+uint64(delta), env.Balance(bob))

	// Fund succeeds.
	preAlice := env.Balance(alice)
	result = env.Submit(ChannelFund(alice, chanIDHex, xrp(1000)).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	require.Equal(t, preAlice-uint64(xrp(1000))-baseFee, env.Balance(alice))
	require.Equal(t, chanAmt+uint64(xrp(1000)), chanAmount(env, chanK))

	// Owner closes, will close after settleDelay.
	result = env.Submit(ChannelClaim(alice, chanIDHex).Close().Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()

	// Settle delay hasn't elapsed. Channel should exist.
	require.True(t, chanExists(env, chanK))

	// Advance past settle delay.
	env.AdvanceTime(time.Duration(settleDelay+10) * time.Second)
	env.Close()

	result = env.Submit(ChannelClaim(alice, chanIDHex).Close().Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	require.False(t, chanExists(env, chanK))
}

// TestPayChan_UsingTickets tests using tickets with payment channels.
// From rippled: PayChan_test::testUsingTickets
func TestPayChan_UsingTickets(t *testing.T) {
	env := jtx.NewTestEnv(t)

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")

	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()

	// Alice and bob grab enough tickets
	aliceTicketSeq := env.CreateTickets(alice, 10)
	aliceSeq := env.Seq(alice)

	bobTicketSeq := env.CreateTickets(bob, 10)
	bobSeq := env.Seq(bob)

	env.Close()

	pk := alice.PublicKeyHex()
	settleDelay := uint32(100)
	chanK := chanKeylet(alice, bob, aliceTicketSeq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	// Create channel with ticket
	result := env.Submit(ChannelCreate(alice, bob, xrp(1000), settleDelay, pk).
		Ticket(aliceTicketSeq).Build())
	jtx.RequireTxSuccess(t, result)
	env.Close()
	aliceTicketSeq++

	require.Equal(t, aliceSeq, env.Seq(alice), "Alice seq should not advance")
	require.Equal(t, uint64(0), chanBalance(env, chanK))
	require.Equal(t, uint64(xrp(1000)), chanAmount(env, chanK))

	// Fund with ticket
	{
		preAlice := env.Balance(alice)
		result := env.Submit(ChannelFund(alice, chanIDHex, xrp(1000)).
			Ticket(aliceTicketSeq).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		aliceTicketSeq++

		require.Equal(t, aliceSeq, env.Seq(alice))
		require.Equal(t, preAlice-uint64(xrp(1000))-10, env.Balance(alice))
	}

	chanBal := chanBalance(env, chanK)
	chanAmt := chanAmount(env, chanK)
	require.Equal(t, uint64(0), chanBal)
	require.Equal(t, uint64(xrp(2000)), chanAmt)

	// No signature needed since the owner is claiming (with ticket)
	{
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal + xrp(100)

		result := env.Submit(ChannelClaim(alice, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Ticket(aliceTicketSeq).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, aliceSeq, env.Seq(alice))
		require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob+uint64(delta), env.Balance(bob))
		chanBal = uint64(reqBal)
	}

	// Claim with signature (bob uses ticket)
	{
		preBob := env.Balance(bob)
		delta := xrp(500)
		reqBal := int64(chanBal) + delta
		authAmt := reqBal + xrp(100)

		sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Signature(sig).PublicKey(pk).
			Ticket(bobTicketSeq).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
		bobTicketSeq++

		require.Equal(t, bobSeq, env.Seq(bob))
		require.Equal(t, uint64(reqBal), chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob+uint64(delta)-10, env.Balance(bob))
		chanBal = uint64(reqBal)

		// Claim again same amount → tecUNFUNDED_PAYMENT (ticket consumed)
		preBob = env.Balance(bob)
		result = env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqBal).Amount(authAmt).
			Signature(sig).PublicKey(pk).
			Ticket(bobTicketSeq).Build())
		require.Equal(t, "tecUNFUNDED_PAYMENT", result.Code)
		env.Close()
		bobTicketSeq++

		require.Equal(t, bobSeq, env.Seq(bob))
		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob-10, env.Balance(bob))
	}

	// Try to claim more than authorized → temBAD_AMOUNT (ticket NOT consumed)
	{
		preBob := env.Balance(bob)
		authAmt := int64(chanBal) + xrp(500)
		reqAmt := authAmt + 1

		sig := signClaimAuth(alice, chanIDHex, uint64(authAmt))
		result := env.Submit(ChannelClaim(bob, chanIDHex).
			Balance(reqAmt).Amount(authAmt).
			Signature(sig).PublicKey(pk).
			Ticket(bobTicketSeq).Build())
		require.Equal(t, "temBAD_AMOUNT", result.Code)
		// Note: tem doesn't consume ticket, so we don't increment bobTicketSeq

		require.Equal(t, bobSeq, env.Seq(bob))
		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
		require.Equal(t, preBob, env.Balance(bob))
	}

	// Dst tries to fund the channel (ticket consumed)
	{
		result := env.Submit(ChannelFund(bob, chanIDHex, xrp(1000)).
			Ticket(bobTicketSeq).Build())
		require.Equal(t, "tecNO_PERMISSION", result.Code)
		env.Close()
		bobTicketSeq++

		require.Equal(t, bobSeq, env.Seq(bob))
		require.Equal(t, chanBal, chanBalance(env, chanK))
		require.Equal(t, chanAmt, chanAmount(env, chanK))
	}

	// Dst closes channel (with ticket)
	{
		preAlice := env.Balance(alice)
		preBob := env.Balance(bob)

		result := env.Submit(ChannelClaim(bob, chanIDHex).Close().
			Ticket(bobTicketSeq).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()

		require.Equal(t, bobSeq, env.Seq(bob))
		require.False(t, chanExists(env, chanK))
		delta := chanAmt - chanBal
		require.Equal(t, preAlice+delta, env.Balance(alice))
		require.Equal(t, preBob-10, env.Balance(bob))
	}

	require.Equal(t, aliceSeq, env.Seq(alice))
	require.Equal(t, bobSeq, env.Seq(bob))
}

// TestEnabled tests that payment channel transactions do not depend on the
// PayChan amendment. rippled 3.4.1 retires it (XRPL_RETIRE_FEATURE), and its
// PayChan transactors never check it, so even a test environment that turns
// it off still runs them.
func TestEnabled(t *testing.T) {
	t.Run("RetiredAmendmentDisabled", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.Close()

		env.DisableFeature("PayChan")
		env.Close()

		submitExpect(t, env, ChannelCreate(alice, bob, xrp(1000), 100, alice.PublicKeyHex()).Build(), "tesSUCCESS")

		missingChannelID := "1111111111111111111111111111111111111111111111111111111111111111"
		submitExpect(t, env, ChannelFund(alice, missingChannelID, xrp(100)).Build(), "tecNO_ENTRY")
		submitExpect(t, env, ChannelClaim(alice, missingChannelID).Build(), "tecNO_TARGET")
	})

	t.Run("Enabled", func(t *testing.T) {
		env := jtx.NewTestEnv(t)

		alice := jtx.NewAccount("alice")
		bob := jtx.NewAccount("bob")
		env.FundAmount(alice, uint64(jtx.XRP(10000)))
		env.FundAmount(bob, uint64(jtx.XRP(10000)))
		env.Close()

		result := env.Submit(ChannelCreate(alice, bob, xrp(1000), 100, alice.PublicKeyHex()).Build())
		jtx.RequireTxSuccess(t, result)
		env.Close()
	})
}

// submitExpect submits a transaction and asserts the expected result code.
func submitExpect(t *testing.T, env *jtx.TestEnv, txn tx.Transaction, expectedCode string) {
	t.Helper()
	result := env.Submit(txn)
	require.Equal(t, expectedCode, result.Code,
		fmt.Sprintf("expected %s but got %s", expectedCode, result.Code))
}

// TestPayChan_CredentialExpirySemantics verifies rippled's credential expiry
// semantics for PayChanClaim: expiry is only enforced by removeExpired inside
// verifyDepositPreauth, which uses a strict closeTime > expiration comparison.
// At the boundary ParentCloseTime == Expiration the credential is still valid;
// past it the claim fails with tecEXPIRED and the expired credential SLE is
// deleted even though the transaction fails.
// Reference: rippled CredentialHelpers.cpp checkExpired()/removeExpired(),
// verifyDepositPreauth(); PayChan_test.cpp testDepositAuthCreds.
func TestPayChan_CredentialExpirySemantics(t *testing.T) {
	credType := "abcde"

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")

	env := jtx.NewTestEnv(t)
	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.FundAmount(carol, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	jtx.RequireTxSuccess(t, env.Submit(ChannelCreate(alice, bob, xrp(1000), 100, pk).Build()))
	env.Close()

	expiration := ToRippleTime(env.Now()) + 1000
	jtx.RequireTxSuccess(t, env.Submit(
		credential.CredentialCreateText(carol, alice, credType).Expiration(expiration).Build()))
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(credential.CredentialAcceptText(alice, carol, credType).Build()))
	env.Close()

	credIdx := depositpreauth.CredentialIndexHex(alice, carol, credType)
	credK := keylet.Credential(alice.ID, carol.ID, []byte(credType))

	// Bob requires deposit authorization, satisfied via the credential.
	env.EnableDepositAuth(bob)
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(depositpreauth.AuthCredentials(bob, []depositpreauth.AuthorizeCredentials{
		{Issuer: carol, CredTypeText: credType},
	}).Build()))
	env.Close()

	// At ParentCloseTime == Expiration the credential is still valid:
	// removeExpired uses strict ">", so the claim succeeds.
	env.CloseToParentCloseTime(expiration)
	delta := xrp(500)
	jtx.RequireTxSuccess(t, env.Submit(ChannelClaim(alice, chanIDHex).
		Balance(delta).Amount(delta).
		CredentialIDs([]string{credIdx}).Build()))
	require.True(t, env.LedgerEntryExists(credK),
		"credential expiring exactly at parent close time must not be deleted")
	require.Equal(t, uint64(delta), chanBalance(env, chanK))
	env.Close()

	// Past the expiration the claim fails with tecEXPIRED, and the expired
	// credential SLE is deleted even though the transaction failed.
	submitExpect(t, env, ChannelClaim(alice, chanIDHex).
		Balance(2*delta).Amount(2*delta).
		CredentialIDs([]string{credIdx}).Build(), "tecEXPIRED")
	env.Close()
	require.False(t, env.LedgerEntryExists(credK),
		"expired credential must be deleted on the tecEXPIRED path")
	require.Equal(t, uint64(delta), chanBalance(env, chanK),
		"channel balance must be unchanged after the failed claim")
}

// TestPayChan_ExpiredCredentialWithoutBalanceClaim verifies that a PayChanClaim
// that does not claim a Balance never checks credential expiry: rippled's
// verifyDepositPreauth (and thus removeExpired) only runs on the Balance path,
// and credentials::valid() in preclaim does not check expiry. A tfRenew claim
// carrying an expired credential therefore succeeds and the credential remains.
// Reference: rippled PayChan.cpp PayChanClaim::preclaim()/doApply().
func TestPayChan_ExpiredCredentialWithoutBalanceClaim(t *testing.T) {
	credType := "abcde"

	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	carol := jtx.NewAccount("carol")

	env := jtx.NewTestEnv(t)
	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.FundAmount(carol, uint64(jtx.XRP(10000)))
	env.Close()

	pk := alice.PublicKeyHex()
	seq := env.Seq(alice)
	chanK := chanKeylet(alice, bob, seq)
	chanIDHex := hex.EncodeToString(chanK.Key[:])

	jtx.RequireTxSuccess(t, env.Submit(ChannelCreate(alice, bob, xrp(1000), 100, pk).Build()))
	env.Close()

	expiration := ToRippleTime(env.Now()) + 20
	jtx.RequireTxSuccess(t, env.Submit(
		credential.CredentialCreateText(carol, alice, credType).Expiration(expiration).Build()))
	env.Close()
	jtx.RequireTxSuccess(t, env.Submit(credential.CredentialAcceptText(alice, carol, credType).Build()))
	env.Close()

	credIdx := depositpreauth.CredentialIndexHex(alice, carol, credType)
	credK := keylet.Credential(alice.ID, carol.ID, []byte(credType))

	// Advance well past the credential expiration.
	for range 10 {
		env.Close()
	}

	// No Balance claimed: deposit preauth (and credential expiry) is never
	// checked, so the renew succeeds and the expired credential is untouched.
	jtx.RequireTxSuccess(t, env.Submit(ChannelClaim(alice, chanIDHex).Renew().
		CredentialIDs([]string{credIdx}).Build()))
	require.True(t, env.LedgerEntryExists(credK),
		"expired credential must not be deleted when no Balance is claimed")
}
