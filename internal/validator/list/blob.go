package list

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/LeJamon/go-xrpl/crypto"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/xrpljson"
	"github.com/LeJamon/go-xrpl/protocol"
)

// validatorKeyValid reports whether raw is a 33-byte master pubkey with
// a recognized key-type prefix. Used by applyAcceptedLocked to silently
// skip malformed validator entries — mirrors rippled
// ValidatorList.cpp:1250-1273 which logs and skips bad entries without
// rejecting the surrounding list.
func validatorKeyValid(raw []byte) bool {
	if len(raw) != 33 {
		return false
	}
	return crypto.PublicKeyType(raw) != crypto.KeyTypeUnknown
}

// SupportedVersions enumerates the protocol versions this aggregator
// accepts. Version 1 is the original single-blob format; version 2 adds
// the blobs_v2 collection used for forward-dated lists. Anything else
// is treated as UnsupportedVersion.
const (
	supportedVersionV1 uint32 = 1
	supportedVersionV2 uint32 = 2
)

// MaxSupportedBlobs caps how many per-blob entries a v2 collection may
// carry. Matches rippled ValidatorList.h:272
// `static constexpr std::size_t maxSupportedBlobs = 5;`. A peer that
// sends more than this is treated as Malformed before any signature
// verification work.
const maxSupportedBlobs = 5

type blobJSON struct {
	Sequence     uint32
	Expiration   uint32
	Effective    uint32
	EffectiveSet bool
	Validators   []blobEntryJS
}

// blobEntryJS is a single validator entry inside a publisher blob. The
// validation_public_key is the validator's 33-byte compressed master
// pubkey in hex. The optional manifest carries the validator's current
// manifest STObject (base64-encoded) — peers without it would otherwise
// be unable to translate the ephemeral signing key back to the master.
type blobEntryJS struct {
	ValidationPublicKey string
	Manifest            string
}

func parseBlob(rawBlob []byte) (*blobJSON, Disposition, error) {
	decoded, err := decodeBase64Tolerant(rawBlob)
	if err != nil {
		return nil, Invalid, fmt.Errorf("blob base64 decode: %w", err)
	}
	doc, err := xrpljson.Reader{}.Parse(decoded)
	if err != nil {
		return nil, Invalid, fmt.Errorf("blob JSON parse: %w", err)
	}
	fields, ok := doc.Value.(map[string]any)
	if !ok {
		return nil, Invalid, errors.New("blob must be an object")
	}
	sequence, ok := fields["sequence"].(int32)
	if !ok || sequence < 0 {
		return nil, Invalid, errors.New("blob sequence must be a nonnegative int32")
	}
	expiration, ok := fields["expiration"].(int32)
	if !ok || expiration < 0 {
		return nil, Invalid, errors.New("blob expiration must be a nonnegative int32")
	}
	b := blobJSON{Sequence: uint32(sequence), Expiration: uint32(expiration)}
	if value, present := fields["effective"]; present {
		effective, ok := value.(int32)
		if !ok || effective < 0 {
			return nil, Invalid, errors.New("blob effective must be a nonnegative int32")
		}
		b.Effective = uint32(effective)
		b.EffectiveSet = true
	}
	if b.Expiration <= b.Effective {
		return nil, Invalid, fmt.Errorf("blob expiration %d <= effective %d", b.Expiration, b.Effective)
	}
	entries, ok := fields["validators"].([]any)
	if !ok {
		return nil, Invalid, errors.New("blob validators must be an array")
	}
	b.Validators = make([]blobEntryJS, len(entries))
	for i, entry := range entries {
		obj, _ := entry.(map[string]any)
		key, ok := obj["validation_public_key"].(string)
		if !ok {
			continue
		}
		// Even an undecodable string key can carry a manifest for a listed validator.
		b.Validators[i].ValidationPublicKey = key
		b.Validators[i].Manifest, _ = obj["manifest"].(string)
	}
	return &b, Accepted, nil
}

// verifyBlobSignature checks that `signature` (hex-encoded) is a valid
// signature by `signingKey` over the base64-decoded blob (the inner
// JSON payload). Mirrors rippled ValidatorList.cpp:1385-1388, which
// signs `base64_decode(blob)` — not the on-wire base64 bytes.
func verifyBlobSignature(signingKey [33]byte, blob, signatureHex []byte) error {
	decoded, err := decodeBase64Tolerant(blob)
	if err != nil {
		return fmt.Errorf("blob decode for signature verify: %w", err)
	}
	sigHexStr := string(signatureHex)
	if _, err := hex.DecodeString(sigHexStr); err != nil {
		return fmt.Errorf("signature not hex: %w", err)
	}
	if crypto.PublicKeyType(signingKey[:]) == crypto.KeyTypeUnknown {
		return errors.New("unknown signing key type")
	}
	if !manifest.VerifyKeyTypeSignature(signingKey, decoded, sigHexStr) {
		return errors.New("blob signature invalid")
	}
	return nil
}

// decodeBase64Tolerant decodes a standard base64-encoded payload,
// padded or unpadded. Rippled's `base64_decode` uses the standard
// alphabet only (`base64.cpp:191-234`); URL-safe characters `-` and `_`
// are rejected. Accepting them in go-xrpl would let a malicious peer
// craft a payload that this implementation accepts and rippled rejects
// (or vice versa), diverging hash-routing and relay decisions across
// implementations.
func decodeBase64Tolerant(payload []byte) ([]byte, error) {
	s := string(payload)
	if out, err := base64.StdEncoding.DecodeString(s); err == nil {
		return out, nil
	}
	if out, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return out, nil
	}
	return nil, errors.New("payload is not valid standard base64")
}

// rippleSecondsToUnix converts a ripple-epoch second count (the form
// validator blobs use for expiration / effective) into a Unix epoch
// second count. Pure arithmetic; no time.Time round-trip so the result
// is deterministic across machines with different time zones.
func rippleSecondsToUnix(rippleSec uint32) int64 {
	return int64(rippleSec) + protocol.RippleEpochUnix
}
