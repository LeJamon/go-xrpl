//go:build cgo

package addresscodec

import (
	"bytes"

	"github.com/LeJamon/go-xrpl/crypto"
	"github.com/LeJamon/go-xrpl/crypto/ed25519"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
)

// DecodeSeed returns the decoded seed and its corresponding algorithm.
func DecodeSeed(seed string) ([]byte, crypto.Algorithm, error) {
	decoded, err := Base58CheckDecode(seed)
	if err != nil {
		return nil, nil, ErrInvalidSeed
	}

	edPrefix := ed25519.Algorithm{}.FamilySeedPrefix()
	if len(decoded) >= len(edPrefix) && bytes.Equal(decoded[:len(edPrefix)], edPrefix) {
		body := decoded[len(edPrefix):]
		if len(body) != FamilySeedLength {
			return nil, nil, ErrInvalidSeed
		}
		return body, ed25519.Algorithm{}, nil
	}

	if decoded[0] == FamilySeedPrefix {
		body := decoded[1:]
		if len(body) != FamilySeedLength {
			return nil, nil, ErrInvalidSeed
		}
		return body, secp256k1.Algorithm{}, nil
	}

	return nil, nil, ErrInvalidSeed
}
