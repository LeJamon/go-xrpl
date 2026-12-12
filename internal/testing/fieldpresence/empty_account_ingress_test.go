package fieldpresence_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	batchtest "github.com/LeJamon/go-xrpl/internal/testing/batch"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	accounttx "github.com/LeJamon/go-xrpl/internal/tx/account"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	batchtx "github.com/LeJamon/go-xrpl/internal/tx/batch"
	checktx "github.com/LeJamon/go-xrpl/internal/tx/check"
	delegatetx "github.com/LeJamon/go-xrpl/internal/tx/delegate"
	signerlisttx "github.com/LeJamon/go-xrpl/internal/tx/signerlist"
	sponsortx "github.com/LeJamon/go-xrpl/internal/tx/sponsor"
	vaulttx "github.com/LeJamon/go-xrpl/internal/tx/vault"
	xchaintx "github.com/LeJamon/go-xrpl/internal/tx/xchain"
)

func TestPresentEmptyAccountFieldFailsLocalChecks(t *testing.T) {
	all.RegisterAll()
	alice := jtx.NewAccount("ingress-alice")
	bob := jtx.NewAccount("ingress-bob")
	bridge := xchaintx.XChainBridge{
		LockingChainDoor:  bob.Address,
		LockingChainIssue: txcore.Asset{Currency: "XRP"},
		IssuingChainDoor:  "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		IssuingChainIssue: txcore.Asset{Currency: "XRP"},
	}
	t.Run("control/batch without empty field", func(t *testing.T) {
		batch := batchtest.NewBatchBuilder(alice, 1, 100, batchtx.BatchFlagIndependent).
			AddInnerTx(batchtest.MakeInnerPaymentXRP(alice, bob, 1, 2)).
			AddInnerTx(batchtest.MakeInnerPaymentXRP(alice, bob, 1, 3)).
			MustBuild()
		requireIngressReason(t, batch, "")
	})
	for _, test := range []struct {
		name  string
		field string
		build func() txcore.Transaction
	}{
		{name: "DelegateSet", field: "Authorize", build: func() txcore.Transaction {
			set := delegatetx.NewDelegateSet(alice.Address)
			set.Permissions = []delegatetx.Permission{delegatetx.NewPermission("Payment")}
			return set
		}},
		{name: "CheckCreate", field: "Destination", build: func() txcore.Transaction {
			return checktx.NewCheckCreate(alice.Address, "", txcore.NewXRPAmount(1))
		}},
		{name: "AccountDelete", field: "Destination", build: func() txcore.Transaction {
			return accounttx.NewAccountDelete(alice.Address, "")
		}},
		{name: "SetRegularKey", field: "RegularKey", build: func() txcore.Transaction {
			return signerlisttx.NewSetRegularKey(alice.Address)
		}},
		{name: "VaultClawback", field: "Holder", build: func() txcore.Transaction {
			return vaulttx.NewVaultClawback(alice.Address, strings.Repeat("AB", 32), "")
		}},
		{name: "SponsorshipSet", field: "Sponsee", build: func() txcore.Transaction {
			return sponsortx.NewSponsorshipSet(alice.Address)
		}},
		{name: "XChainClaim", field: "Destination", build: func() txcore.Transaction {
			return xchaintx.NewXChainClaim(alice.Address, bridge, 1, "", txcore.NewXRPAmount(1))
		}},
		{name: "XChainAddClaimAttestation", field: "OtherChainSource", build: func() txcore.Transaction {
			attestation := xchaintx.NewXChainAddClaimAttestation(alice.Address, bridge, 1)
			attestation.Amount = txcore.NewXRPAmount(1)
			attestation.AttestationRewardAccount = alice.Address
			attestation.AttestationSignerAccount = alice.Address
			attestation.PublicKey = alice.PublicKeyHex()
			attestation.Signature = strings.Repeat("AB", 70)
			return attestation
		}},
	} {
		build := func(inner bool, sequence uint32) txcore.Transaction {
			transaction := test.build()
			transaction.GetCommon().SetPresentFields(map[string]bool{test.field: true})
			transaction.GetCommon().SetSequence(sequence)
			transaction.GetCommon().Fee = "10"
			if inner {
				transaction.GetCommon().Fee = "0"
				transaction.GetCommon().SetFlags(txcore.TfInnerBatchTxn)
			}
			return transaction
		}
		t.Run(test.name+"/top level", func(t *testing.T) {
			requireIngressReason(t, build(false, 1), "An account field is invalid.")
		})
		t.Run(test.name+"/batch inner", func(t *testing.T) {
			batch := batchtest.NewBatchBuilder(alice, 1, 100, batchtx.BatchFlagIndependent).
				AddInnerTx(build(true, 2)).
				AddInnerTx(batchtest.MakeInnerPaymentXRP(alice, bob, 1, 3)).
				MustBuild()
			requireIngressReason(t, batch, "An account field is invalid.")
		})
	}
}

func requireIngressReason(t *testing.T, transaction txcore.Transaction, want string) {
	t.Helper()
	blob, err := txcore.SerializeTransaction(transaction)
	require.NoError(t, err)
	parsed, err := txcore.ParseFromBinary(blob)
	require.NoError(t, err)
	require.Equal(t, want, txcore.TransactionLocalChecksFailureReason(parsed))
}
