package binarycodec

import (
	"testing"

	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/stretchr/testify/require"
)

func TestDecodeBytesGenericAcceptsTopLevelObjectEndMarker(t *testing.T) {
	wire, err := EncodeBytes(map[string]any{"Sequence": uint32(1)})
	require.NoError(t, err)
	wire = append(wire, binarytypes.ObjectEndMarker)

	decoded, err := DecodeBytesGeneric(wire)
	require.NoError(t, err)
	require.Equal(t, uint32(1), decoded["Sequence"])

	_, err = DecodeBytes(wire)
	require.Error(t, err)
}

func TestDecodeBytesGenericPreservesRawOverCapAmount(t *testing.T) {
	const issuanceID = "1234567890abcdef1234567890abcdef1234567890abcdef"
	raw := binarytypes.RawMPTValue{Magnitude: 1 << 63}
	wire, err := EncodeDecodedFields(map[string]any{
		"Amount": map[string]any{
			"value":           raw,
			"mpt_issuance_id": issuanceID,
		},
	})
	require.NoError(t, err)

	decoded, err := DecodeBytesGeneric(wire)
	require.NoError(t, err)
	amount, ok := decoded["Amount"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, raw, amount["value"])
}

func TestDecodeBytesGenericPreservesUnknownTransactionType(t *testing.T) {
	wire := []byte{0x12, 0x7f, 0xff}
	decoded, err := DecodeBytesGeneric(wire)
	require.NoError(t, err)
	require.Equal(t, 32767, decoded["TransactionType"])

	_, err = DecodeBytes(wire)
	require.Error(t, err)
}
