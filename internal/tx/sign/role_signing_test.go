package sign

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/ed25519"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func TestSigningPreservesLegacyMemoWrapper(t *testing.T) {
	fields, err := flattenForSigning(primarySignedTx(t))
	require.NoError(t, err)
	fields["Memos"] = []any{map[string]any{"TemplateEntry": map[string]any{"MemoData": "AB"}}}
	fromJSON, err := json.Marshal(fields)
	require.NoError(t, err)
	transaction, err := tx.ParseJSON(fromJSON)
	require.NoError(t, err)
	want, err := binarycodec.EncodeForSigning(fields)
	require.NoError(t, err)
	got, err := getSigningPayload(transaction)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestBoundSigningFieldsMatchWirePayloads(t *testing.T) {
	transaction := primarySignedTx(t)
	common := transaction.GetCommon()
	common.AddMemo("AB", "CD", "")
	raw, err := tx.SerializeTransaction(transaction)
	require.NoError(t, err)
	require.NoError(t, tx.BindRawBytes(transaction, raw))
	wire, err := binarycodec.DecodeBytesAllowOverCap(raw)
	require.NoError(t, err)
	fields, err := flattenForSigning(transaction)
	require.NoError(t, err)
	for _, signer := range []*string{nil, &common.Account} {
		for _, role := range []binarycodec.SigningRole{binarycodec.TransactionRole, binarycodec.CounterpartyRole, binarycodec.SponsorRole} {
			for _, cleanup := range []bool{false, true} {
				want, err := binarycodec.EncodeDecodedSigningFields(wire, signer, role, cleanup)
				require.NoError(t, err)
				got, err := encodeSigningFields(transaction, fields, signer, role, cleanup)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		}
	}
	common.Fee = "11"
	_, err = flattenForSigning(transaction)
	require.Error(t, err)
}

func TestRoleSigningHelpers(t *testing.T) {
	for _, algorithm := range []string{"ed25519", "secp256k1"} {
		t.Run(algorithm, func(t *testing.T) {
			entropy := make([]byte, 16)
			entropy[0] = 42
			var privateKey, publicKey string
			var err error
			if algorithm == "ed25519" {
				privateKey, publicKey, err = (ed25519.Algorithm{}).DeriveKeypair(entropy, false)
			} else {
				privateKey, publicKey, err = (secp256k1.Algorithm{}).DeriveKeypair(entropy, false)
			}
			require.NoError(t, err)
			transaction := primarySignedTx(t)
			fields, err := flattenForSigning(transaction)
			require.NoError(t, err)
			single, err := binarycodec.EncodeForSigning(fields)
			require.NoError(t, err)
			multi, err := binarycodec.EncodeForMultisigningTarget(fields, transaction.GetCommon().Account)
			require.NoError(t, err)
			for _, tc := range []struct {
				role         binarycodec.SigningRole
				singlePrefix string
				multiPrefix  string
			}{
				{binarycodec.CounterpartyRole, "43505400", "43504D00"},
				{binarycodec.SponsorRole, "53504E00", "53504D00"},
			} {
				for _, enabled := range []bool{false, true} {
					t.Run(fmt.Sprintf("%d/cleanup=%t", tc.role, enabled), func(t *testing.T) {
						rules := amendment.NewRules(nil)
						if enabled {
							rules = amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_4_0})
						}
						singlePayload, multiPayload := single, multi
						if enabled {
							singlePayload = tc.singlePrefix + single[8:]
							multiPayload = tc.multiPrefix + multi[8:]
						}
						signature, err := SignTransactionForRole(transaction, privateKey, tc.role, rules)
						require.NoError(t, err)
						verifyRoleHelperSignature(t, algorithm, singlePayload, publicKey, signature)
						if tc.role == binarycodec.CounterpartyRole {
							nested, err := SignCounterpartyWithRules(transaction, publicKey, privateKey, rules)
							require.NoError(t, err)
							require.Equal(t, publicKey, nested.SigningPubKey)
							require.Equal(t, signature, nested.TxnSignature)
						} else {
							nested, err := SignSponsorWithRules(transaction, publicKey, privateKey, rules)
							require.NoError(t, err)
							require.Equal(t, publicKey, nested.SigningPubKey)
							require.Equal(t, signature, nested.TxnSignature)
						}
						signature, err = SignTransactionForMultiSignRole(transaction, transaction.GetCommon().Account, privateKey, tc.role, rules)
						require.NoError(t, err)
						verifyRoleHelperSignature(t, algorithm, multiPayload, publicKey, signature)
						ordinary, err := SignTransactionForRole(transaction, privateKey, binarycodec.TransactionRole, rules)
						require.NoError(t, err)
						legacy, err := SignTransaction(transaction, privateKey)
						require.NoError(t, err)
						require.Equal(t, legacy, ordinary)
						after, err := getSigningPayload(transaction)
						require.NoError(t, err)
						require.Equal(t, single, after)
					})
				}
			}
		})
	}
}

func verifyRoleHelperSignature(t *testing.T, algorithm, payload, publicKey, signature string) {
	t.Helper()
	require.Equal(t, strings.ToUpper(signature), signature)
	message, err := hex.DecodeString(payload)
	require.NoError(t, err)
	if algorithm == "ed25519" {
		require.True(t, (ed25519.Algorithm{}).Validate(string(message), publicKey, signature))
	} else {
		require.True(t, (secp256k1.Algorithm{}).ValidateWithCanonicality(string(message), publicKey, signature, true))
	}
}

func TestNestedSignaturePresence(t *testing.T) {
	type signature interface {
		json.Unmarshaler
		HasField(string) bool
		MarkFieldPresent(string)
		ToMap() map[string]any
	}

	for name, sig := range map[string]signature{
		"counterparty": &tx.CounterpartySignature{},
		"sponsor":      &tx.SponsorSignature{},
	} {
		t.Run(name, func(t *testing.T) {
			sig.MarkFieldPresent("SigningPubKey")
			require.Equal(t, map[string]any{"SigningPubKey": ""}, sig.ToMap())

			require.NoError(t, json.Unmarshal([]byte(`{"TxnSignature":"","Signers":[]}`), sig))
			require.False(t, sig.HasField("SigningPubKey"))
			require.True(t, sig.HasField("TxnSignature"))
			require.True(t, sig.HasField("Signers"))
			want := map[string]any{"TxnSignature": "", "Signers": []map[string]any{}}
			require.Equal(t, want, sig.ToMap())

			require.Error(t, json.Unmarshal([]byte(`{"SigningPubKey":"AB","Signers":42}`), sig))
			require.Equal(t, want, sig.ToMap())
			require.NoError(t, json.Unmarshal([]byte("{}"), sig))
			require.Empty(t, sig.ToMap())
		})
	}
}
