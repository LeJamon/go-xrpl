package xchain_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	xchaintx "github.com/LeJamon/go-xrpl/internal/tx/xchain"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

func TestXChainPresentEmptyAccountFieldIsZeroAccount(t *testing.T) {
	for _, test := range []struct {
		name       string
		field      string
		wantCode   string
		ownerDelta uint32
		transfer   int64
		countDelta uint64
		check      func(*testing.T, *jtx.TestEnv, xchaintx.XChainBridge)
		build      func(owner *jtx.Account, bridge xchaintx.XChainBridge) txcore.Transaction
	}{
		{name: "XChainCreateClaimID OtherChainSource", field: "OtherChainSource", wantCode: "tesSUCCESS", ownerDelta: 1,
			check: func(t *testing.T, env *jtx.TestEnv, bridge xchaintx.XChainBridge) {
				data, err := env.LedgerEntry(keylet.XChainClaimID(claimBridgeKey(t, bridge), 1))
				require.NoError(t, err)
				var claim entry.XChainOwnedClaimID
				require.NoError(t, claim.Decode(data))
				source, err := claim.GetOtherChainSource()
				require.NoError(t, err)
				require.Equal(t, [20]byte{}, source)
			},
			build: func(owner *jtx.Account, bridge xchaintx.XChainBridge) txcore.Transaction {
				return xchaintx.NewXChainCreateClaimID(owner.Address, bridge, txcore.NewXRPAmount(0), "")
			}},
		{name: "XChainAccountCreateCommit Destination", field: "Destination", wantCode: "tesSUCCESS",
			transfer: 210 * dropsPerXRP, countDelta: 1,
			build: func(owner *jtx.Account, bridge xchaintx.XChainBridge) txcore.Transaction {
				return xchaintx.NewXChainAccountCreateCommit(owner.Address, bridge, "",
					txcore.NewXRPAmount(210*dropsPerXRP), txcore.NewXRPAmount(0))
			}},
		{name: "XChainClaim Destination", field: "Destination", wantCode: "tecNO_DST",
			build: func(owner *jtx.Account, bridge xchaintx.XChainBridge) txcore.Transaction {
				return xchaintx.NewXChainClaim(owner.Address, bridge, 1, "", txcore.NewXRPAmount(dropsPerXRP))
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("XChainBridge")
			env.Close()
			bridge, owner, _ := newAccountCreateBridge(t, env, "xchain-empty")
			env.Close()
			door := jtx.NewAccountWithAddress("xchain-empty-door", bridge.LockingChainDoor)
			beforeSequence, beforeOwners := env.Seq(owner), env.OwnerCount(owner)
			beforeOwnerBalance, beforeDoorBalance := env.Balance(owner), env.Balance(door)
			beforeCount := bridgeCreateCount(t, env, door)

			transaction := test.build(owner, bridge)
			transaction.GetCommon().SetPresentFields(map[string]bool{test.field: true})
			result := env.SubmitSignedBinary(transaction)

			if test.wantCode == "tesSUCCESS" {
				jtx.RequireTxSuccess(t, result)
			} else {
				jtx.RequireTxClaimed(t, result, test.wantCode)
			}
			require.Equal(t, beforeSequence+1, env.Seq(owner))
			require.Equal(t, beforeOwners+test.ownerDelta, env.OwnerCount(owner))
			require.Equal(t, beforeOwnerBalance-env.BaseFee()-uint64(test.transfer), env.Balance(owner))
			require.Equal(t, beforeDoorBalance+uint64(test.transfer), env.Balance(door))
			require.Equal(t, beforeCount+test.countDelta, bridgeCreateCount(t, env, door))
			if test.check != nil {
				test.check(t, env, bridge)
			}
		})
	}
}

func bridgeCreateCount(t *testing.T, env *jtx.TestEnv, door *jtx.Account) uint64 {
	t.Helper()
	data, err := env.LedgerEntry(keylet.Bridge(door.ID, [20]byte{}))
	require.NoError(t, err)
	var bridge entry.Bridge
	require.NoError(t, bridge.Decode(data))
	if bridge.XChainAccountCreateCount == "" {
		return 0
	}
	count, err := strconv.ParseUint(bridge.XChainAccountCreateCount, 16, 64)
	require.NoError(t, err)
	return count
}
