package xchain_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/signerlist"
	xchaintx "github.com/LeJamon/go-xrpl/internal/tx/xchain"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

func newAttestationBridge(t *testing.T, env *jtx.TestEnv, quorum uint32, witnesses ...*jtx.Account) (xchaintx.XChainBridge, *jtx.Account, *jtx.Account) {
	t.Helper()
	door := jtx.NewAccount("xchain-attest-door")
	owner := jtx.NewAccount("xchain-attest-owner")
	for _, account := range append([]*jtx.Account{door, owner}, witnesses...) {
		env.FundAmount(account, uint64(5_000*dropsPerXRP))
	}
	env.Close()

	bridge := nativeBridge(door, env.MasterAccount())
	minimum := txcore.NewXRPAmount(200 * dropsPerXRP)
	create := xchaintx.NewXChainCreateBridge(door.Address, bridge, txcore.NewXRPAmount(0))
	create.MinAccountCreateAmount = &minimum
	jtx.RequireTxSuccess(t, env.Submit(create))
	signers := signerlist.NewSignerListSet(door.Address, quorum)
	for _, witness := range witnesses {
		signers.AddSigner(witness.Address, 1)
	}
	jtx.RequireTxSuccess(t, env.Submit(signers))
	env.Close()
	return bridge, door, owner
}

func TestXChainAddClaimAttestationPresentEmptyAccountField(t *testing.T) {
	for _, test := range []struct {
		name            string
		field           string
		emptyClaimSrc   bool
		zeroFunded      bool
		withDestination bool
		quorum          uint32
		wantCode        string
		check           func(*testing.T, *jtx.TestEnv, keylet.Keylet, *jtx.Account)
	}{
		{name: "OtherChainSource matches empty claim source", field: "OtherChainSource", emptyClaimSrc: true, wantCode: "tesSUCCESS",
			check: func(t *testing.T, env *jtx.TestEnv, claimKey keylet.Keylet, _ *jtx.Account) {
				require.Len(t, claimAttestations(t, env, claimKey), 1)
			}},
		{name: "OtherChainSource against a real claim source", field: "OtherChainSource", wantCode: "tecXCHAIN_SENDING_ACCOUNT_MISMATCH",
			check: func(t *testing.T, env *jtx.TestEnv, claimKey keylet.Keylet, _ *jtx.Account) {
				require.Empty(t, claimAttestations(t, env, claimKey))
			}},
		{name: "AttestationRewardAccount", field: "AttestationRewardAccount", wantCode: "tesSUCCESS",
			check: func(t *testing.T, env *jtx.TestEnv, claimKey keylet.Keylet, _ *jtx.Account) {
				require.Equal(t, protocol.ZeroAccount,
					storedProofAccount(t, env, claimKey, "XChainClaimAttestations", "XChainClaimProofSig", "AttestationRewardAccount"))
			}},
		{name: "Destination without quorum", field: "Destination", withDestination: true, quorum: 2, wantCode: "tesSUCCESS",
			check: func(t *testing.T, env *jtx.TestEnv, claimKey keylet.Keylet, _ *jtx.Account) {
				require.Equal(t, protocol.ZeroAccount,
					storedProofAccount(t, env, claimKey, "XChainClaimAttestations", "XChainClaimProofSig", "Destination"))
			}},
		{name: "AttestationSignerAccount", field: "AttestationSignerAccount", wantCode: "tecNO_PERMISSION",
			check: func(t *testing.T, env *jtx.TestEnv, claimKey keylet.Keylet, _ *jtx.Account) {
				require.Empty(t, claimAttestations(t, env, claimKey))
			}},
		{name: "Destination funded zero account", field: "Destination", zeroFunded: true, withDestination: true, wantCode: "tesSUCCESS",
			check: func(t *testing.T, env *jtx.TestEnv, claimKey keylet.Keylet, owner *jtx.Account) {
				require.False(t, env.LedgerEntryExists(claimKey))
				require.Equal(t, uint32(0), env.OwnerCount(owner))
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("XChainBridge")
			env.Close()
			witness := jtx.NewAccount("xchain-attest-witness")
			second := jtx.NewAccount("xchain-attest-second")
			quorum := test.quorum
			if quorum == 0 {
				quorum = 1
			}
			bridge, door, owner := newAttestationBridge(t, env, quorum, witness, second)
			zero := jtx.NewAccountWithAddress("zero", protocol.ZeroAccount)
			if test.zeroFunded {
				env.InsertZeroAccount()
				env.Close()
			}

			source := owner.Address
			claim := xchaintx.NewXChainCreateClaimID(owner.Address, bridge, txcore.NewXRPAmount(0), source)
			if test.emptyClaimSrc {
				claim.OtherChainSource = ""
				claim.SetPresentFields(map[string]bool{"OtherChainSource": true})
			}
			jtx.RequireTxSuccess(t, env.SubmitSignedBinary(claim))
			env.Close()
			claimKey := keylet.XChainClaimID(claimBridgeKey(t, bridge), 1)

			destination := ""
			if test.withDestination {
				destination = owner.Address
			}
			attestation := newClaimAttestation(t, witness, witness, bridge, 1, source, destination,
				txcore.NewXRPAmount(dropsPerXRP))
			fields := map[string]*string{
				"OtherChainSource":         &attestation.OtherChainSource,
				"AttestationRewardAccount": &attestation.AttestationRewardAccount,
				"AttestationSignerAccount": &attestation.AttestationSignerAccount,
				"Destination":              &attestation.Destination,
			}
			*fields[test.field] = protocol.ZeroAccount
			signClaimAttestation(t, attestation, witness)
			*fields[test.field] = ""
			attestation.SetPresentFields(map[string]bool{test.field: true})

			beforeSequence, beforeBalance := env.Seq(witness), env.Balance(witness)
			beforeDoor, beforeZero := env.Balance(door), env.Balance(zero)
			result := env.SubmitSignedBinary(attestation)

			if test.wantCode == "tesSUCCESS" {
				jtx.RequireTxSuccess(t, result)
			} else {
				jtx.RequireTxClaimed(t, result, test.wantCode)
			}
			require.Equal(t, beforeSequence+1, env.Seq(witness))
			require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(witness))
			transferred := uint64(0)
			if test.zeroFunded {
				transferred = uint64(dropsPerXRP)
			}
			require.Equal(t, beforeDoor-transferred, env.Balance(door))
			require.Equal(t, beforeZero+transferred, env.Balance(zero))
			test.check(t, env, claimKey, owner)
		})
	}
}

func TestXChainAddAccountCreateAttestationPresentEmptyAccountField(t *testing.T) {
	for _, test := range []struct {
		field    string
		wantCode string
		stored   string
	}{
		{field: "OtherChainSource", wantCode: "tesSUCCESS"},
		{field: "Destination", wantCode: "tesSUCCESS", stored: "Destination"},
		{field: "AttestationRewardAccount", wantCode: "tesSUCCESS", stored: "AttestationRewardAccount"},
		{field: "AttestationSignerAccount", wantCode: "tecNO_PERMISSION"},
	} {
		t.Run(test.field, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("XChainBridge")
			env.Close()
			witness := jtx.NewAccount("xchain-attest-witness")
			second := jtx.NewAccount("xchain-attest-second")
			bridge, door, owner := newAttestationBridge(t, env, 2, witness, second)
			destination := jtx.NewAccount("xchain-attest-destination")

			attestation := newCreateAttestation(t, witness, witness, bridge, 1, owner.Address, destination.Address,
				txcore.NewXRPAmount(210*dropsPerXRP), txcore.NewXRPAmount(0))
			fields := map[string]*string{
				"OtherChainSource":         &attestation.OtherChainSource,
				"Destination":              &attestation.Destination,
				"AttestationRewardAccount": &attestation.AttestationRewardAccount,
				"AttestationSignerAccount": &attestation.AttestationSignerAccount,
			}
			*fields[test.field] = protocol.ZeroAccount
			signCreateAttestation(t, attestation, witness)
			*fields[test.field] = ""
			attestation.SetPresentFields(map[string]bool{test.field: true})

			beforeSequence, beforeBalance := env.Seq(witness), env.Balance(witness)
			beforeDoorOwners := env.OwnerCount(door)
			result := env.SubmitSignedBinary(attestation)

			require.Equal(t, beforeSequence+1, env.Seq(witness))
			require.Equal(t, beforeBalance-env.BaseFee(), env.Balance(witness))
			claimKey := keylet.XChainCreateAccountClaimID(claimBridgeKey(t, bridge), 1)
			if test.wantCode != "tesSUCCESS" {
				jtx.RequireTxClaimed(t, result, test.wantCode)
				require.False(t, env.LedgerEntryExists(claimKey))
				require.Equal(t, beforeDoorOwners, env.OwnerCount(door))
				return
			}
			jtx.RequireTxSuccess(t, result)
			require.Equal(t, beforeDoorOwners+1, env.OwnerCount(door))
			data, err := env.LedgerEntry(claimKey)
			require.NoError(t, err)
			var claim entry.XChainOwnedCreateAccountClaimID
			require.NoError(t, claim.Decode(data))
			attestations, err := claim.GetXChainCreateAccountAttestations()
			require.NoError(t, err)
			require.Len(t, attestations, 1)
			if test.stored != "" {
				require.Equal(t, protocol.ZeroAccount, storedProofAccount(t, env, claimKey,
					"XChainCreateAccountAttestations", "XChainCreateAccountProofSig", test.stored))
			}
		})
	}
}

func claimAttestations(t *testing.T, env *jtx.TestEnv, claimKey keylet.Keylet) []entry.XChainClaimProofSigValue {
	t.Helper()
	data, err := env.LedgerEntry(claimKey)
	require.NoError(t, err)
	var claim entry.XChainOwnedClaimID
	require.NoError(t, claim.Decode(data))
	attestations, err := claim.GetXChainClaimAttestations()
	require.NoError(t, err)
	return attestations
}

func storedProofAccount(t *testing.T, env *jtx.TestEnv, key keylet.Keylet, array, proof, field string) string {
	t.Helper()
	data, err := env.LedgerEntry(key)
	require.NoError(t, err)
	fields, err := binarycodec.DecodeBytes(data)
	require.NoError(t, err)
	attestations, ok := fields[array].([]any)
	require.True(t, ok)
	require.Len(t, attestations, 1)
	element, ok := attestations[0].(map[string]any)
	require.True(t, ok)
	value, ok := element[proof].(map[string]any)
	require.True(t, ok)
	account, ok := value[field].(string)
	require.True(t, ok)
	return account
}
