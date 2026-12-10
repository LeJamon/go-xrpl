package adaptor

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildTestValidation creates a Validation with realistic field values.
func buildTestValidation() *consensus.Validation {
	v := &consensus.Validation{
		Full:      true,
		Flags:     vfFullyCanonicalSig | vfFullValidation,
		LedgerSeq: 100,
		SignTime:  time.Unix(protocol.RippleEpochUnix+828618000, 0),
		Cookie:    12345,
		LoadFee:   5000,
	}
	for i := range v.LedgerID {
		v.LedgerID[i] = byte(i + 1)
	}
	for i := range v.SigningPubKey {
		v.SigningPubKey[i] = byte(i + 0x10)
	}
	v.SigningPubKey[0] = 0x02 // valid compressed pubkey prefix
	v.NodeID = consensus.CalcNodeID([33]byte(v.SigningPubKey))
	v.Signature = []byte{0x30, 0x44, 0x02, 0x20} // DER prefix + padding
	v.Signature = append(v.Signature, make([]byte, 68)...)
	return v
}

func TestParseSTValidation_Roundtrip(t *testing.T) {
	orig := buildTestValidation()
	blob := serializeSTValidation(orig)

	parsed, err := parseSTValidation(blob)
	require.NoError(t, err)

	assert.Equal(t, orig.Full, parsed.Full)
	assert.Equal(t, orig.LedgerSeq, parsed.LedgerSeq)
	assert.Equal(t, orig.LedgerID, parsed.LedgerID)
	assert.Equal(t, orig.SigningPubKey, parsed.SigningPubKey)
	assert.Equal(t, orig.NodeID, parsed.NodeID)
	assert.Equal(t, orig.Signature, parsed.Signature)
	assert.Equal(t, orig.Cookie, parsed.Cookie)
	assert.Equal(t, orig.LoadFee, parsed.LoadFee)
	assert.True(t, parsed.HasLoadFee())
	assert.WithinDuration(t, orig.SignTime, parsed.SignTime, time.Second)
}

func TestSTValidation_LoadFeePresenceRoundTrip(t *testing.T) {
	tests := []struct {
		name        string
		configure   func(*consensus.Validation)
		wantPresent bool
		wantFee     uint32
	}{
		{
			name: "absent",
			configure: func(v *consensus.Validation) {
				v.LoadFee = 0
			},
		},
		{
			name: "explicit zero",
			configure: func(v *consensus.Validation) {
				v.SetLoadFee(0)
			},
			wantPresent: true,
		},
		{
			name:        "legacy non-zero literal",
			configure:   func(*consensus.Validation) {},
			wantPresent: true,
			wantFee:     5000,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			validation := buildTestValidation()
			test.configure(validation)

			parsed, err := parseSTValidation(serializeSTValidation(validation))
			require.NoError(t, err)
			assert.Equal(t, test.wantPresent, parsed.HasLoadFee())
			assert.Equal(t, test.wantFee, parsed.LoadFee)
		})
	}
}

func TestSTValidation_LegacyExplicitZeroFeeVotesRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		set  func(*consensus.Validation)
		has  func(*consensus.Validation) bool
		get  func(*consensus.Validation) uint64
	}{
		{
			name: "BaseFee",
			set:  func(v *consensus.Validation) { v.SetBaseFee(0) },
			has:  (*consensus.Validation).HasBaseFee,
			get:  func(v *consensus.Validation) uint64 { return v.BaseFee },
		},
		{
			name: "ReserveBase",
			set:  func(v *consensus.Validation) { v.SetReserveBase(0) },
			has:  (*consensus.Validation).HasReserveBase,
			get:  func(v *consensus.Validation) uint64 { return uint64(v.ReserveBase) },
		},
		{
			name: "ReserveIncrement",
			set:  func(v *consensus.Validation) { v.SetReserveIncrement(0) },
			has:  (*consensus.Validation).HasReserveIncrement,
			get:  func(v *consensus.Validation) uint64 { return uint64(v.ReserveIncrement) },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			validation := buildTestValidation()
			test.set(validation)

			parsed, err := parseSTValidation(serializeSTValidation(validation))
			require.NoError(t, err)
			assert.True(t, test.has(parsed))
			assert.Zero(t, test.get(parsed))
		})
	}
}

func TestSTValidation_ModernExplicitZeroFeeVotesRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		set  func(*consensus.Validation)
		has  func(*consensus.Validation) bool
		vote func(*consensus.Validation) (drops.XRPAmount, bool)
	}{
		{
			name: "BaseFeeDrops",
			set:  func(v *consensus.Validation) { v.SetBaseFeeDrops(0) },
			has:  (*consensus.Validation).HasBaseFeeDrops,
			vote: (*consensus.Validation).BaseFeeDropsVote,
		},
		{
			name: "ReserveBaseDrops",
			set:  func(v *consensus.Validation) { v.SetReserveBaseDrops(0) },
			has:  (*consensus.Validation).HasReserveBaseDrops,
			vote: (*consensus.Validation).ReserveBaseDropsVote,
		},
		{
			name: "ReserveIncrementDrops",
			set:  func(v *consensus.Validation) { v.SetReserveIncrementDrops(0) },
			has:  (*consensus.Validation).HasReserveIncrementDrops,
			vote: (*consensus.Validation).ReserveIncrementDropsVote,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			validation := buildTestValidation()
			test.set(validation)

			parsed, err := parseSTValidation(serializeSTValidation(validation))
			require.NoError(t, err)
			assert.True(t, test.has(parsed))
			value, ok := test.vote(parsed)
			assert.True(t, ok)
			assert.Zero(t, value)
		})
	}
}

func TestXRPAmount_SignedFeeVoteRoundTrip(t *testing.T) {
	for _, value := range []drops.XRPAmount{-drops.MaxDrops, 0, drops.MaxDrops} {
		t.Run(value.String(), func(t *testing.T) {
			validation := buildTestValidation()
			validation.SetBaseFeeDrops(value)

			parsed, err := parseSTValidation(serializeSTValidation(validation))
			require.NoError(t, err)
			require.True(t, parsed.HasBaseFeeDrops())
			got, ok := parsed.BaseFeeDropsVote()
			require.True(t, ok)
			assert.Equal(t, value, got)
		})
	}
}

func TestSTValidation_NonNativeFeeVotePresence(t *testing.T) {
	absent, err := parseSTValidation(serializeSTValidation(buildTestValidation()))
	require.NoError(t, err)

	assert.False(t, absent.HasBaseFeeDrops())
	_, absentNative := absent.BaseFeeDropsVote()
	assert.False(t, absentNative)

	tests := []struct {
		name   string
		amount []byte
	}{
		{name: "issued zero", amount: testIssuedZeroAmount()},
		{name: "MPT", amount: testMPTAmount()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			nonNative, err := parseValidationWithBaseFeeDropsAmount(t, test.amount)
			require.NoError(t, err)
			assert.True(t, nonNative.HasBaseFeeDrops())
			_, native := nonNative.BaseFeeDropsVote()
			assert.False(t, native)
		})
	}
}

func TestSTValidation_NativeNegativeZeroRejected(t *testing.T) {
	_, err := parseValidationWithBaseFeeDropsAmount(t, make([]byte, 8))
	require.ErrorContains(t, err, "negative zero is not canonical")
}

func parseValidationWithBaseFeeDropsIOU(t *testing.T) *consensus.Validation {
	t.Helper()

	parsed, err := parseValidationWithBaseFeeDropsAmount(t, testIssuedZeroAmount())
	require.NoError(t, err)
	return parsed
}

func parseValidationWithBaseFeeDropsAmount(
	t *testing.T,
	amount []byte,
) (*consensus.Validation, error) {
	t.Helper()

	blob := serializeSTValidation(buildTestValidation())
	insertPos := len(blob)
	for pos := 0; pos < len(blob); {
		fieldStart := pos
		typeCode, fieldCode, err := readFieldHeader(blob, &pos)
		require.NoError(t, err)
		if typeCode > typeAmount || (typeCode == typeAmount && fieldCode > fieldBaseFeeDrops) {
			insertPos = fieldStart
			break
		}
		_, err = skipFieldData(typeCode, blob, &pos)
		require.NoError(t, err)
	}

	field := appendFieldHeader(nil, typeAmount, fieldBaseFeeDrops)
	field = append(field, amount...)
	wire := make([]byte, 0, len(blob)+len(field))
	wire = append(wire, blob[:insertPos]...)
	wire = append(wire, field...)
	wire = append(wire, blob[insertPos:]...)

	return parseSTValidation(wire)
}

func testIssuedZeroAmount() []byte {
	amount := make([]byte, 48)
	amount[0] = 0x80
	copy(amount[20:23], "USD")
	amount[47] = 1
	return amount
}

func testMPTAmount() []byte {
	amount := make([]byte, 33)
	amount[0] = 0x60
	amount[8] = 1
	amount[32] = 1
	return amount
}

func TestParseSTValidation_PopulatesRaw(t *testing.T) {
	orig := buildTestValidation()
	blob := serializeSTValidation(orig)

	parsed, err := parseSTValidation(blob)
	require.NoError(t, err)

	if !bytes.Equal(parsed.Raw, blob) {
		t.Fatalf("Raw mismatch:\n got  %x\n want %x", parsed.Raw, blob)
	}

	// Raw must be an independent copy: mutating the input after parse
	// must not corrupt what the archive later persists.
	blob[0] ^= 0xFF
	if parsed.Raw[0] == blob[0] {
		t.Fatal("Raw aliases input buffer — must be a copy")
	}
}

// TestSTValidation_FlagsRoundTrip pins the wire-flag fidelity gap from
// review round 2: parseSTValidation must capture the full sfFlags word,
// and serializeSTValidation must re-emit it verbatim, so the archive's
// flags column reflects what the validator signed (not a synthesized
// constant).
func TestSTValidation_FlagsRoundTrip(t *testing.T) {
	orig := buildTestValidation()
	// A vendor flag bit the standard parser doesn't otherwise recognize.
	const customVendorBit = 0x00010000
	orig.Flags = vfFullyCanonicalSig | vfFullValidation | customVendorBit

	blob := serializeSTValidation(orig)
	parsed, err := parseSTValidation(blob)
	require.NoError(t, err)

	if parsed.Flags != orig.Flags {
		t.Fatalf("Flags lost on round-trip:\n got  0x%08x\n want 0x%08x", parsed.Flags, orig.Flags)
	}
	if !parsed.Full {
		t.Error("Full bit derived from Flags should be true")
	}

	legacy := buildTestValidation()
	legacy.Flags = 0 // explicit
	legacyBlob := serializeSTValidation(legacy)
	legacyParsed, err := parseSTValidation(legacyBlob)
	require.NoError(t, err)
	if legacyParsed.Flags != 0 {
		t.Fatalf("Flags=0 should be preserved; got 0x%08x", legacyParsed.Flags)
	}
	if legacyParsed.Full {
		t.Fatal("Full must be derived from the preserved flag word")
	}
}

func TestParseSTValidation_MinimalFields(t *testing.T) {
	// Build minimal STValidation: Flags + LedgerSequence + SigningTime +
	// LedgerHash + SigningPubKey + Signature.
	var buf []byte

	// sfFlags (0x22)
	buf = append(buf, 0x22)
	buf = binary.BigEndian.AppendUint32(buf, vfFullValidation)

	// sfLedgerSequence (0x26)
	buf = append(buf, 0x26)
	buf = binary.BigEndian.AppendUint32(buf, 50)

	// sfSigningTime (0x29)
	buf = append(buf, 0x29)
	buf = binary.BigEndian.AppendUint32(buf, 828618000)

	// sfLedgerHash (0x51)
	buf = append(buf, 0x51)
	var ledgerHash [32]byte
	ledgerHash[0] = 0xAA
	ledgerHash[31] = 0xBB
	buf = append(buf, ledgerHash[:]...)

	// sfSigningPubKey (0x73) - VL encoded, 33 bytes
	buf = append(buf, 0x73, 33) // VL length = 33
	pubKey := make([]byte, 33)
	pubKey[0] = 0x02
	pubKey[1] = 0xFF
	buf = append(buf, pubKey...)

	// sfSignature (0x76) - VL encoded, 70 bytes
	sig := make([]byte, 70)
	sig[0] = 0x30
	buf = append(buf, 0x76, 70)
	buf = append(buf, sig...)

	parsed, err := parseSTValidation(buf)
	require.NoError(t, err)

	assert.True(t, parsed.Full)
	assert.Equal(t, uint32(50), parsed.LedgerSeq)
	assert.Equal(t, ledgerHash, [32]byte(parsed.LedgerID))
	assert.Equal(t, pubKey[0], parsed.SigningPubKey[0])
	assert.Equal(t, pubKey[1], parsed.SigningPubKey[1])
	assert.Len(t, parsed.Signature, 70)
	assert.NotEmpty(t, parsed.SigningData)
}

func TestParseSTValidation_SigningDataExcludesSigOnly(t *testing.T) {
	orig := buildTestValidation()
	blob := serializeSTValidation(orig)

	parsed, err := parseSTValidation(blob)
	require.NoError(t, err)

	// SigningData should include all fields except sfSignature.
	// sfSigningPubKey has isSigningField=true per XRPL spec, so it IS included.
	// Only sfSignature (isSigningField=false) is excluded.
	signatureFieldSize := 1 + 1 + len(orig.Signature) // header + VL + data
	expectedSigningLen := len(blob) - signatureFieldSize
	assert.Equal(t, expectedSigningLen, len(parsed.SigningData))
}

func TestParseSTValidation_TooShort(t *testing.T) {
	_, err := parseSTValidation([]byte{0x01, 0x02, 0x03})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "too short")
}

func TestParseSTValidation_MissingRequiredFields(t *testing.T) {
	// Only sfFlags — missing LedgerSequence, LedgerHash, SigningPubKey.
	var buf []byte
	buf = append(buf, 0x22)
	buf = binary.BigEndian.AppendUint32(buf, 0)

	// Pad to minimum size.
	buf = append(buf, make([]byte, 50)...)

	_, err := parseSTValidation(buf)
	assert.Error(t, err)
}

func TestParseSTValidation_UnknownFieldsRejected(t *testing.T) {
	orig := buildTestValidation()
	blob := serializeSTValidation(orig)

	// Insert an unknown UINT32 field (type=2, field=15 = 0x2F) before the last field.
	// Find sfSigningPubKey (0x73) position and insert before it.
	var modified []byte
	for i := range blob {
		if blob[i] == 0x73 {
			// Insert unknown UINT32 field before sfSigningPubKey.
			// But wait, we must maintain canonical order. type=2 fields come before
			// type=5 and type=7. Let's insert after all type=2 fields instead.
			break
		}
		modified = append(modified, blob[i])
	}

	// Simpler approach: append an unknown Hash256 field (type=5, field=15 → 0x5F)
	// right before sfSigningPubKey in the blob.
	modified = nil //nolint:prealloc // prealloc: insertion-driven builder, no static capacity
	insertPos := -1
	for i := range blob {
		if blob[i] == 0x73 {
			insertPos = i
			break
		}
	}
	require.NotEqual(t, -1, insertPos)

	modified = append(modified, blob[:insertPos]...)
	// Unknown Hash256 field: type=5, field=15 → 0x5F + 32 zero bytes
	modified = append(modified, 0x5F)
	modified = append(modified, make([]byte, 32)...)
	modified = append(modified, blob[insertPos:]...)

	_, err := parseSTValidation(modified)
	assert.ErrorIs(t, err, errUnexpectedField)
}

func TestSerializeSTValidation_CanonicalOrder(t *testing.T) {
	v := buildTestValidation()
	blob := serializeSTValidation(v)

	var fieldHeaders []byte
	pos := 0
	for pos < len(blob) {
		header := blob[pos]
		typeCode := int(header >> 4)
		fieldCode := int(header & 0x0F)

		if typeCode == 0 || fieldCode == 0 {
			// Multi-byte header, just track position
			break
		}
		fieldHeaders = append(fieldHeaders, header)

		// Skip field data.
		pos++
		switch typeCode {
		case typeUINT32:
			pos += 4
		case typeUINT64:
			pos += 8
		case typeHash256:
			pos += 32
		case typeBlob:
			l, _ := readVLLength(blob, &pos)
			pos += l
		}
	}

	// Canonical order: type ascending, then field ascending within type.
	for i := 1; i < len(fieldHeaders); i++ {
		prev := fieldHeaders[i-1]
		curr := fieldHeaders[i]
		prevType := prev >> 4
		currType := curr >> 4
		if currType < prevType {
			t.Errorf("field 0x%02X appears before 0x%02X but has lower type", curr, prev)
		}
		if currType == prevType {
			prevField := prev & 0x0F
			currField := curr & 0x0F
			if currField < prevField {
				t.Errorf("field 0x%02X appears before 0x%02X in same type group", curr, prev)
			}
		}
	}
}

func TestValidationFromMessage_Integration(t *testing.T) {
	orig := buildTestValidation()
	blob := serializeSTValidation(orig)

	msg := &message.Validation{Validation: blob}
	seen := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	parsed, err := validationFromMessage(msg, seen)
	require.NoError(t, err)

	assert.Equal(t, orig.LedgerSeq, parsed.LedgerSeq)
	assert.Equal(t, orig.LedgerID, parsed.LedgerID)
	assert.Equal(t, orig.Full, parsed.Full)
	assert.Equal(t, seen, parsed.SeenTime)
}

func TestSignSerializeParseVerify_Roundtrip(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)

	orig := &consensus.Validation{
		LedgerSeq: 42,
		SignTime:  time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC),
		Full:      true,
	}
	for i := range orig.LedgerID {
		orig.LedgerID[i] = byte(i + 1)
	}

	// Sign (outbound path)
	err = identity.SignValidation(orig)
	require.NoError(t, err)
	require.NotEmpty(t, orig.Signature)

	// Direct verify should work (self-signed, no SigningData)
	err = verifyValidation(orig)
	require.NoError(t, err, "direct verify failed")

	// Serialize to wire format
	blob := serializeSTValidation(orig)
	require.NotEmpty(t, blob)

	// Parse back (inbound path)
	parsed, err := parseSTValidation(blob)
	require.NoError(t, err)

	t.Logf("orig.NodeID[:4]:   %x", orig.NodeID[:4])
	t.Logf("parsed.NodeID[:4]: %x", parsed.NodeID[:4])
	t.Logf("parsed.LedgerSeq:  %d", parsed.LedgerSeq)
	t.Logf("parsed.SigningData len: %d", len(parsed.SigningData))
	t.Logf("parsed.Signature len:   %d", len(parsed.Signature))

	assert.Equal(t, orig.LedgerSeq, parsed.LedgerSeq)
	assert.Equal(t, orig.LedgerID, parsed.LedgerID)
	assert.Equal(t, orig.NodeID, parsed.NodeID)

	err = verifyValidation(parsed)
	assert.NoError(t, err, "roundtrip verify failed")
}

func TestVerifyRippledValidation(t *testing.T) {
	// Real STValidation captured from a rippled 2.6.2 node in a Kurtosis test network.
	rawHex := "22800000012600000007293163d07951fa2f307cae2053f9af20873f47bc8895d6ef9b087de9102aad99fa6a4eef215a5017c22905aa36768a95ee860d755531f8e23dc067024f69c9e1b0efb364b59dbbd87321027bd68e66c8f38f73595632131ffac4eeb96ce64fcbc3ed1c3c6b707b17adec1b76473045022100cf3f08913e0a0f2537981fcb2afee8ea10b68269bdaa63669e73787e8851b1b30220470417db44a3242ce1f88ff53ff51e130e045e9678e32678e2d3138524577fd8"
	rawBytes, err := hex.DecodeString(rawHex)
	require.NoError(t, err)

	v, err := parseSTValidation(rawBytes)
	require.NoError(t, err)

	assert.Equal(t, uint32(7), v.LedgerSeq)
	assert.True(t, v.Full)
	assert.Equal(t, byte(0x02), v.SigningPubKey[0])

	err = verifyValidation(v)
	assert.NoError(t, err, "rippled validation should verify correctly")
}

// TestVerifyRippledValidation_PartialNonFull pins verification of
// rippled-emitted validations with Flags=vfFullyCanonicalSig only
// (i.e. partial/non-Full — vfFullValidation bit clear). Rippled emits
// these during early bootstrap before the local node enters the
// "proposing" mode (RCLConsensus.cpp:850 only sets vfFullValidation
// when proposing). The all-5 UNL soak observed signature rejections at
// bootstrap with exactly this flag profile (Flags=0x80000000), so the
// pre-existing TestVerifyRippledValidation — which tests only the
// Full+Canonical (Flags=0x80000001) case — could pass while bootstrap
// still failed. This test guards that specific code path.
//
// The blob is built deterministically from a goxrpl-derived signing key
// so the test is hermetic (no external rippled fixture), but the
// FIELD-PROFILE matches what was on the wire from the soak peer that
// rejected: Flags-only, LedgerSeq=3, SigningTime, LedgerHash,
// SigningPubKey, Signature. No sfConsensusHash, no sfCookie, no
// sfValidatedHash — exactly the minimum-field bootstrap shape.
func TestVerifyRippledValidation_PartialNonFull(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)

	v := &consensus.Validation{
		LedgerSeq: 3,
		SignTime:  time.Unix(protocol.RippleEpochUnix+831820496, 0),
		Full:      false, // bootstrap / non-proposing — only vfFullyCanonicalSig
	}
	for i := range v.LedgerID {
		v.LedgerID[i] = byte(i + 0x80)
	}

	require.NoError(t, identity.SignValidation(v))
	require.NotEmpty(t, v.Signature)

	// serializeSTValidation must put Flags = vfFullyCanonicalSig only
	// when v.Full is false (matches buildValidationSigningData and
	// rippled's early-bootstrap shape).
	blob := serializeSTValidation(v)
	require.NotEmpty(t, blob)

	parsed, err := parseSTValidation(blob)
	require.NoError(t, err)

	// Confirm the on-wire flags exactly match the soak-captured profile.
	assert.Equal(t, uint32(vfFullyCanonicalSig), parsed.Flags,
		"non-Full bootstrap validation must have Flags=vfFullyCanonicalSig only "+
			"(no vfFullValidation) — matches captured Flags=0x80000000 from soak")
	assert.False(t, parsed.Full, "vfFullValidation bit must be clear")

	// And it must verify — this is the bootstrap unblocker.
	require.NoError(t, verifyValidation(parsed),
		"non-Full rippled-shaped validation must verify; failure here "+
			"reproduces the all-5 UNL bootstrap stall at val_seq=5")
}

func TestValidationToMessage_ProducesValidBlob(t *testing.T) {
	orig := buildTestValidation()

	msg := validationToMessage(orig)
	require.NotEmpty(t, msg.Validation)

	// Parse the produced blob back.
	parsed, err := parseSTValidation(msg.Validation)
	require.NoError(t, err)

	assert.Equal(t, orig.LedgerSeq, parsed.LedgerSeq)
	assert.Equal(t, orig.LedgerID, parsed.LedgerID)
	assert.Equal(t, orig.NodeID, parsed.NodeID)
}

// TestValidationToMessage_RelaysRawBytesVerbatim pins the relay
// contract: a peer-originated validation (one whose Raw field was
// populated by parseSTValidation from the wire) MUST be forwarded
// byte-for-byte by validationToMessage. Re-serializing from struct
// fields can produce a subtly different preimage (different VL
// encoding, missing optional fields the parser didn't model, etc.)
// that no longer matches the validator's signature — every
// downstream peer then rejects the relay as "invalid validation
// signature".
//
// In the 5-validator soak this manifested as goxrpl-1 relaying
// rippled validations to goxrpl-0; ~60% rejection rate vs the
// same validations forwarded raw by the rippled peers themselves
// (which never round-trip through struct serialization). The bug
// kept quorum unreachable for the validated chain even when all
// peers had pairwise-consistent closed ledgers.
//
// The test installs a deliberately-bogus marker byte in Raw that
// serializeSTValidation would never emit, then asserts the relay
// preserves it verbatim. If the implementation falls back to
// serializing from struct fields, the marker disappears and the
// test fails.
func TestValidationToMessage_RelaysRawBytesVerbatim(t *testing.T) {
	v := buildTestValidation()
	// Force a Signature so the legacy serialize path would NOT
	// short-circuit on len(Signature)==0; we want it to choose
	// the "raw bytes available, use them" branch unconditionally.
	v.Signature = []byte{0x30, 0x44, 0x02, 0x20, 0xDE, 0xAD, 0xBE, 0xEF}

	// Marker bytes that serializeSTValidation never emits — a
	// trailing 0xFE 0xFE pair after a plausible inner blob. The
	// canonical serializer emits exactly the modeled fields and
	// nothing else, so any byte-by-byte match against Raw must
	// have come from forwarding Raw verbatim.
	raw := []byte{
		0x22, 0x80, 0x00, 0x00, 0x01, // sfFlags = 0x80000001
		0xFE, 0xFE, // marker — not a valid field header
	}
	v.Raw = raw

	msg := validationToMessage(v)
	require.NotNil(t, msg)
	assert.Equal(t, raw, msg.Validation,
		"validationToMessage must forward v.Raw verbatim for peer-relayed "+
			"validations. Re-serializing from struct fields breaks the "+
			"signature preimage on relay — the actual 5-validator-soak bug.")
}

// TestValidationToMessage_NewValidationStillSerializes confirms
// the locally-signed path is unaffected: when v.Raw is empty, the
// message MUST be produced via serializeSTValidation (and v.Raw
// caches the result for downstream consumers).
func TestValidationToMessage_NewValidationStillSerializes(t *testing.T) {
	v := buildTestValidation()
	v.Raw = nil // simulate a freshly-built local validation

	msg := validationToMessage(v)
	require.NotEmpty(t, msg.Validation)
	require.NotEmpty(t, v.Raw, "v.Raw must be cached after serialization")
	assert.Equal(t, msg.Validation, v.Raw,
		"cached Raw must match the bytes emitted on the wire")
}

// TestSerializeSTValidation_CanonicalOrder_Hash256BeforeAmount asserts
// that Hash256 fields (type 5) precede Amount fields (type 6) in the
// produced blob when both are present. Rippled's
// STObject::getSigningHash re-serializes in canonical order, so a
// validator that emits AMOUNT before HASH256 (as a prior version did)
// produces a signing preimage that rippled peers cannot reproduce →
// signature verification fails on featureXRPFees flag ledgers where
// both HASH256 and AMOUNT fee-vote fields are present.
//
// Distinct from the pre-existing TestSerializeSTValidation_CanonicalOrder
// which only exercises the default field set — that test wouldn't catch
// the AMOUNT/HASH256 swap because buildTestValidation doesn't populate
// any AMOUNT field.
func TestSerializeSTValidation_CanonicalOrder_Hash256BeforeAmount(t *testing.T) {
	v := buildTestValidation()
	// Populate optional fields across several type codes so the order
	// check has something to walk — in particular, a Hash256
	// (ConsensusHash, type 5) and multiple Amounts (BaseFeeDrops etc.,
	// type 6) must be present to exercise the 5-before-6 invariant
	// that the prior bug inverted.
	for i := range v.ConsensusHash {
		v.ConsensusHash[i] = byte(i + 0x40)
	}
	for i := range v.ValidatedHash {
		v.ValidatedHash[i] = byte(i + 0x60)
	}
	v.BaseFeeDrops = 10
	v.ReserveBaseDrops = 20
	v.ReserveIncrementDrops = 5

	blob := serializeSTValidation(v)
	require.NotEmpty(t, blob)

	// Walk each top-level field header and record the type code. We
	// don't care about field codes here — the canonical rule orders
	// by (type<<16)|field, so strictly-ascending type is a necessary
	// condition (sufficient when we only have one field per type code
	// modulo the known within-type ordering, which is separately
	// enforced by the parser).
	var typesSeen []int
	pos := 0
	for pos < len(blob) {
		typeCode, _, err := readFieldHeader(blob, &pos)
		require.NoError(t, err)
		typesSeen = append(typesSeen, typeCode)
		// Skip past the value bytes.
		_, err = skipFieldData(typeCode, blob, &pos)
		require.NoError(t, err)
	}

	// Types must be non-decreasing across the whole blob.
	for i := 1; i < len(typesSeen); i++ {
		assert.LessOrEqualf(t, typesSeen[i-1], typesSeen[i],
			"field at index %d (type %d) must not precede field at index %d (type %d)",
			i-1, typesSeen[i-1], i, typesSeen[i])
	}

	// And specifically: Hash256 (5) must appear before Amount (6).
	var firstAmount, firstHash256 = -1, -1
	for i, t := range typesSeen {
		if firstHash256 < 0 && t == typeHash256 {
			firstHash256 = i
		}
		if firstAmount < 0 && t == typeAmount {
			firstAmount = i
		}
	}
	require.GreaterOrEqual(t, firstHash256, 0, "Hash256 field expected but missing")
	require.GreaterOrEqual(t, firstAmount, 0, "Amount field expected but missing")
	assert.Less(t, firstHash256, firstAmount,
		"Hash256 (type 5) must precede Amount (type 6) per XRPL canonical ordering")
}

// TestSignVerifyRoundTrip_AllOptionalFields asserts that a Validation
// populated with every optional field (Hash256, Amount, Vector256, and
// the legacy UINT fee-vote fields) signs and self-verifies. Any
// divergence between the serializer's output and the signing preimage
// — e.g., the fields emitted in a different canonical order — produces
// a signature that verifies against the WRONG preimage, so this test
// fails.
//
// This is the load-bearing regression for the AMOUNT-before-HASH256
// bug: before the fix, adding Amount fee-vote fields to a validation
// produced a signing preimage that didn't match the wire bytes.
func TestSignVerifyRoundTrip_AllOptionalFields(t *testing.T) {
	identity, err := NewValidatorIdentity("snoPBrXtMeMyMHUVTgbuqAfg1SUTb")
	require.NoError(t, err)

	v := buildTestValidation()
	v.NodeID = identity.NodeID
	for i := range v.ConsensusHash {
		v.ConsensusHash[i] = byte(i + 0x40)
	}
	for i := range v.ValidatedHash {
		v.ValidatedHash[i] = byte(i + 0x60)
	}
	// Post-XRPFees AMOUNT triple. These are what exposed the prior
	// canonical-ordering bug: without AMOUNT fields the bug was dormant.
	v.BaseFeeDrops = 10
	v.ReserveBaseDrops = 20
	v.ReserveIncrementDrops = 5
	v.ServerVersion = 0x0200000000000000

	require.NoError(t, identity.SignValidation(v))
	require.NotEmpty(t, v.Signature)

	// Re-parse the serialized form so the verify path reads the same
	// bytes a peer would receive. If serializer and preimage-builder
	// disagree, the signature doesn't match what the peer hashes and
	// verify fails.
	msg := validationToMessage(v)
	reparsed, err := parseSTValidation(msg.Validation)
	require.NoError(t, err)

	assert.NoError(t, verifyValidation(reparsed),
		"signature must verify against the reparsed wire bytes — divergence here means serializer and signing preimage disagree on field order")
}

// TestParseSTValidation_CloseTime pins R6b.5c: the parser must
// surface sfCloseTime onto Validation.CloseTime when present. Rippled
// lists this field as soeOPTIONAL (STValidation.cpp:63); pre-R6b.5c
// the Go parser silently discarded it, so RPC consumers that need
// per-validation close times couldn't get them.
func TestParseSTValidation_CloseTime(t *testing.T) {
	// Craft a minimal validation wire payload with sfCloseTime set.
	// We build it by hand (type UINT32, field 7) and append the
	// minimal required fields around it so the parser doesn't bail
	// on missing mandatory fields.
	closeEpoch := uint32(123456789) // XRPL epoch seconds
	var closeTimeBytes [4]byte
	binary.BigEndian.PutUint32(closeTimeBytes[:], closeEpoch)

	// Build a representative validation via the serializer, then
	// inject sfCloseTime into its byte stream. Easiest: build a
	// Validation with the struct field set and go through a full
	// sign/serialize/reparse cycle below once that path learns to
	// emit sfCloseTime. For now, verify the parser direction only
	// by crafting the minimal wire frame.
	//
	// Minimal required validation: flags(UINT32 field 2),
	// ledger_sequence(UINT32 field 6), signing_time(UINT32 field 9),
	// ledger_hash(HASH256 field 1), node_id(VL(pubkey) field 3),
	// signature(VL field 6). We include sfCloseTime (UINT32 field 7)
	// in canonical position between ledger_sequence and
	// signing_time.
	buf := make([]byte, 0, 256)

	// flags (type 2, field 2) — full validation
	buf = appendFieldHeader(buf, typeUINT32, fieldFlags)
	var flagsBytes [4]byte
	binary.BigEndian.PutUint32(flagsBytes[:], vfFullValidation)
	buf = append(buf, flagsBytes[:]...)

	// ledger_sequence (type 2, field 6)
	buf = appendFieldHeader(buf, typeUINT32, fieldLedgerSequence)
	var seqBytes [4]byte
	binary.BigEndian.PutUint32(seqBytes[:], 999)
	buf = append(buf, seqBytes[:]...)

	// close_time (type 2, field 7) — THE field under test
	buf = appendFieldHeader(buf, typeUINT32, fieldCloseTime)
	buf = append(buf, closeTimeBytes[:]...)

	// signing_time (type 2, field 9)
	buf = appendFieldHeader(buf, typeUINT32, fieldSigningTime)
	var sigTimeBytes [4]byte
	binary.BigEndian.PutUint32(sigTimeBytes[:], 1_000_000)
	buf = append(buf, sigTimeBytes[:]...)

	// ledger_hash (type 5, field 1) — must be non-zero to pass the
	// required-fields check at the end of parseSTValidation.
	buf = appendFieldHeader(buf, typeHash256, fieldLedgerHash)
	ledgerHash := make([]byte, 32)
	for i := range ledgerHash {
		ledgerHash[i] = byte(i + 1)
	}
	buf = append(buf, ledgerHash...)

	// signing_pubkey / node_id (type 7, field 3) — 33-byte secp256k1
	nodeID := make([]byte, 33)
	nodeID[0] = 0x02
	buf = appendFieldHeader(buf, typeBlob, fieldSigningPubKey)
	buf = append(buf, 33) // VL length
	buf = append(buf, nodeID...)

	// signature (type 7, field 6) — dummy; parser doesn't verify here
	buf = appendFieldHeader(buf, typeBlob, fieldSignature)
	buf = append(buf, 70)
	buf = append(buf, make([]byte, 70)...)

	v, err := parseSTValidation(buf)
	require.NoError(t, err, "parser must accept a validation with sfCloseTime")
	assert.False(t, v.CloseTime.IsZero(),
		"CloseTime must be populated when sfCloseTime is present")
	assert.Equal(t, int64(closeEpoch)+protocol.RippleEpochUnix, v.CloseTime.Unix(),
		"CloseTime must decode back to the original XRPL epoch seconds")
}

// TestSFieldTypeCodes_MatchRippled pins R6b.4: every type constant in
// stvalidation.go must match rippled's SField.h values. Off-by-N is
// latent only until a validation field of that type is added; a future
// field would then sort in the wrong (type<<16)|field position.
//
// Source of truth: rippled/include/xrpl/protocol/SField.h:65-87.
func TestSFieldTypeCodes_MatchRippled(t *testing.T) {
	expectations := map[string]struct {
		got  int
		want int
	}{
		"UINT16":    {typeUINT16, 1},
		"UINT32":    {typeUINT32, 2},
		"UINT64":    {typeUINT64, 3},
		"HASH128":   {typeHash128, 4},
		"HASH256":   {typeHash256, 5},
		"AMOUNT":    {typeAmount, 6},
		"VL":        {typeBlob, 7},
		"ACCOUNT":   {typeAccountID, 8},
		"OBJECT":    {typeSTObject, 14},
		"ARRAY":     {typeSTArray, 15},
		"UINT8":     {typeUINT8, 16},
		"HASH160":   {typeHash160, 17},
		"PATHSET":   {typePathSet, 18},
		"VECTOR256": {typeVector256, 19},
		"UINT96":    {typeUINT96, 20},
		"UINT192":   {typeUINT192, 21},
		"UINT384":   {typeUINT384, 22},
		"UINT512":   {typeUINT512, 23},
	}
	for name, tc := range expectations {
		t.Run(name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("%s: got %d, want %d (see rippled SField.h:65-87)", name, tc.got, tc.want)
			}
		})
	}
}

func TestReadFieldHeader(t *testing.T) {
	tests := []struct {
		name      string
		data      []byte
		wantType  int
		wantField int
		wantPos   int
		wantErr   error
	}{
		{name: "extended type code", data: []byte{0x0A, 0x10}, wantType: 0x10, wantField: 10, wantPos: 2},
		{name: "extended field code", data: []byte{0x20, 0x10}, wantType: 2, wantField: 0x10, wantPos: 2},
		{name: "zero type and field", data: []byte{0x00, 0x00, 0x00}, wantErr: errNonCanonicalFieldID},
		{name: "truncated extended type", data: []byte{0x0A}, wantErr: errShortData},
		{name: "truncated extended type with field nine", data: []byte{0x09}, wantErr: errShortData},
		{name: "truncated extended field", data: []byte{0x20}, wantErr: errShortData},
		{name: "empty", data: []byte{}, wantErr: errShortData},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pos := 0
			typeCode, fieldCode, err := readFieldHeader(tc.data, &pos)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantType, typeCode)
			assert.Equal(t, tc.wantField, fieldCode)
			assert.Equal(t, tc.wantPos, pos)
		})
	}
}

func TestSkipFieldDataFixedWidth(t *testing.T) {
	types := []struct {
		name     string
		typeCode int
		size     int
	}{
		{"UInt8", typeUINT8, 1},
		{"UInt16", typeUINT16, 2},
		{"UInt32", typeUINT32, 4},
		{"UInt64", typeUINT64, 8},
		{"Hash128", typeHash128, 16},
		{"Hash160", typeHash160, 20},
		{"Hash256", typeHash256, 32},
		{"UInt384", typeUINT384, 48},
		{"UInt512", typeUINT512, 64},
	}
	for _, typ := range types {
		for _, short := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/short=%t", typ.name, short), func(t *testing.T) {
				data := make([]byte, typ.size+10)
				if short {
					data = data[:typ.size-1]
				}
				pos := 0
				n, err := skipFieldData(typ.typeCode, data, &pos)
				if short {
					require.ErrorIs(t, err, errShortData)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, typ.size, n)
				assert.Equal(t, typ.size, pos)
			})
		}
	}
}

func TestSkipFieldData(t *testing.T) {
	withPrefix := func(size int, first ...byte) []byte {
		data := make([]byte, size)
		copy(data, first)
		return data
	}
	tests := []struct {
		name        string
		typeCode    int
		data        []byte
		wantN       int
		wantPos     int
		wantErr     error
		wantErrText string
	}{
		{name: "native amount", typeCode: typeAmount, data: withPrefix(8, 0x40), wantN: 8, wantPos: 8},
		{name: "non-zero issued amount", typeCode: typeAmount, data: withPrefix(48, 0x80, 0x01), wantN: 48, wantPos: 48},
		{name: "issued amount with non-zero middle byte", typeCode: typeAmount, data: withPrefix(48, 0x80, 0, 0, 0, 0x01), wantN: 48, wantPos: 48},
		{name: "canonical zero issued amount", typeCode: typeAmount, data: withPrefix(48, 0x80), wantN: 48, wantPos: 48},
		{name: "MPT amount", typeCode: typeAmount, data: withPrefix(33, 0x20), wantN: 33, wantPos: 33},
		{name: "native negative zero", typeCode: typeAmount, data: make([]byte, 8), wantErr: errInvalidFieldValue, wantErrText: "negative zero is not canonical"},
		{name: "truncated native amount", typeCode: typeAmount, data: make([]byte, 4), wantErr: errShortData},
		{name: "truncated issued amount", typeCode: typeAmount, data: withPrefix(10, 0x80, 0x01), wantErr: errShortData},
		{name: "truncated MPT amount", typeCode: typeAmount, data: withPrefix(32, 0x20), wantErr: errShortData},
		{name: "blob", typeCode: typeBlob, data: []byte{0x05, 0x01, 0x02, 0x03, 0x04, 0x05}, wantN: 5, wantPos: 6},
		{name: "account ID", typeCode: typeAccountID, data: []byte{0x03, 0xAA, 0xBB, 0xCC}, wantN: 3, wantPos: 4},
		{name: "vector256", typeCode: typeVector256, data: withPrefix(33, 32), wantN: 32, wantPos: 33},
		{name: "object until end marker", typeCode: typeSTObject, data: []byte{0x22, 0x00, 0x00, 0x00, 0x01, 0xE1}, wantN: 6, wantPos: 6},
		{name: "array end marker", typeCode: typeSTArray, data: []byte{0xF1}, wantN: 1, wantPos: 1},
		{name: "path set end marker", typeCode: typePathSet, data: []byte{0x00}, wantN: 1, wantPos: 1},
		{name: "unknown type", typeCode: 99, data: make([]byte, 10), wantErrText: "unknown type code"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pos := 0
			n, err := skipFieldData(tc.typeCode, tc.data, &pos)
			if tc.wantErr != nil || tc.wantErrText != "" {
				require.Error(t, err)
				if tc.wantErr != nil {
					assert.ErrorIs(t, err, tc.wantErr)
				}
				assert.ErrorContains(t, err, tc.wantErrText)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantN, n)
			assert.Equal(t, tc.wantPos, pos)
		})
	}
}

func TestReadVLLength(t *testing.T) {
	tooLong := func(prefix ...byte) []byte { return append(prefix, make([]byte, 918745)...) }
	tests := []struct {
		name    string
		data    []byte
		want    int
		wantErr error
	}{
		{name: "one byte", data: []byte{100}, want: 100},
		{name: "two byte minimum", data: []byte{193, 0}, want: 193},
		{name: "two byte", data: []byte{200, 10}, want: 1995},
		{name: "three byte minimum", data: []byte{241, 0, 0}, want: 12481},
		{name: "truncated two byte", data: []byte{193}, wantErr: errShortData},
		{name: "truncated three byte", data: []byte{241, 0}, wantErr: errShortData},
		{name: "three byte just past maximum", data: tooLong(0xFE, 0xD4, 0x18), wantErr: errVLEncodedTooLong},
		{name: "three byte all ones", data: tooLong(0xFE, 0xFF, 0xFF), wantErr: errVLEncodedTooLong},
		{name: "invalid first byte", data: []byte{255}, wantErr: errInvalidVL},
		{name: "empty", data: []byte{}, wantErr: errShortData},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pos := 0
			n, err := readVLLength(tc.data, &pos)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, n)
		})
	}
}

func TestSkipVLRejectsShortData(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "payload shorter than prefix", data: []byte{10, 0x01, 0x02, 0x03}},
		{name: "missing prefix", data: []byte{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pos := 0
			_, err := skipVL(tc.data, &pos)
			assert.ErrorIs(t, err, errShortData)
		})
	}
}

func TestVLPrefixRoundTrip(t *testing.T) {
	tests := []struct {
		length int
		prefix []byte
	}{
		{length: 0, prefix: []byte{0x00}},
		{length: 100, prefix: []byte{100}},
		{length: 192, prefix: []byte{0xC0}},
		{length: 193, prefix: []byte{0xC1, 0x00}},
		{length: 500, prefix: []byte{0xC2, 0x33}},
		{length: 12480, prefix: []byte{0xF0, 0xFF}},
		{length: 12481, prefix: []byte{0xF1, 0x00, 0x00}},
		{length: 13000, prefix: []byte{0xF1, 0x02, 0x07}},
		{length: 918744, prefix: []byte{0xFE, 0xD4, 0x17}},
		{length: -1},
		{length: 918745},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprint(tc.length), func(t *testing.T) {
			prefix, err := encodeVLPrefix(tc.length)
			if tc.prefix == nil {
				require.ErrorIs(t, err, errVLEncodedTooLong)
				assert.Nil(t, prefix)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.prefix, prefix)

			payload := make([]byte, tc.length)
			for i := range payload {
				payload[i] = byte(i)
			}
			buf := appendVL(nil, payload)
			require.Len(t, buf, len(tc.prefix)+tc.length)
			assert.Equal(t, tc.prefix, buf[:len(tc.prefix)])

			pos := 0
			n, err := readVLLength(buf, &pos)
			require.NoError(t, err)
			assert.Equal(t, tc.length, n)
			assert.Equal(t, payload, buf[pos:pos+n])
		})
	}
}

func TestSkipUntilMarker(t *testing.T) {
	tests := []struct {
		name        string
		data        []byte
		wantN       int
		wantPos     int
		wantErr     error
		wantErrText string
	}{
		{name: "immediate marker", data: []byte{0xE1}, wantN: 1, wantPos: 1},
		{name: "nested field then marker", data: []byte{0x22, 0x00, 0x00, 0x00, 0x01, 0xE1}, wantN: 6, wantPos: 6},
		{name: "missing marker", data: []byte{0x22, 0x00, 0x00, 0x00, 0x01}, wantErrText: "missing end marker"},
		{name: "truncated nested field data", data: []byte{0x22, 0x00, 0x00}, wantErr: errShortData},
		{name: "truncated nested field header", data: []byte{0x09}, wantErr: errShortData},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pos := 0
			n, err := skipUntilMarker(tc.data, &pos, 0xE1)
			if tc.wantErr != nil || tc.wantErrText != "" {
				require.Error(t, err)
				if tc.wantErr != nil {
					assert.ErrorIs(t, err, tc.wantErr)
				}
				assert.ErrorContains(t, err, tc.wantErrText)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantN, n)
			assert.Equal(t, tc.wantPos, pos)
		})
	}
}

func TestAppendFieldHeader(t *testing.T) {
	tests := []struct {
		name      string
		typeCode  int
		fieldCode int
		want      []byte
	}{
		{name: "small type and field", typeCode: 2, fieldCode: 6, want: []byte{0x26}},
		{name: "small type large field", typeCode: 2, fieldCode: 16, want: []byte{0x20, 16}},
		{name: "large type small field", typeCode: 16, fieldCode: 3, want: []byte{3, 16}},
		{name: "large type and field", typeCode: 16, fieldCode: 16, want: []byte{0x00, 16, 16}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, appendFieldHeader(nil, tc.typeCode, tc.fieldCode))
		})
	}
}

func TestParseXRPAmount(t *testing.T) {
	tests := []struct {
		name   string
		data   []byte
		want   uint64
		wantOK bool
	}{
		{name: "wrong length", data: []byte{0x01, 0x02}},
		{name: "issued amount", data: []byte{0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01}},
		{name: "native negative zero", data: make([]byte, 8)},
		{name: "positive drops", data: binary.BigEndian.AppendUint64(nil, 1000|1<<62), want: 1000, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseXRPAmount(tc.data)
			require.Equal(t, tc.wantOK, ok)
			if ok {
				assert.EqualValues(t, tc.want, got)
			}
		})
	}
}

func TestParseSTValidation_OptionalFieldsRoundTrip(t *testing.T) {
	var id1, id2 [32]byte
	for i := range id1 {
		id1[i] = byte(i + 1)
		id2[i] = byte(i + 0x80)
	}
	tests := []struct {
		name   string
		mutate func(*consensus.Validation)
		fields func(*consensus.Validation) []any
	}{
		{
			name: "reserve votes",
			mutate: func(v *consensus.Validation) {
				v.ReserveBase = 200_000_000
				v.ReserveIncrement = 50_000_000
			},
			fields: func(v *consensus.Validation) []any { return []any{v.ReserveBase, v.ReserveIncrement} },
		},
		{
			name: "uint64 fields",
			mutate: func(v *consensus.Validation) {
				v.BaseFee = 10
				v.Cookie = 98765
				v.ServerVersion = 0x0200000000000000
			},
			fields: func(v *consensus.Validation) []any { return []any{v.BaseFee, v.Cookie, v.ServerVersion} },
		},
		{
			name:   "amendments",
			mutate: func(v *consensus.Validation) { v.Amendments = [][32]byte{id1, id2} },
			fields: func(v *consensus.Validation) []any { return []any{v.Amendments} },
		},
		{
			name: "consensus and validated hashes",
			mutate: func(v *consensus.Validation) {
				for i := range v.ConsensusHash {
					v.ConsensusHash[i] = byte(i + 0x10)
					v.ValidatedHash[i] = byte(i + 0x20)
				}
			},
			fields: func(v *consensus.Validation) []any { return []any{v.ConsensusHash, v.ValidatedHash} },
		},
		{
			name: "zero flags partial",
			mutate: func(v *consensus.Validation) {
				v.Flags = 0
				v.Full = false
			},
			fields: func(v *consensus.Validation) []any { return []any{v.Flags, v.Full} },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := buildTestValidation()
			tc.mutate(orig)
			parsed, err := parseSTValidation(serializeSTValidation(orig))
			require.NoError(t, err)
			assert.Equal(t, tc.fields(orig), tc.fields(parsed))
		})
	}
}

func TestParseSTValidation_RejectsMalformed(t *testing.T) {
	shortSigningKey := func() []byte {
		var buf []byte
		buf = appendFieldHeader(buf, typeUINT32, fieldFlags)
		buf = binary.BigEndian.AppendUint32(buf, vfFullValidation)
		buf = appendFieldHeader(buf, typeUINT32, fieldLedgerSequence)
		buf = binary.BigEndian.AppendUint32(buf, 10)
		buf = appendFieldHeader(buf, typeUINT32, fieldSigningTime)
		buf = binary.BigEndian.AppendUint32(buf, 828618000)
		ledgerHash := make([]byte, 32)
		ledgerHash[0] = 0xAA
		buf = appendFieldHeader(buf, typeHash256, fieldLedgerHash)
		buf = append(buf, ledgerHash...)
		buf = appendFieldHeader(buf, typeBlob, fieldSigningPubKey)
		buf = appendVL(buf, make([]byte, 20))
		buf = appendFieldHeader(buf, typeBlob, fieldSignature)
		return appendVL(buf, make([]byte, 70))
	}
	// Flags, seven UInt32 and three UInt16 fields leave an extended header
	// in the final byte with its type byte truncated.
	truncatedFinalHeader := func() []byte {
		buf := make([]byte, 50)
		buf[0] = 0x22
		pos := 5
		for range 7 {
			buf[pos] = 0x21
			pos += 5
		}
		for range 3 {
			buf[pos] = 0x11
			pos += 3
		}
		buf[49] = 0x09
		return buf
	}
	unsigned := func() []byte {
		v := buildTestValidation()
		v.Signature = nil
		return serializeSTValidation(v)
	}
	partialAmendment := func() []byte {
		extra := appendFieldHeader(nil, typeVector256, fieldAmendments)
		extra = appendVL(extra, make([]byte, 33))
		return append(serializeSTValidation(buildTestValidation()), extra...)
	}
	tests := []struct {
		name    string
		blob    []byte
		wantErr error
	}{
		{name: "leading end-of-object", blob: make([]byte, 51)},
		{name: "extended header reads end-of-object", blob: append([]byte{0x0F}, make([]byte, 49)...)},
		{name: "truncated final field header", blob: truncatedFinalHeader()},
		{name: "short signing public key", blob: shortSigningKey(), wantErr: errInvalidFieldValue},
		{name: "missing signature", blob: unsigned(), wantErr: errMissingFields},
		{name: "amendments not a multiple of 32 bytes", blob: partialAmendment(), wantErr: errInvalidFieldValue},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSTValidation(tc.blob)
			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}
