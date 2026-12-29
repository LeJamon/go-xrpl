package xchain_test

import (
	"encoding/hex"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/signerlist"
	xchaintx "github.com/LeJamon/go-xrpl/internal/tx/xchain"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// submitDecodedWire encodes a transaction the way the binary decoder would and
// applies the parsed bytes unchanged. JSON input cannot express a zero-length
// bridge door, so these transactions only arrive in binary.
func submitDecodedWire(t *testing.T, env *jtx.TestEnv, signer *jtx.Account, transaction txcore.Transaction) jtx.TxResult {
	t.Helper()
	common := transaction.GetCommon()
	sequence := env.Seq(signer)
	common.Sequence = &sequence
	common.Fee = strconv.FormatUint(env.BaseFee(), 10)
	common.SigningPubKey = signer.PublicKeyHex()
	flat, err := transaction.Flatten()
	require.NoError(t, err)
	blob, err := binarycodec.EncodeDecodedFields(flat)
	require.NoError(t, err)
	parsed, err := txcore.ParseFromBinary(blob)
	require.NoError(t, err)
	require.Equal(t, blob, parsed.GetRawBytes())
	return env.SubmitWithOptions(parsed, jtx.SubmitOptions{
		SkipFee: true, SkipSequence: true, SkipNetworkID: true, SkipSignature: true,
	})
}

func requireEntryLockingDoor(t *testing.T, env *jtx.TestEnv, key keylet.Keylet, want string) {
	t.Helper()
	data, err := env.LedgerEntry(key)
	require.NoError(t, err)
	decoded, err := binarycodec.DecodeBytes(data)
	require.NoError(t, err)
	bridge, ok := decoded["XChainBridge"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, want, bridge["LockingChainDoor"])
	reencoded, err := binarycodec.EncodeDecodedFields(decoded)
	require.NoError(t, err)
	require.Equal(t, data, reencoded)
}

func signDecodedClaimAttestation(t *testing.T, att *xchaintx.XChainAddClaimAttestation, witness *jtx.Account) {
	t.Helper()
	message, err := binarycodec.EncodeDecodedFields(map[string]any{
		"XChainClaimID":            strconv.FormatUint(att.XChainClaimID, 16),
		"Amount":                   amountJSON(t, att.Amount),
		"OtherChainSource":         att.OtherChainSource,
		"AttestationRewardAccount": att.AttestationRewardAccount,
		"WasLockingChainSend":      att.WasLockingChainSend,
		"Destination":              att.Destination,
		"XChainBridge":             bridgeJSON(att.XChainBridge),
	})
	require.NoError(t, err)
	signature, err := (secp256k1.Algorithm{}).SignBytes(message, witness.PrivateKey)
	require.NoError(t, err)
	att.PublicKey = witness.PublicKeyHex()
	att.Signature = strings.ToUpper(hex.EncodeToString(signature))
}

func TestXChainCreateBridgeLockingIssuer(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		reward, minimum          int64
		canonical, old, disabled bool
		want                     string
	}{
		{name: "zero reward", want: "temXCHAIN_BRIDGE_BAD_ISSUES"},
		{name: "positive reward", reward: 1_000_000, want: "temXCHAIN_BRIDGE_BAD_ISSUES"},
		{name: "with minimum", minimum: 20_000_000, want: "temXCHAIN_BRIDGE_BAD_ISSUES"},
		{name: "canonical", canonical: true, reward: 7, minimum: 10_000_000, want: "temXCHAIN_BRIDGE_BAD_ISSUES"},
		{name: "before cleanup", old: true, want: "temXCHAIN_BRIDGE_BAD_ISSUES"},
		{name: "negative reward", reward: -1, want: "temXCHAIN_BRIDGE_BAD_REWARD_AMOUNT"},
		{name: "negative minimum", minimum: -1, want: "temXCHAIN_BRIDGE_BAD_MIN_ACCOUNT_CREATE_AMOUNT"},
		{name: "disabled", disabled: true, want: "temDISABLED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			if tc.old {
				env.DisableFeature("fixCleanup3_5_0")
			}
			if tc.disabled {
				env.DisableFeature("XChainBridge")
			} else {
				env.EnableFeature("XChainBridge")
			}
			for _, name := range []string{"cross-depositor", "other-fiat"} {
				env.FundAmount(jtx.NewAccount(name), 1_000_000_000)
			}
			env.CloseToParentCloseTime(835360800)
			env.EnableOpenLedgerReplay()
			root := env.MasterAccount()
			spec := xchaintx.XChainBridge{LockingChainDoor: protocol.ZeroAccount, IssuingChainDoor: root.Address, LockingChainIssue: txcore.Asset{Currency: "XRP"}, IssuingChainIssue: txcore.Asset{Currency: "XRP"}}
			create := xchaintx.NewXChainCreateBridge(root.Address, spec, txcore.NewXRPAmount(tc.reward))
			if tc.minimum != 0 {
				minAmount := txcore.NewXRPAmount(tc.minimum)
				create.MinAccountCreateAmount = &minAmount
			}
			if tc.canonical {
				create.SetFlags(txcore.TfFullyCanonicalSig)
			}
			balance, seq, owners := env.Balance(root), env.Seq(root), env.OwnerCount(root)
			before, err := env.Ledger().StateMapHash()
			require.NoError(t, err)
			res := env.SubmitSignedBinary(create)
			jtx.RequireTxFail(t, res, tc.want)
			require.Zero(t, res.Fee)
			require.Nil(t, res.Metadata)
			after, err := env.Ledger().StateMapHash()
			require.NoError(t, err)
			require.Equal(t, before, after)
			env.Close()
			require.Equal(t, balance, env.Balance(root))
			require.Equal(t, seq, env.Seq(root))
			require.Equal(t, owners, env.OwnerCount(root))
			require.Zero(t, env.LastClosedLedger().TxCount())
			bridge := keylet.Bridge(root.ID, [20]byte{})
			require.False(t, env.LedgerEntryExists(bridge))
			jtx.RequireOwnerDirectoryContains(t, env, root, bridge.Key, false)
		})
	}
}

func TestXChainLockingDoorControls(t *testing.T) {
	for _, funded := range []bool{false, true} {
		t.Run(strconv.FormatBool(funded), func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			env.EnableFeature("XChainBridge")
			root := env.MasterAccount()
			remote := jtx.NewAccount("remote-door")
			if funded {
				env.Fund(remote)
			}
			env.Close()
			env.EnableOpenLedgerReplay()
			xrp := txcore.Asset{Currency: "XRP"}
			spec := xchaintx.XChainBridge{LockingChainDoor: remote.Address, IssuingChainDoor: root.Address, LockingChainIssue: xrp, IssuingChainIssue: xrp}
			create := func(b xchaintx.XChainBridge) jtx.TxResult {
				t.Helper()
				return env.SubmitSignedBinary(xchaintx.NewXChainCreateBridge(root.Address, b, txcore.NewXRPAmount(0)))
			}
			bad := spec
			bad.LockingChainDoor = root.Address
			jtx.RequireTxFail(t, create(bad), "temXCHAIN_EQUAL_DOOR_ACCOUNTS")
			bad = spec
			bad.LockingChainIssue = txcore.Asset{Currency: "USD", Issuer: remote.Address}
			jtx.RequireTxFail(t, create(bad), "temXCHAIN_BRIDGE_BAD_ISSUES")
			bad.IssuingChainIssue = txcore.Asset{Currency: "USD", Issuer: root.Address}
			jtx.RequireTxFail(t, create(bad), "temXCHAIN_BRIDGE_BAD_ISSUES")
			jtx.RequireTxSuccess(t, create(spec))
			env.Close()
			requireEntryLockingDoor(t, env, keylet.Bridge(root.ID, [20]byte{}), remote.Address)
			jtx.RequireTxClaimed(t, create(spec), "tecDUPLICATE")
			spec.LockingChainDoor = protocol.ZeroAccount
			jtx.RequireTxFail(t, create(spec), "temXCHAIN_BRIDGE_BAD_ISSUES")
		})
	}
}

func TestXChainZeroLengthLockingDoor(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeature("XChainBridge")
	env.Close()

	issuingDoor := env.MasterAccount()
	owner := jtx.NewAccount("xchain-zero-door-owner")
	witness := jtx.NewAccount("xchain-zero-door-witness")
	destination := jtx.NewAccount("xchain-zero-door-destination")
	source := jtx.NewAccount("xchain-zero-door-source")
	for _, account := range []*jtx.Account{owner, witness, destination} {
		env.FundAmount(account, uint64(5_000*dropsPerXRP))
	}
	env.Close()

	bridgeSpec := func(lockingDoor string) xchaintx.XChainBridge {
		return xchaintx.XChainBridge{
			LockingChainDoor:  lockingDoor,
			LockingChainIssue: txcore.Asset{Currency: "XRP"},
			IssuingChainDoor:  issuingDoor.Address,
			IssuingChainIssue: txcore.Asset{Currency: "XRP"},
		}
	}
	reward := txcore.NewXRPAmount(0)
	jtx.RequireTxFail(t, submitDecodedWire(t, env, issuingDoor,
		xchaintx.NewXChainCreateBridge(issuingDoor.Address, bridgeSpec(""), reward)), "temXCHAIN_BRIDGE_BAD_ISSUES")

	// Exercise claim handling against an existing entry with a defaulted door.
	jtx.RequireTxSuccess(t, env.Submit(xchaintx.NewXChainCreateBridge(issuingDoor.Address, bridgeSpec(source.Address), reward)))
	bridgeKey := keylet.Bridge(issuingDoor.ID, [20]byte{})
	data, err := env.LedgerEntry(bridgeKey)
	require.NoError(t, err)
	fields, err := binarycodec.DecodeBytes(data)
	require.NoError(t, err)
	fields["XChainBridge"] = bridgeJSON(bridgeSpec(""))
	data, err = binarycodec.EncodeDecodedFields(fields)
	require.NoError(t, err)
	require.NoError(t, env.Ledger().Update(bridgeKey, data))
	requireEntryLockingDoor(t, env, bridgeKey, "")

	signers := signerlist.NewSignerListSet(issuingDoor.Address, 1)
	signers.AddSigner(witness.Address, 1)
	jtx.RequireTxSuccess(t, env.Submit(signers))

	otherBridge := bridgeSpec("")
	otherBridge.IssuingChainDoor = ""
	require.Equal(t, "tecNO_ENTRY", submitDecodedWire(t, env, owner,
		xchaintx.NewXChainCreateClaimID(owner.Address, otherBridge, reward, source.Address)).Code)

	xrp, err := keylet.ParseCurrency("XRP")
	require.NoError(t, err)
	claimBridge := keylet.XChainBridge{LockingCurrency: xrp, IssuingDoor: issuingDoor.ID, IssuingCurrency: xrp}
	amount := txcore.NewXRPAmount(dropsPerXRP)

	for i, lockingDoor := range []string{"", protocol.ZeroAccount} {
		spec := bridgeSpec(lockingDoor)
		claimID := uint64(i + 1)
		jtx.RequireTxSuccess(t, submitDecodedWire(t, env, owner,
			xchaintx.NewXChainCreateClaimID(owner.Address, spec, reward, source.Address)))
		requireEntryLockingDoor(t, env, keylet.XChainClaimID(claimBridge, claimID), lockingDoor)

		att := xchaintx.NewXChainAddClaimAttestation(witness.Address, spec, claimID)
		att.OtherChainSource = source.Address
		att.Amount = amount
		att.AttestationRewardAccount = witness.Address
		att.AttestationSignerAccount = witness.Address
		att.Destination = destination.Address
		att.WasLockingChainSend = 1
		signDecodedClaimAttestation(t, att, witness)

		before := env.Balance(destination)
		jtx.RequireTxSuccess(t, submitDecodedWire(t, env, witness, att))
		require.Equal(t, before+uint64(dropsPerXRP), env.Balance(destination))
		require.False(t, env.LedgerEntryExists(keylet.XChainClaimID(claimBridge, claimID)))
	}
}
