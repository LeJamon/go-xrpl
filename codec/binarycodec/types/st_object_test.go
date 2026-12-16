package types

import (
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/stretchr/testify/require"
)

func TestStObject_FromJson(t *testing.T) {
	tt := []struct {
		name        string
		input       any
		output      []byte
		expectedErr error
	}{
		{
			name:        "fail - input is not a map",
			input:       1,
			output:      nil,
			expectedErr: errors.New("not a valid json"),
		},
		// {}
		{
			name: "fail - not found error",
			input: map[string]any{
				"IncorrectField": 89,
				"Flags":          525288,
				"OfferSequence":  1752791,
			},
			output:      nil,
			expectedErr: errors.New("FieldName IncorrectField not found"),
		},
		{
			name: "pass - convert valid Json",
			input: map[string]any{
				"Fee":           "10",
				"Flags":         uint32(524288),
				"OfferSequence": uint32(1752791),
				"TakerGets":     "150000000000",
			},
			output:      []byte{0x22, 0x0, 0x8, 0x0, 0x0, 0x20, 0x19, 0x0, 0x1a, 0xbe, 0xd7, 0x65, 0x40, 0x0, 0x0, 0x22, 0xec, 0xb2, 0x5c, 0x0, 0x68, 0x40, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0xa},
			expectedErr: nil,
		},
		{
			name: "pass - convert valid STObject with variable length",
			input: map[string]any{
				"TransactionType":   "Payment",
				"TransactionResult": 0,
				"Fee":               "10",
				"Flags":             uint32(524288),
				"OfferSequence":     uint32(1752791),
				"TakerGets":         "150000000000",
			},
			output:      []byte{0x12, 0x0, 0x0, 0x22, 0x0, 0x8, 0x0, 0x0, 0x20, 0x19, 0x0, 0x1a, 0xbe, 0xd7, 0x65, 0x40, 0x0, 0x0, 0x22, 0xec, 0xb2, 0x5c, 0x0, 0x68, 0x40, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0xa, 0x3, 0x10, 0x0},
			expectedErr: nil,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			serializer := serdes.NewBinarySerializer(serdes.NewFieldIDCodec(definitions.Get()))
			stObject := NewSTObject(serializer)

			got, err := stObject.FromJSON(tc.input)
			if tc.expectedErr != nil {
				require.EqualError(t, err, tc.expectedErr.Error())
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.output, got)
			}
		})
	}
}

func TestStObject_ToJson(t *testing.T) {
	defs := definitions.Get()

	testcases := []struct {
		name        string
		malleate    func(t *testing.T) *serdes.BinaryParser
		output      any
		expectedErr error
	}{
		{
			"fail - binary parser read field error",
			func(t *testing.T) *serdes.BinaryParser {
				// A structurally valid 3-byte header with no matching field.
				return serdes.NewBinaryParser([]byte{0, 200, 200}, defs)
			},
			nil,
			errors.New("ReadField error: FieldHeader {200 200} not found"),
		},
		{
			"reject top-level object end marker",
			func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser([]byte{ObjectEndMarker}, defs)
			},
			nil,
			errStrayEndMarker,
		},
		{
			"pass - convert valid STObject",
			func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser([]byte{0x22, 0x0, 0x8, 0x0, 0x0, 0x20, 0x19, 0x0, 0x1a, 0xbe, 0xd7, 0x65, 0x40, 0x0, 0x0, 0x22, 0xec, 0xb2, 0x5c, 0x0, 0x68, 0x40, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0xa}, defs)
			},
			map[string]any{
				"Fee":           "10",
				"Flags":         uint32(524288),
				"OfferSequence": uint32(1752791),
				"TakerGets":     "150000000000",
			},
			nil,
		},
		{
			"pass - convert valid STObject with variable length",
			func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser([]byte{0x12, 0x0, 0x0, 0x22, 0x0, 0x8, 0x0, 0x0, 0x20, 0x19, 0x0, 0x1a, 0xbe, 0xd7, 0x65, 0x40, 0x0, 0x0, 0x22, 0xec, 0xb2, 0x5c, 0x0, 0x68, 0x40, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0xa, 0x3, 0x10, 0x0}, defs)
			},
			map[string]any{
				"TransactionType":   "Payment",
				"TransactionResult": "tesSUCCESS",
				"Fee":               "10",
				"Flags":             uint32(524288),
				"OfferSequence":     uint32(1752791),
				"TakerGets":         "150000000000",
			},
			nil,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			parser := tc.malleate(t)
			stObject := NewSTObject(serdes.NewBinarySerializer(serdes.NewFieldIDCodec(definitions.Get())))
			got, err := stObject.ToJSON(parser)
			if tc.expectedErr != nil {
				require.EqualError(t, err, tc.expectedErr.Error())
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.output, got)
			}
		})
	}
}

func TestSTObjectToJSONTracksFieldOrderOnlyForRegisteredTemplates(t *testing.T) {
	input := map[string]any{
		"PublicKey":       "",
		"MasterSignature": "",
		"Sequence":        uint32(1),
	}
	serializer := serdes.NewBinarySerializer(serdes.NewFieldIDCodec(definitions.Get()))
	wire, err := NewSTObject(serializer).FromJSON(input)
	require.NoError(t, err)

	decode := func(templateName string) []string {
		parser := serdes.NewBinaryParser(wire, definitions.Get())
		stObject := NewSTObject(serdes.NewBinarySerializer(serdes.NewFieldIDCodec(definitions.Get())))
		_, fieldOrder, err := stObject.toJSON(parser, 0, templateName)
		require.NoError(t, err)
		return fieldOrder
	}

	require.Nil(t, decode(""))
	require.Equal(t, []string{"Sequence", "PublicKey", "MasterSignature"}, decode("Manifest"))
}

func TestCollectObjectFields(t *testing.T) {
	for _, tc := range []struct {
		input map[string]any
		order []string
	}{
		{
			map[string]any{"TransactionType": 1, "TransactionResult": 0, "IndexNext": 5100000, "SourceTag": 1232, "LedgerEntryType": 1},
			[]string{"LedgerEntryType", "TransactionType", "SourceTag", "IndexNext", "TransactionResult"},
		},
		{
			map[string]any{"Account": "rMBzp8CgpE441cp5PVyA9rpVV7oT8hP3ys", "TransferRate": 4234, "Expiration": 23},
			[]string{"Expiration", "TransferRate", "Account"},
		},
	} {
		for _, capacity := range []int{0, len(tc.input)} {
			fields, err := collectObjectFields(make([]objectField, 0, capacity), tc.input)
			require.NoError(t, err)
			require.Len(t, fields, len(tc.order))
			for i, name := range tc.order {
				require.Equal(t, getFieldInstance(t, name), *fields[i].def)
				require.Equal(t, tc.input[name], fields[i].value)
			}
		}
	}
}
