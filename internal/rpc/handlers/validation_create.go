package handlers

import (
	"encoding/hex"
	"encoding/json"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/crypto"
	"github.com/LeJamon/go-xrpl/crypto/rfc1751"
	"github.com/LeJamon/go-xrpl/crypto/secp256k1"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
)

// ValidationCreateMethod handles the validation_create RPC method.
// Mirrors rippled ValidationCreate.cpp doValidationCreate: derives a
// secp256k1 validator keypair from an optional secret (or a fresh random
// seed) and returns it in the formats a validator config consumes.
// Admin-only — it makes no sense to ask an untrusted server for this.
type ValidationCreateMethod struct{ adminHandler }

func (m *ValidationCreateMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	fields, rpcErr := rawJSONFields(params)
	if rpcErr != nil {
		return nil, rpcErr
	}
	var secret *string
	if raw, ok := fields["secret"]; ok {
		value, rpcErr := jsonCppStringValue(raw)
		if rpcErr != nil {
			return nil, rpcErr
		}
		secret = &value
	}

	seed, ok := validationSeed(secret)
	if !ok {
		return nil, rpcerrors.RpcErrorBadSeed()
	}

	// Validator keys are always secp256k1, derived directly from the root
	// generator (rippled ValidationCreate.cpp:54).
	algo := secp256k1.Algorithm{}
	privHex, pubHex, err := algo.DeriveKeypair(seed, true)
	if err != nil {
		return nil, rpcInternalError("validation_create: validator keypair derivation failed", err)
	}

	pubBytes, err := hex.DecodeString(pubHex)
	if err != nil {
		return nil, rpcInternalError("validation_create: public key decoding failed", err)
	}
	validationPublicKey, err := addresscodec.EncodeNodePublicKey(pubBytes)
	if err != nil {
		return nil, rpcInternalError("validation_create: validation public key encoding failed", err)
	}

	// DeriveKeypair returns the private key as "00"+64 hex; the NodePrivate
	// token encodes the raw 32-byte key, so drop the leading "00".
	privBytes, err := hex.DecodeString(privHex[2:])
	if err != nil {
		return nil, rpcInternalError("validation_create: private key decoding failed", err)
	}
	validationPrivateKey := addresscodec.Base58CheckEncode(privBytes, addresscodec.NodePrivateKeyPrefix)

	encodedSeed, err := addresscodec.EncodeSeed(seed, algo)
	if err != nil {
		return nil, rpcInternalError("validation_create: seed encoding failed", err)
	}

	validationKey, err := rfc1751.SeedToEnglish(seed)
	if err != nil {
		return nil, rpcInternalError("validation_create: RFC-1751 key encoding failed", err)
	}

	return map[string]any{
		"validation_key":         validationKey,
		"validation_private_key": validationPrivateKey,
		"validation_public_key":  validationPublicKey,
		"validation_seed":        encodedSeed,
	}, nil
}

// validationSeed mirrors rippled validationSeed (ValidationCreate.cpp:29-36):
// an absent secret yields a fresh random seed, while a present secret — even
// an empty one — is run through parseGenericSeed.
func validationSeed(secret *string) ([]byte, bool) {
	if secret == nil {
		seed, err := crypto.RandomSeed()
		if err != nil {
			return nil, false
		}
		return seed, true
	}
	return parseGenericSeed(*secret)
}

// parseGenericSeed mirrors rippled parseGenericSeed (Seed.cpp:96-132): it
// interprets a secret as, in order, a raw 128-bit hex seed, a base58 family
// seed, an RFC-1751 phrase, and finally an arbitrary passphrase. An empty
// secret, or one that is itself a key/account token, is rejected outright.
func parseGenericSeed(secret string) ([]byte, bool) {
	if secret == "" {
		return nil, false
	}
	// Reject inputs that are themselves keys or account identifiers — passing
	// one as a seed is a footgun rippled refuses (Seed.cpp:102-109).
	if isKeyOrAccountToken(secret) {
		return nil, false
	}
	// A 32-character hex secret is the raw 128-bit seed (Seed.cpp:111-116);
	// base_uint parseHex also reads "0" as the all-zero value.
	if secret == "0" {
		return make([]byte, 16), true
	}
	if len(secret) == 32 {
		if entropy, err := hex.DecodeString(secret); err == nil {
			return entropy, true
		}
	}
	if entropy, _, err := addresscodec.DecodeSeed(secret); err == nil {
		return entropy, true
	}
	if entropy, err := rfc1751.EnglishToSeed(secret); err == nil {
		return entropy, true
	}
	hash := sha512half.Sum([]byte(secret))
	return hash[:16], true
}

// isKeyOrAccountToken reports whether secret base58-decodes as an account
// address or a public/private key — the five token types rippled's
// parseGenericSeed rejects before treating the input as a seed.
func isKeyOrAccountToken(secret string) bool {
	for _, prefix := range []byte{
		addresscodec.AccountAddressPrefix,   // AccountID (r...)
		addresscodec.NodePublicKeyPrefix,    // NodePublic (n...)
		addresscodec.AccountPublicKeyPrefix, // AccountPublic (a...)
		addresscodec.NodePrivateKeyPrefix,   // NodePrivate (p...)
		addresscodec.AccountSecretKeyPrefix, // AccountSecret (p...)
	} {
		if _, err := addresscodec.Decode(secret, []byte{prefix}); err == nil {
			return true
		}
	}
	return false
}
