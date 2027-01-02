//go:build cgo

package addresscodec

import (
	"errors"
	"testing"

	"github.com/LeJamon/go-xrpl/crypto"
	"github.com/LeJamon/go-xrpl/crypto/ed25519"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/stretchr/testify/require"
)

// TestSeedFromPassphrase tests seed generation from passphrases using rippled test vectors.
// These test vectors are from the rippled reference implementation.
func TestSeedFromPassphrase(t *testing.T) {
	testcases := []struct {
		name         string
		passphrase   string
		expectedSeed string
	}{
		{
			name:         "masterpassphrase - genesis account seed",
			passphrase:   "masterpassphrase",
			expectedSeed: "snoPBrXtMeMyMHUVTgbuqAfg1SUTb",
		},
		{
			name:         "Non-Random Passphrase",
			passphrase:   "Non-Random Passphrase",
			expectedSeed: "snMKnVku798EnBwUfxeSD8953sLYA",
		},
		{
			name:         "cookies excitement hand public - BIP39 style passphrase",
			passphrase:   "cookies excitement hand public",
			expectedSeed: "sspUXGrmjQhq6mgc24jiRuevZiwKT",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			// Generate seed bytes from passphrase using SHA512-Half (first 16 bytes)
			seedHash := sha512half.Sum([]byte(tc.passphrase))
			seedBytes := seedHash[:16]

			// Encode the seed using secp256k1 algorithm
			encodedSeed, err := EncodeSeed(seedBytes, secp256k1.Algorithm{})
			require.NoError(t, err, "EncodeSeed should not return an error")
			require.Equal(t, tc.expectedSeed, encodedSeed, "Encoded seed should match expected value")
		})
	}
}

// TestSeedDecode tests decoding of base58 encoded seeds.
func TestSeedDecode(t *testing.T) {
	testcases := []struct {
		name         string
		seed         string
		expectError  bool
		errorMessage string
	}{
		{
			name:        "valid seed - masterpassphrase",
			seed:        "snoPBrXtMeMyMHUVTgbuqAfg1SUTb",
			expectError: false,
		},
		{
			name:        "valid seed - Non-Random Passphrase",
			seed:        "snMKnVku798EnBwUfxeSD8953sLYA",
			expectError: false,
		},
		{
			name:        "valid seed - cookies excitement hand public",
			seed:        "sspUXGrmjQhq6mgc24jiRuevZiwKT",
			expectError: false,
		},
		{
			name:         "invalid seed - empty string",
			seed:         "",
			expectError:  true,
			errorMessage: ErrInvalidSeed.Error(),
		},
		{
			name:         "invalid seed - too short (missing last char)",
			seed:         "sspUXGrmjQhq6mgc24jiRuevZiwK",
			expectError:  true,
			errorMessage: ErrInvalidSeed.Error(),
		},
		{
			name:         "invalid seed - too long (extra char)",
			seed:         "sspUXGrmjQhq6mgc24jiRuevZiwKTT",
			expectError:  true,
			errorMessage: ErrInvalidSeed.Error(),
		},
		{
			name:         "invalid seed - invalid character O (not in XRP alphabet)",
			seed:         "sspOXGrmjQhq6mgc24jiRuevZiwKT",
			expectError:  true,
			errorMessage: ErrInvalidSeed.Error(),
		},
		{
			name:         "invalid seed - invalid character / (not in XRP alphabet)",
			seed:         "ssp/XGrmjQhq6mgc24jiRuevZiwKT",
			expectError:  true,
			errorMessage: ErrInvalidSeed.Error(),
		},
		{
			name:         "invalid seed - invalid checksum",
			seed:         "snoPBrXtMeMyMHUVTgbuqAfg1SUTa",
			expectError:  true,
			errorMessage: ErrInvalidSeed.Error(),
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeSeed(tc.seed)

			if tc.expectError {
				require.Error(t, err, "DecodeSeed should return an error for invalid seed")
				require.EqualError(t, err, tc.errorMessage, "Error message should match")
			} else {
				require.NoError(t, err, "DecodeSeed should not return an error for valid seed")
			}
		})
	}
}

// TestDecodeSeedValidation ensures DecodeSeed rejects malformed payloads
// instead of coercing them to a secp256k1 seed or panicking on short input.
// Mirrors rippled's parseBase58<Seed> which enforces the FamilySeed type
// prefix and an exact 16-byte length (Seed.cpp:88-93).
func TestDecodeSeedValidation(t *testing.T) {
	edPrefix := ed25519.Algorithm{}.FamilySeedPrefix()

	testcases := []struct {
		name string
		seed string
	}{
		{
			name: "secp256k1 prefix with body too short",
			seed: Base58CheckEncode(make([]byte, FamilySeedLength-1), FamilySeedPrefix),
		},
		{
			name: "secp256k1 prefix with body too long",
			seed: Base58CheckEncode(make([]byte, FamilySeedLength+1), FamilySeedPrefix),
		},
		{
			name: "ed25519 prefix with body too short",
			seed: Base58CheckEncode(make([]byte, FamilySeedLength-1), edPrefix...),
		},
		{
			name: "ed25519 prefix with body too long",
			seed: Base58CheckEncode(make([]byte, FamilySeedLength+1), edPrefix...),
		},
		{
			name: "wrong type prefix (classic address) with 16-byte body",
			seed: Base58CheckEncode(make([]byte, FamilySeedLength), AccountAddressPrefix),
		},
		{
			name: "wrong type prefix (node public key) with 16-byte body",
			seed: Base58CheckEncode(make([]byte, FamilySeedLength), NodePublicKeyPrefix),
		},
		{
			name: "short input - single payload byte",
			seed: Base58CheckEncode([]byte{}, FamilySeedPrefix),
		},
		{
			name: "short input - two payload bytes",
			seed: Base58CheckEncode([]byte{0x00}, FamilySeedPrefix),
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeSeed(tc.seed)
			require.EqualError(t, err, ErrInvalidSeed.Error())
		})
	}
}

// TestSeedRoundTrip tests that encoding and decoding seeds is reversible.
func TestSeedRoundTrip(t *testing.T) {
	testcases := []struct {
		name       string
		passphrase string
	}{
		{
			name:       "masterpassphrase",
			passphrase: "masterpassphrase",
		},
		{
			name:       "Non-Random Passphrase",
			passphrase: "Non-Random Passphrase",
		},
		{
			name:       "cookies excitement hand public",
			passphrase: "cookies excitement hand public",
		},
		{
			name:       "random test passphrase",
			passphrase: "this is a test passphrase for roundtrip",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			// Generate seed bytes from passphrase
			seedHash := sha512half.Sum([]byte(tc.passphrase))
			originalSeedBytes := seedHash[:16]

			// Encode the seed
			encodedSeed, err := EncodeSeed(originalSeedBytes, secp256k1.Algorithm{})
			require.NoError(t, err, "EncodeSeed should not return an error")

			// Decode the seed
			decodedSeedBytes, algo, err := DecodeSeed(encodedSeed)
			require.NoError(t, err, "DecodeSeed should not return an error")
			require.NotNil(t, algo, "Algorithm should not be nil")

			// Verify the seed bytes match
			require.Equal(t, originalSeedBytes, decodedSeedBytes, "Decoded seed should match original")
		})
	}
}

// TestSeedPrefixDetection tests that the correct algorithm is detected from encoded seeds.
func TestSeedPrefixDetection(t *testing.T) {
	testcases := []struct {
		name             string
		seed             string
		expectedAlgoType string
	}{
		{
			name:             "secp256k1 seed - starts with 's'",
			seed:             "snoPBrXtMeMyMHUVTgbuqAfg1SUTb",
			expectedAlgoType: "secp256k1",
		},
		{
			name:             "ed25519 seed - starts with 'sEd'",
			seed:             "sEdTzRkEgPoxDG1mJ6WkSucHWnMkm1H",
			expectedAlgoType: "ed25519",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			_, algo, err := DecodeSeed(tc.seed)
			require.NoError(t, err, "DecodeSeed should not return an error")
			require.NotNil(t, algo, "Algorithm should not be nil")

			// Check algorithm type by comparing with expected algorithm instances
			if tc.expectedAlgoType == "ed25519" {
				// ED25519 algorithm should match
				_, expectedAlgo := ed25519.Algorithm{}, ed25519.Algorithm{}
				require.Equal(t, expectedAlgo, algo, "Algorithm should be ED25519")
			} else {
				// SECP256K1 algorithm should match
				_, expectedAlgo := secp256k1.Algorithm{}, secp256k1.Algorithm{}
				require.Equal(t, expectedAlgo, algo, "Algorithm should be SECP256K1")
			}
		})
	}
}

func TestEncodeSeed(t *testing.T) {
	tt := []struct {
		name              string
		input             []byte
		inputEncodingType crypto.Algorithm
		expectedOutput    string
		expectedErr       error
	}{
		{
			name:              "pass - successful encode - ED25519",
			input:             []byte("yurtyurtyurtyurt"),
			inputEncodingType: ed25519.Algorithm{},
			expectedOutput:    "sEdTzRkEgPoxDG1mJ6WkSucHWnMkm1H",
			expectedErr:       nil,
		},
		{
			name:              "pass - successful encode - SECP256K1",
			input:             []byte("yurtyurtyurtyurt"),
			inputEncodingType: secp256k1.Algorithm{},
			expectedOutput:    "shPSkLzQNWfyXjZ7bbwgCky6twagA",
			expectedErr:       nil,
		},
		{
			name:              "pass - successful encode - ED25519 additional",
			input:             []byte("testingsomething"),
			inputEncodingType: ed25519.Algorithm{},
			expectedOutput:    "sEdTvLVDRVJsrUyBiCPTHDs46GUKQAr",
			expectedErr:       nil,
		},
		{
			name:              "pass - successful encode - SECP256K1 additional",
			input:             []byte("testingsomething"),
			inputEncodingType: secp256k1.Algorithm{},
			expectedOutput:    "shKMVJjV52uudwfS7HzzaiwmZqVeP",
			expectedErr:       nil,
		},
		{
			name:              "fail - unsuccessful encode - invalid entropy length",
			input:             []byte{0x00},
			inputEncodingType: ed25519.Algorithm{},
			expectedOutput:    "",
			expectedErr:       &EncodeLengthError{Instance: "Entropy", Input: len([]byte{0x00}), Expected: FamilySeedLength},
		},
		{
			name:              "fail - unsuccessful encode - invalid encoding type",
			input:             []byte("testingsomething"),
			inputEncodingType: nil,
			expectedOutput:    "",
			expectedErr:       ErrUnknownSeedEncoding,
		},
		{
			name:              "fail - invalid CryptoAlgorithm Uint type returns err",
			input:             []byte("testingsomething"),
			inputEncodingType: nil,
			expectedOutput:    "",
			expectedErr:       ErrUnknownSeedEncoding,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EncodeSeed(tc.input, tc.inputEncodingType)

			if tc.expectedErr != nil {
				require.EqualError(t, err, tc.expectedErr.Error())
			} else {
				require.Equal(t, tc.expectedOutput, got)
			}
		})
	}
}

func TestDecodeSeed(t *testing.T) {
	tt := []struct {
		name              string
		input             string
		expectedOutput    []byte
		expectedAlgorithm crypto.Algorithm
		expectedErr       error
	}{
		{
			name:              "pass - successful decode - ED25519",
			input:             "sEdTzRkEgPoxDG1mJ6WkSucHWnMkm1H",
			expectedOutput:    []byte("yurtyurtyurtyurt"),
			expectedAlgorithm: ed25519.Algorithm{},
			expectedErr:       nil,
		},
		{
			name:              "pass - successful decode - SECP256K1",
			input:             "shPSkLzQNWfyXjZ7bbwgCky6twagA",
			expectedOutput:    []byte("yurtyurtyurtyurt"),
			expectedAlgorithm: secp256k1.Algorithm{},
			expectedErr:       nil,
		},
		{
			name:              "pass - successful decode - ED25519 additional",
			input:             "sEdTvLVDRVJsrUyBiCPTHDs46GUKQAr",
			expectedOutput:    []byte("testingsomething"),
			expectedAlgorithm: ed25519.Algorithm{},
			expectedErr:       nil,
		},
		{
			name:              "pass - successful decode - SECP256K1 additional",
			input:             "shKMVJjV52uudwfS7HzzaiwmZqVeP",
			expectedOutput:    []byte("testingsomething"),
			expectedAlgorithm: secp256k1.Algorithm{},
			expectedErr:       nil,
		},
		{
			name:              "fail - unsuccessful decode - invalid seed",
			input:             "yurt",
			expectedOutput:    nil,
			expectedAlgorithm: ed25519.Algorithm{},
			expectedErr:       errors.New("invalid seed; could not determine encoding algorithm"),
		},
		{
			name:              "fail - unsuccessful decode - invalid seed",
			input:             "sEdTzRkEgPoxDG1mJ6WkSucHWnMkm1D",
			expectedOutput:    nil,
			expectedAlgorithm: nil,
			expectedErr:       ErrInvalidSeed,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, algorithm, err := DecodeSeed(tc.input)

			if tc.expectedErr != nil {
				require.EqualError(t, err, tc.expectedErr.Error())
				require.Nil(t, tc.expectedOutput)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedOutput, got)
				require.Equal(t, tc.expectedAlgorithm, algorithm)
			}
		})
	}
}

// FuzzDecodeSeed fuzzes DecodeSeed with arbitrary strings.
// On success, it verifies that EncodeSeed round-trips using the detected algorithm.
func FuzzDecodeSeed(f *testing.F) {
	// Valid secp256k1 seeds
	f.Add("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	f.Add("shPSkLzQNWfyXjZ7bbwgCky6twagA")
	f.Add("shKMVJjV52uudwfS7HzzaiwmZqVeP")
	f.Add("snMKnVku798EnBwUfxeSD8953sLYA")
	f.Add("sspUXGrmjQhq6mgc24jiRuevZiwKT")
	// Valid ed25519 seeds
	f.Add("sEdTzRkEgPoxDG1mJ6WkSucHWnMkm1H")
	f.Add("sEdTvLVDRVJsrUyBiCPTHDs46GUKQAr")
	// Bad checksum
	f.Add("snoPBrXtMeMyMHUVTgbuqAfg1SUTa")
	f.Add("sEdTzRkEgPoxDG1mJ6WkSucHWnMkm1D")
	// Edge cases
	f.Add("")
	f.Add("s")
	f.Add("sEd")
	f.Add("yurt")
	// Truncated valid seeds
	f.Add("snoPBrXtMeMyMHUVTgbuqAfg1SUT")
	f.Add("sspUXGrmjQhq6mgc24jiRuevZiwK")
	// Invalid alphabet characters
	f.Add("sspOXGrmjQhq6mgc24jiRuevZiwKT")
	f.Add("ssp/XGrmjQhq6mgc24jiRuevZiwKT")

	f.Fuzz(func(t *testing.T, seed string) {
		entropy, algoType, err := DecodeSeed(seed)
		if err != nil {
			return
		}

		reEncoded, err := EncodeSeed(entropy, algoType)
		if err != nil {
			t.Fatalf("EncodeSeed failed on successfully decoded seed: %v", err)
		}

		if reEncoded != seed {
			t.Errorf("round-trip failed: EncodeSeed(DecodeSeed(%q)) = %q", seed, reEncoded)
		}
	})
}
