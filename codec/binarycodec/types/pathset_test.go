package types

import (
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/stretchr/testify/require"
)

func TestPathSet_FromJson(t *testing.T) {
	testcases := []struct {
		name   string
		input  any
		output []byte
		err    error
	}{
		{
			name: "fail - empty path set",
			input: []any{
				map[string]any{},
			},
			err: ErrInvalidPathSet,
		},
		{
			name: "fail - invalid path set",
			input: []any{
				[]any{
					map[string]any{},
				},
			},
			err: ErrInvalidPathSet,
		},
		{
			name: "pass - valid path set",
			input: []any{
				[]any{
					map[string]any{
						"account":  "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
						"currency": "USD",
						"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
					},
				},
			},
			// Correct encoding without padding (matches xrpl.js)
			output: []byte{0x31, 0xb5, 0xf7, 0x62, 0x79, 0x8a, 0x53, 0xd5, 0x43, 0xa0, 0x14, 0xca, 0xf8, 0xb2, 0x97, 0xcf, 0xf8, 0xf2, 0xf9, 0x37, 0xe8, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0xb5, 0xf7, 0x62, 0x79, 0x8a, 0x53, 0xd5, 0x43, 0xa0, 0x14, 0xca, 0xf8, 0xb2, 0x97, 0xcf, 0xf8, 0xf2, 0xf9, 0x37, 0xe8, 0x0},
			err:    nil,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			pathset := PathSet{}
			act, err := pathset.FromJSON(tc.input)
			if tc.err != nil {
				require.Error(t, err)
				require.Equal(t, tc.err, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.output, act)
		})
	}
}

func TestPathSet_ToJson(t *testing.T) {
	testcases := []struct {
		name     string
		malleate func(t *testing.T) *serdes.BinaryParser
		output   any
		err      error
	}{
		{
			name: "fail - empty blob underflows",
			malleate: func(t *testing.T) *serdes.BinaryParser {
				// rippled reads the type byte unconditionally (STPathSet.cpp:67), so
				// an empty blob underflows before any terminator is seen.
				return serdes.NewBinaryParser(nil, definitions.Get())
			},
			err: serdes.ErrParserOutOfBound,
		},
		{
			name: "pass - valid path set",
			malleate: func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser([]byte{0x31, 0xb5, 0xf7, 0x62, 0x79, 0x8a, 0x53, 0xd5, 0x43, 0xa0, 0x14, 0xca, 0xf8, 0xb2, 0x97, 0xcf, 0xf8, 0xf2, 0xf9, 0x37, 0xe8, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0xb5, 0xf7, 0x62, 0x79, 0x8a, 0x53, 0xd5, 0x43, 0xa0, 0x14, 0xca, 0xf8, 0xb2, 0x97, 0xcf, 0xf8, 0xf2, 0xf9, 0x37, 0xe8, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0}, definitions.Get())
			},
			output: []any{
				[]any{
					map[string]any{
						"account":  "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
						"currency": "USD",
						"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
						"type":     49, // 0x31 = TYPE_ACCOUNT (0x01) | TYPE_CURRENCY (0x10) | TYPE_ISSUER (0x20)
					},
				},
			},
			err: nil,
		},
		{
			name: "pass - zero account and issuer are omitted from canonical JSON",
			malleate: func(t *testing.T) *serdes.BinaryParser {
				input := append([]byte{typeAccount | typeIssuer}, make([]byte, 40)...)
				input = append(input, pathsetEndByte)
				return serdes.NewBinaryParser(input, definitions.Get())
			},
			output: []any{
				[]any{map[string]any{"type": 0}},
			},
			err: nil,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			pathset := PathSet{}
			act, err := pathset.ToJSON(tc.malleate(t))
			if tc.err != nil {
				require.Error(t, err)
				require.Equal(t, tc.err, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.output, act)
		})
	}
}

func TestIsPathStep(t *testing.T) {
	tt := []struct {
		description string
		input       map[string]any
		expected    bool
	}{
		{
			description: "represents valid path step",
			input: map[string]any{
				"account":  "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"currency": "USD",
				"issuer":   "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			},
			expected: true,
		},
		{
			description: "represents valid path step",
			input: map[string]any{
				"account":  "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"currency": "USD",
			},
			expected: true,
		},
		{
			description: "represents invalid path step",
			input:       map[string]any{},
			expected:    false,
		},
	}

	for _, tc := range tt {
		t.Run(tc.description, func(t *testing.T) {
			require.Equal(t, tc.expected, isPathStep(tc.input))
		})
	}
}

func TestNewPathStep(t *testing.T) {
	tt := []struct {
		description string
		input       map[string]any
		expected    []byte
	}{
		{
			description: "created valid path step",
			input: map[string]any{
				"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
				"currency": "USD",
				"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
			},
			expected: []byte{0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d},
		},
	}

	for _, tc := range tt {
		t.Run(tc.description, func(t *testing.T) {
			actual, err := (PathSet{}).newPathStep(tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestNewPath(t *testing.T) {
	tt := []struct {
		description string
		input       []any
		expected    []byte
	}{
		{
			description: "created valid path",
			input: []any{
				map[string]any{
					"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
					"currency": "USD",
					"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
				},
				map[string]any{
					"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
					"currency": "USD",
					"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
				},
			},
			expected: []byte{0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d, 0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d},
		},
	}

	for _, tc := range tt {
		t.Run(tc.description, func(t *testing.T) {
			actual, err := (PathSet{}).newPath(tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestNewPath_Empty(t *testing.T) {
	// rippled's STPathSet parser rejects empty inner paths; match that.
	_, err := (PathSet{}).newPath([]any{})
	require.ErrorIs(t, err, ErrInvalidPathSet)
}

func TestNewPathSet(t *testing.T) {
	tt := []struct {
		description string
		input       []any
		expected    []byte
	}{
		{
			description: "created valid path set with multiple paths",
			input: []any{
				[]any{
					map[string]any{
						"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
						"currency": "USD",
						"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
					},
					map[string]any{
						"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
						"currency": "USD",
						"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
					},
				},
				[]any{
					map[string]any{
						"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
						"currency": "USD",
						"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
					},
					map[string]any{
						"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
						"currency": "USD",
						"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
					},
				},
				[]any{
					map[string]any{
						"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
						"currency": "USD",
						"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
					},
					map[string]any{
						"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
						"currency": "USD",
						"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
					},
				},
			},
			// Correct encoding without padding between paths (matches xrpl.js)
			expected: []byte{0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d, 0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d, 0xff, 0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d, 0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d, 0xff, 0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d, 0x31, 0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d, 0x0},
		},
	}

	for _, tc := range tt {
		t.Run(tc.description, func(t *testing.T) {
			actual, err := (PathSet{}).newPathSet(tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.expected, actual)
		})
	}
}

// TestPathSetMPTRoundTrip exercises the MPTokensV2 TypeMpt (0x40) path-element
// bit: a step carrying an mpt_issuance_id serializes the 24-byte id and decodes
// back to the same JSON. It also asserts the mutual-exclusion reject when both
// currency and mpt_issuance_id are present.
func TestPathSetMPTRoundTrip(t *testing.T) {
	const mptID = "0102030405060708090a0b0c0d0e0f101112131415161718"
	const canonicalMPTID = "0102030405060708090A0B0C0D0E0F101112131415161718"
	acct := "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN"

	input := []any{[]any{
		map[string]any{"account": acct, "mpt_issuance_id": mptID},
	}}

	encoded, err := PathSet{}.FromJSON(input)
	require.NoError(t, err)

	// Layout: type byte (account|mpt = 0x41), 20-byte account, 24-byte id, 0x00.
	require.Equal(t, byte(typeAccount|typeMPT), encoded[0])
	require.Equal(t, byte(pathsetEndByte), encoded[len(encoded)-1])
	require.Len(t, encoded, 1+20+MPTIssuanceIDByteLength+1)

	parser := serdes.NewBinaryParser(encoded, definitions.Get())
	decoded, err := PathSet{}.ToJSON(parser)
	require.NoError(t, err)

	paths, ok := decoded.([]any)
	require.True(t, ok)
	require.Len(t, paths, 1)
	step := paths[0].([]any)[0].(map[string]any)
	require.Equal(t, acct, step["account"])
	require.Equal(t, canonicalMPTID, step["mpt_issuance_id"])
	require.Equal(t, typeAccount|typeMPT, step["type"])
	require.NotContains(t, step, "type_hex")
	require.Nil(t, step["currency"])

	reencoded, err := PathSet{}.FromJSON(decoded)
	require.NoError(t, err)
	require.Equal(t, encoded, reencoded)
}

// TestPathSetMPTAndCurrencyRejected mirrors rippled's reject of a path element
// carrying both a currency and an MPT id (STPathSet.cpp:95-96).
func TestPathSetMPTAndCurrencyRejected(t *testing.T) {
	input := []any{[]any{
		map[string]any{"currency": "USD", "mpt_issuance_id": "0102030405060708090A0B0C0D0E0F101112131415161718"},
	}}
	_, err := PathSet{}.FromJSON(input)
	require.ErrorIs(t, err, ErrBadPathElementMPTCurrency)
}

func TestParsePathStep(t *testing.T) {
	tt := []struct {
		name        string
		dataType    byte
		malleate    func(t *testing.T) *serdes.BinaryParser
		expected    map[string]any
		expectedErr error
	}{
		{
			name:     "fail - bad path element type bits",
			dataType: 0x02,
			malleate: func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser(nil, definitions.Get())
			},
			expectedErr: ErrBadPathElement,
		},
		{
			name:     "fail - MPT and Currency both set",
			dataType: typeCurrency | typeMPT,
			malleate: func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser(nil, definitions.Get())
			},
			expectedErr: ErrBadPathElementMPTCurrency,
		},
		{
			name:     "pass - parse MPT path step",
			dataType: typeMPT,
			malleate: func(t *testing.T) *serdes.BinaryParser {
				id := make([]byte, MPTIssuanceIDByteLength)
				for i := range id {
					id[i] = byte(i + 1)
				}
				return serdes.NewBinaryParser(id, definitions.Get())
			},
			expected: map[string]any{
				"mpt_issuance_id": "0102030405060708090A0B0C0D0E0F101112131415161718",
			},
		},
		{
			name:     "fail - truncated account field",
			dataType: typeAccount,
			malleate: func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser([]byte{0x01, 0x02}, definitions.Get())
			},
			expectedErr: serdes.ErrParserOutOfBound,
		},
		{
			name:     "pass - successfully parse path step",
			dataType: 0x31,
			malleate: func(t *testing.T) *serdes.BinaryParser {
				return serdes.NewBinaryParser([]byte{0x88, 0xa5, 0xa5, 0x7c, 0x82, 0x9f, 0x40, 0xf2, 0x5e, 0xa8, 0x33, 0x85, 0xbb, 0xde, 0x6c, 0x3d, 0x8b, 0x4c, 0xa0, 0x82, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x55, 0x53, 0x44, 0x0, 0x0, 0x0, 0x0, 0x0, 0x52, 0xc7, 0xf0, 0x1a, 0xd1, 0x3b, 0x3c, 0xa9, 0xc1, 0xd1, 0x33, 0xfa, 0x8f, 0x34, 0x82, 0xd2, 0xef, 0x8, 0xfa, 0x7d}, definitions.Get())
			},
			expected: map[string]any{
				"account":  "rDTXLQ7ZKZVKz33zJbHjgVShjsBnqMBhmN",
				"currency": "USD",
				"issuer":   "r3Y6vCE8XqfZmYBRngy22uFYkmz3y9eCRA",
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePathStep(tc.malleate(t), tc.dataType)
			if tc.expectedErr != nil {
				require.ErrorIs(t, err, tc.expectedErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expected, got)
		})
	}
}

// TestPathSetToJSON_TrailingEmptyPath guards the #710 regression: a 0xFF boundary
// followed straight by the 0x00 terminator is an empty trailing path that rippled
// rejects ("empty path") but the previous nested-loop decoder silently dropped,
// re-encoding one byte shorter. A canonically terminated single path still
// decodes; a path-boundary-then-terminator is rejected.
func TestPathSetToJSON_TrailingEmptyPath(t *testing.T) {
	acct := make([]byte, 20)
	step := append([]byte{typeAccount}, acct...)

	tt := []struct {
		name  string
		input []byte
		err   error
	}{
		{
			name:  "pass - single path then terminator",
			input: append(append([]byte{}, step...), pathsetEndByte),
		},
		{
			name:  "fail - path then boundary then terminator (empty trailing path)",
			input: append(append(append([]byte{}, step...), pathSeparatorByte), pathsetEndByte),
			err:   ErrEmptyPath,
		},
		{
			name:  "fail - boundary then terminator (empty leading path)",
			input: []byte{pathSeparatorByte, pathsetEndByte},
			err:   ErrEmptyPath,
		},
		{
			name:  "fail - no terminator before end of data",
			input: append([]byte{}, step...),
			err:   serdes.ErrParserOutOfBound,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			p := serdes.NewBinaryParser(tc.input, definitions.Get())
			got, err := PathSet{}.ToJSON(p)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Len(t, got, 1)
		})
	}
}
