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
		"WasLockingChainSend":      uint8(att.WasLockingChainSend),
		"Destination":              att.Destination,
		"XChainBridge":             bridgeJSON(att.XChainBridge),
	})
	require.NoError(t, err)
	signature, err := (secp256k1.Algorithm{}).SignBytes(message, witness.PrivateKey)
	require.NoError(t, err)
	att.PublicKey = witness.PublicKeyHex()
	att.Signature = strings.ToUpper(hex.EncodeToString(signature))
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
	jtx.RequireTxSuccess(t, submitDecodedWire(t, env, issuingDoor,
		xchaintx.NewXChainCreateBridge(issuingDoor.Address, bridgeSpec(""), reward)))
	requireEntryLockingDoor(t, env, keylet.Bridge(issuingDoor.ID, [20]byte{}), "")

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
