package paychan

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/stretchr/testify/require"
)

const weakEd25519Key = "ED0100000000000000000000000000000000000000000000000000000000000000"

func newWeakKeyEnv(t *testing.T, cleanup bool) (*jtx.TestEnv, *jtx.Account, *jtx.Account) {
	env := jtx.NewTestEnv(t)
	if !cleanup {
		env.DisableFeature("fixCleanup3_5_0")
	}
	alice := jtx.NewAccount("alice")
	bob := jtx.NewAccount("bob")
	env.FundAmount(alice, uint64(jtx.XRP(10000)))
	env.FundAmount(bob, uint64(jtx.XRP(10000)))
	env.Close()
	return env, alice, bob
}

// Reference: rippled PaymentChannelCreate.cpp:69 (weak Ed25519 key, fixCleanup3_5_0).
func TestPayChanCreateWeakEd25519Key(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			env, alice, bob := newWeakKeyEnv(t, cleanup)
			seq := env.Seq(alice)
			result := env.Submit(ChannelCreate(alice, bob, xrp(1000), 3600, weakEd25519Key).Build())
			if cleanup {
				require.Equal(t, "temMALFORMED", result.Code)
				require.Equal(t, seq, env.Seq(alice))
				return
			}
			jtx.RequireTxSuccess(t, result)
		})
	}
}

// Reference: rippled PaymentChannelClaim.cpp:87 (weak Ed25519 key, fixCleanup3_5_0).
func TestPayChanClaimWeakEd25519PublicKey(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			env, alice, bob := newWeakKeyEnv(t, cleanup)
			chanID := openChannel(t, env, alice, bob)
			sig := signClaimAuth(alice, chanID, uint64(xrp(100)))
			result := env.Submit(ChannelClaim(bob, chanID).
				Balance(xrp(100)).Amount(xrp(100)).
				Signature(sig).PublicKey(weakEd25519Key).Build())
			if cleanup {
				require.Equal(t, "temMALFORMED", result.Code)
			} else {
				require.Equal(t, "temBAD_SIGNATURE", result.Code)
			}
		})
	}
}

// Reference: rippled PaymentChannelClaim.cpp:107-115 (weak stored key in preclaim).
func TestPayChanClaimWeakStoredKeyBeatsExpiry(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			env, alice, bob := newWeakKeyEnv(t, false)
			seq := env.Seq(alice)
			chanK := chanKeylet(alice, bob, seq)
			chanID := hex.EncodeToString(chanK.Key[:])
			jtx.RequireTxSuccess(t, env.Submit(ChannelCreate(alice, bob, xrp(1000), 100, weakEd25519Key).
				CancelAfterRipple(ToRippleTime(env.Now())+3600).Build()))
			env.Close()
			if cleanup {
				env.EnableFeature("fixCleanup3_5_0")
			}
			env.AdvanceTime(3601 * time.Second)
			env.Close()

			sig := signClaimAuth(alice, chanID, uint64(xrp(100)))
			preBob := env.Balance(bob)
			bobSeq := env.Seq(bob)
			result := env.Submit(ChannelClaim(bob, chanID).
				Balance(xrp(100)).Amount(xrp(100)).
				Signature(sig).PublicKey(alice.PublicKeyHex()).Build())
			env.Close()
			if cleanup {
				require.Equal(t, "tecNO_PERMISSION", result.Code)
				require.True(t, chanExists(env, chanK))
			} else {
				jtx.RequireTxSuccess(t, result)
				require.False(t, chanExists(env, chanK))
			}
			require.Equal(t, preBob-10, env.Balance(bob))
			require.Equal(t, bobSeq+1, env.Seq(bob))
		})
	}
}

// Reference: rippled PaymentChannelClaim.cpp:116-123 (missing channel before credentials).
func TestPayChanClaimMissingChannelBeatsCredentials(t *testing.T) {
	const missingCredential = "D007AE4B6E1274B4AF872588267B810C2F82716726351D1C7D38D3E5499FC6E1"
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			env, alice, bob := newWeakKeyEnv(t, cleanup)
			chanID := strings.Repeat("AB", 32)
			sig := signClaimAuth(alice, chanID, uint64(xrp(100)))
			preBob := env.Balance(bob)
			result := env.Submit(ChannelClaim(bob, chanID).
				Balance(xrp(100)).Amount(xrp(100)).
				Signature(sig).PublicKey(alice.PublicKeyHex()).
				CredentialIDs([]string{missingCredential}).Build())
			if cleanup {
				require.Equal(t, "tecNO_TARGET", result.Code)
			} else {
				require.Equal(t, "tecBAD_CREDENTIALS", result.Code)
			}
			require.Equal(t, preBob-10, env.Balance(bob))
		})
	}
}

// Reference: rippled PaymentChannelClaim.cpp:167-173 (stored non-key is tefBAD_LEDGER).
func TestPayChanClaimStoredNonKeyIsBadLedger(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			env, alice, bob := newWeakKeyEnv(t, cleanup)
			seq := env.Seq(alice)
			chanK := chanKeylet(alice, bob, seq)
			chanID := hex.EncodeToString(chanK.Key[:])
			jtx.RequireTxSuccess(t, env.Submit(ChannelCreate(alice, bob, xrp(1000), 3600, alice.PublicKeyHex()).Build()))
			env.Close()

			data, err := env.LedgerEntry(chanK)
			require.NoError(t, err)
			channel, err := state.ParsePayChannel(data)
			require.NoError(t, err)
			channel.PublicKey = "04" + strings.Repeat("11", 32)
			forged, err := state.SerializePayChannelFromData(channel)
			require.NoError(t, err)
			require.NoError(t, env.Ledger().Update(chanK, forged))

			sig := signClaimAuth(alice, chanID, uint64(xrp(100)))
			preBob := env.Balance(bob)
			bobSeq := env.Seq(bob)
			result := env.Submit(ChannelClaim(bob, chanID).
				Balance(xrp(100)).Amount(xrp(100)).
				Signature(sig).PublicKey(alice.PublicKeyHex()).Build())
			require.Equal(t, "tefBAD_LEDGER", result.Code)
			require.Equal(t, preBob, env.Balance(bob))
			require.Equal(t, bobSeq, env.Seq(bob))
			require.Equal(t, uint64(0), chanBalance(env, chanK))
		})
	}
}
