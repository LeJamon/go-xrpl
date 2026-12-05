package crypto

// KeyType represents the type of cryptographic key used in XRPL.
type KeyType int

const (
	// KeyTypeSecp256k1 indicates a secp256k1 (ECDSA) key. Matches rippled's
	// KeyType::secp256k1 = 0 (KeyType.h:29).
	KeyTypeSecp256k1 KeyType = 0
	// KeyTypeEd25519 indicates an Ed25519 key. Matches rippled's
	// KeyType::ed25519 = 1 (KeyType.h:30).
	KeyTypeEd25519 KeyType = 1
	// KeyTypeUnknown indicates an unknown or invalid key type. This is a
	// go-xrpl-only sentinel; rippled has no equivalent (parse failures are
	// signalled via std::optional). The enum is never serialised, so the
	// negative sentinel is purely internal.
	KeyTypeUnknown KeyType = -1
)

// String returns the string representation of the key type.
func (kt KeyType) String() string {
	switch kt {
	case KeyTypeSecp256k1:
		return "secp256k1"
	case KeyTypeEd25519:
		return "ed25519"
	default:
		return "unknown"
	}
}

// PublicKeyType determines the key type from a public key's raw bytes.
// It returns KeyTypeUnknown if the public key format is not recognized.
//
// Public key formats:
//   - Ed25519: 33 bytes, first byte is 0xED
//   - secp256k1: 33 bytes, first byte is 0x02 or 0x03 (compressed format)
func PublicKeyType(pubKey []byte) KeyType {
	if len(pubKey) != 33 {
		return KeyTypeUnknown
	}

	switch pubKey[0] {
	case 0xED:
		return KeyTypeEd25519
	case 0x02, 0x03:
		return KeyTypeSecp256k1
	default:
		return KeyTypeUnknown
	}
}

// WeakEd25519Key reports whether a prefixed Ed25519 public key encodes a
// small-order point or an unreduced field element.
func WeakEd25519Key(key []byte) bool {
	if PublicKeyType(key) != KeyTypeEd25519 {
		return false
	}
	y := [32]byte(key[1:])
	y[31] &= 0x7f
	switch y {
	case [32]byte{}, [32]byte{1},
		[32]byte{
			0x26, 0xE8, 0x95, 0x8F, 0xC2, 0xB2, 0x27, 0xB0,
			0x45, 0xC3, 0xF4, 0x89, 0xF2, 0xEF, 0x98, 0xF0,
			0xD5, 0xDF, 0xAC, 0x05, 0xD3, 0xC6, 0x33, 0x39,
			0xB1, 0x38, 0x02, 0x88, 0x6D, 0x53, 0xFC, 0x05,
		},
		[32]byte{
			0xC7, 0x17, 0x6A, 0x70, 0x3D, 0x4D, 0xD8, 0x4F,
			0xBA, 0x3C, 0x0B, 0x76, 0x0D, 0x10, 0x67, 0x0F,
			0x2A, 0x20, 0x53, 0xFA, 0x2C, 0x39, 0xCC, 0xC6,
			0x4E, 0xC7, 0xFD, 0x77, 0x92, 0xAC, 0x03, 0x7A,
		}:
		return true
	}
	// The encoding of -1 and all unreduced values have y >= 2^255 - 20.
	if y[0] < 0xec || y[31] != 0x7f {
		return false
	}
	for _, b := range y[1:31] {
		if b != 0xff {
			return false
		}
	}
	return true
}
