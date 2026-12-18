package xchain_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/testing/trustset"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/signerlist"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	xchaintx "github.com/LeJamon/go-xrpl/internal/tx/xchain"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

func TestXChainIOUClaimFlowOverflowIsNotApplied(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeature("XChainBridge")
	env.Close()

	lockingDoor := jtx.NewAccount("xchain-overflow-locking-door")
	lockingIssuer := jtx.NewAccount("xchain-overflow-locking-issuer")
	issuingDoor := jtx.NewAccount("xchain-overflow-issuing-door")
	owner := jtx.NewAccount("xchain-overflow-owner")
	witness := jtx.NewAccount("xchain-overflow-witness")
	destination := jtx.NewAccount("xchain-overflow-destination")
	for _, account := range []*jtx.Account{lockingDoor, lockingIssuer, issuingDoor, owner, witness, destination} {
		env.FundAmount(account, uint64(5_000*dropsPerXRP))
	}
	env.Close()

	usd := func(issuer *jtx.Account, mantissa int64, exponent int) txcore.Amount {
		return txcore.NewIssuedAmount(mantissa, exponent, "USD", issuer.Address)
	}
	bridge := xchaintx.XChainBridge{
		LockingChainDoor:  lockingDoor.Address,
		LockingChainIssue: txcore.Asset{Currency: "USD", Issuer: lockingIssuer.Address},
		IssuingChainDoor:  issuingDoor.Address,
		IssuingChainIssue: txcore.Asset{Currency: "USD", Issuer: issuingDoor.Address},
	}
	reward := txcore.NewXRPAmount(0)
	jtx.RequireTxSuccess(t, env.Submit(xchaintx.NewXChainCreateBridge(lockingDoor.Address, bridge, reward)))
	signers := signerlist.NewSignerListSet(lockingDoor.Address, 1)
	signers.AddSigner(witness.Address, 1)
	jtx.RequireTxSuccess(t, env.Submit(signers))

	limit := usd(lockingIssuer, 1, 90)
	jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(lockingDoor, limit).Build()))
	jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(owner, limit).Build()))
	jtx.RequireTxSuccess(t, env.Submit(trustset.TrustSet(destination, limit).QualityIn(1).Build()))
	env.Close()
	amount := usd(lockingIssuer, 2, 87)
	jtx.RequireTxSuccess(t, env.Submit(payment.PayIssued(lockingIssuer, owner, amount).Build()))
	jtx.RequireTxSuccess(t, env.Submit(xchaintx.NewXChainCommit(owner.Address, bridge, 0, amount)))
	jtx.RequireTxSuccess(t, env.Submit(xchaintx.NewXChainCreateClaimID(owner.Address, bridge, reward, issuingDoor.Address)))
	env.Close()

	currency, err := keylet.ParseCurrency("USD")
	require.NoError(t, err)
	bridgeData, err := env.LedgerEntry(keylet.Bridge(lockingDoor.ID, currency))
	require.NoError(t, err)
	var bridgeEntry entry.Bridge
	require.NoError(t, bridgeEntry.Decode(bridgeData))
	claimID, err := strconv.ParseUint(bridgeEntry.XChainClaimID, 16, 64)
	require.NoError(t, err)
	jtx.RequireTxSuccess(t, env.Submit(newClaimAttestation(
		t, witness, witness, bridge, claimID, issuingDoor.Address, "", usd(issuingDoor, 2, 87),
	)))
	env.Close()

	claimKey := keylet.XChainClaimID(keylet.XChainBridge{
		LockingDoor: lockingDoor.ID, LockingCurrency: currency, LockingIssuer: lockingIssuer.ID,
		IssuingDoor: issuingDoor.ID, IssuingCurrency: currency, IssuingIssuer: issuingDoor.ID,
	}, claimID)
	require.True(t, env.LedgerEntryExists(claimKey))
	ownerXRP, ownerSeq := env.Balance(owner), env.Seq(owner)
	result := env.Submit(xchaintx.NewXChainClaim(owner.Address, bridge, claimID, destination.Address, amount))
	require.Equal(t, ter.TefEXCEPTION, result.Result)
	require.False(t, result.Applied)
	require.Zero(t, result.Fee)
	require.Nil(t, result.Metadata)
	env.Close()
	require.Equal(t, ownerXRP, env.Balance(owner))
	require.Equal(t, ownerSeq, env.Seq(owner))
	require.True(t, env.LedgerEntryExists(claimKey))
	require.Zero(t, env.IOUBalance(lockingDoor, lockingIssuer, "USD").Compare(amount))
	require.Zero(t, env.IOUBalance(destination, lockingIssuer, "USD").Compare(usd(lockingIssuer, 0, 0)))
}
