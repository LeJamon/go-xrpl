package openledger_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	binarycodec "github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

const openLedgerTestAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

func encodeOpenLedgerVLBase(t *testing.T, field string) []byte {
	t.Helper()

	fields := map[string]any{
		"TransactionType": "PaymentChannelCreate",
		"Account":         openLedgerTestAccount,
		"Destination":     openLedgerTestAccount,
		"Amount":          "1",
		"Fee":             "10",
		"Sequence":        uint32(1),
		"SettleDelay":     uint32(1),
		"PublicKey":       "00",
		"SigningPubKey":   "00",
	}
	if field == "MemoData" {
		fields["TransactionType"] = "Payment"
		delete(fields, "PublicKey")
		delete(fields, "SettleDelay")
		fields["Memos"] = []map[string]any{{
			"Memo": map[string]any{"MemoData": "00"},
		}}
	}

	blob, err := binarycodec.EncodeBytes(fields)
	require.NoError(t, err)
	return blob
}

func replaceVLEncodedField(t *testing.T, blob []byte, field string, prefix, payload []byte) []byte {
	t.Helper()

	header, err := serdes.DefaultFieldIDCodec().Encode(field)
	require.NoError(t, err)
	marker := make([]byte, 0, len(header)+2)
	marker = append(marker, header...)
	marker = append(marker, 0x01, 0x00)
	fieldOffset := bytes.Index(blob, marker)
	require.NotEqual(t, -1, fieldOffset, "encoded %s field marker", field)

	fieldValue := make([]byte, 0, len(header)+len(prefix)+len(payload))
	fieldValue = append(fieldValue, header...)
	fieldValue = append(fieldValue, prefix...)
	fieldValue = append(fieldValue, payload...)

	result := make([]byte, 0, len(blob)-len(marker)+len(fieldValue))
	result = append(result, blob[:fieldOffset]...)
	result = append(result, fieldValue...)
	result = append(result, blob[fieldOffset+len(marker):]...)
	return result
}

func TestParsePendingTxAtLengthLimit(t *testing.T) {
	for _, field := range []string{"PublicKey", "MemoData"} {
		t.Run(field, func(t *testing.T) {
			base := encodeOpenLedgerVLBase(t, field)
			// Replace the original length prefix and one-byte value with a three-byte prefix.
			payload := bytes.Repeat([]byte{0xA5}, tx.MaxVLLength-len(base)-1)
			prefix, err := tx.EncodeVL(len(payload))
			require.NoError(t, err)
			blob := replaceVLEncodedField(t, base, field, prefix, payload)
			require.Len(t, blob, tx.MaxVLLength)
			_, err = openledger.ParsePendingTx(append(blob, 0))
			require.EqualError(t, err, "temMALFORMED: transaction length invalid")
			pending, err := openledger.ParsePendingTx(blob)
			require.NoError(t, err)
			require.Equal(t, blob, pending.Blob)

			wantHash := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), blob)
			require.Equal(t, wantHash, pending.Hash)

			preimage, err := tx.SerializeTransaction(pending.Parsed)
			require.NoError(t, err)
			require.Equal(t, blob, preimage)
			computedHash, err := tx.ComputeTransactionHash(pending.Parsed)
			require.NoError(t, err)
			require.Equal(t, wantHash, computedHash)

			fields, err := pending.Parsed.Flatten()
			require.NoError(t, err)
			signingHex, err := binarycodec.EncodeForSigning(fields)
			require.NoError(t, err)
			signingPreimage, err := hex.DecodeString(signingHex)
			require.NoError(t, err)
			wantSigningPreimage := make([]byte, 0, len(protocol.HashPrefixTxSign().Bytes())+len(blob))
			wantSigningPreimage = append(wantSigningPreimage, protocol.HashPrefixTxSign().Bytes()...)
			wantSigningPreimage = append(wantSigningPreimage, blob...)
			require.Equal(t, wantSigningPreimage, signingPreimage)
		})
	}
}
