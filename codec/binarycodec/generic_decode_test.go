package binarycodec

import (
	"testing"

	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/stretchr/testify/require"
)

// rippled 3.5.0 rejects an end-of-object marker in any top-level STObject,
// generic objects included (STObject.cpp:229-235).
func TestDecodeBytesGenericRejectsTopLevelObjectEndMarker(t *testing.T) {
	wire, err := EncodeBytes(map[string]any{"Sequence": uint32(1)})
	require.NoError(t, err)
	wire = append(wire, binarytypes.ObjectEndMarker)

	_, err = DecodeBytesGeneric(wire)
	require.Error(t, err)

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

func TestDecodeBytesGenericPreservesUnknownEnumCodes(t *testing.T) {
	for _, tt := range []struct {
		field string
		wire  []byte
		want  any
	}{
		{"TransactionType", []byte{0x12, 0x7f, 0xff}, 32767},
		{"LedgerEntryType", []byte{0x11, 0x7f, 0xff}, 32767},
		{"TransactionResult", []byte{0x03, 0x10, 0x01}, 1},
		{"PermissionValue", []byte{0x20, 0x34, 0xff, 0xff, 0xff, 0xff}, uint32(0xffffffff)},
	} {
		t.Run(tt.field, func(t *testing.T) {
			decoded, err := DecodeBytesGeneric(tt.wire)
			require.NoError(t, err)
			require.Equal(t, tt.want, decoded[tt.field])

			strict, err := DecodeBytes(tt.wire)
			if tt.field == "PermissionValue" {
				require.NoError(t, err)
				require.Equal(t, "4294967295", strict[tt.field])
			} else {
				require.Error(t, err)
			}
		})
	}
}
