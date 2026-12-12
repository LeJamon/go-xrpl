//go:build cgo

package mptcrypto

/*
#cgo pkg-config: goxrpl-mpt-crypto
#include "shim.h"
*/
import "C"

import (
	"unsafe"

	_ "github.com/LeJamon/go-xrpl/crypto/secp256k1/shim"
)

func bytePtr(value []byte) *C.uint8_t { return (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(value))) }

// Available reports whether the native cryptographic context initialized.
func Available() bool { return C.go_mpt_available() == 1 }

func bytesResult(value []byte, ok bool) ([]byte, bool) {
	if !ok {
		return nil, false
	}
	return value, true
}

// ValidPublicKey reports whether value is a valid compressed public key.
func ValidPublicKey(value []byte) bool {
	return len(value) == PublicKeySize && C.go_mpt_valid_pubkey(bytePtr(value)) == 1
}

// ValidCommitment reports whether value is a valid Pedersen commitment.
func ValidCommitment(value []byte) bool { return ValidPublicKey(value) }

// ValidCiphertext reports whether value is a valid encrypted balance.
func ValidCiphertext(value []byte) bool {
	return len(value) == CiphertextSize && C.go_mpt_valid_ciphertext(bytePtr(value)) == 1
}

func combine(a, b []byte, subtract bool) ([]byte, bool) {
	if len(a) != CiphertextSize || len(b) != CiphertextSize {
		return nil, false
	}
	out := make([]byte, CiphertextSize)
	var ok C.int
	if subtract {
		ok = C.go_mpt_subtract(bytePtr(a), bytePtr(b), bytePtr(out))
	} else {
		ok = C.go_mpt_add(bytePtr(a), bytePtr(b), bytePtr(out))
	}
	return bytesResult(out, ok == 1)
}

// AddCiphertexts adds two encrypted balances.
func AddCiphertexts(a, b []byte) ([]byte, bool) { return combine(a, b, false) }

// SubtractCiphertexts subtracts one encrypted balance from another.
func SubtractCiphertexts(a, b []byte) ([]byte, bool) { return combine(a, b, true) }

// CanonicalZero creates the canonical encrypted zero for an account and issuance.
func CanonicalZero(pub []byte, account [20]byte, issuance [24]byte) ([]byte, bool) {
	if len(pub) != PublicKeySize {
		return nil, false
	}
	out := make([]byte, CiphertextSize)
	ok := C.go_mpt_canonical_zero(bytePtr(pub), bytePtr(account[:]), bytePtr(issuance[:]), bytePtr(out)) == 1
	return bytesResult(out, ok)
}

// ConvertContext derives the proof context for a confidential conversion.
func ConvertContext(account [20]byte, issuance [24]byte, sequence uint32) ([32]byte, bool) {
	var out [32]byte
	ok := C.go_mpt_convert_context(bytePtr(account[:]), bytePtr(issuance[:]), C.uint32_t(sequence), bytePtr(out[:])) == 1
	if !ok {
		return [32]byte{}, false
	}
	return out, ok
}

// ConvertBackContext derives the proof context for a conversion back to a public balance.
func ConvertBackContext(account [20]byte, issuance [24]byte, sequence, version uint32) ([32]byte, bool) {
	var out [32]byte
	ok := C.go_mpt_convert_back_context(bytePtr(account[:]), bytePtr(issuance[:]), C.uint32_t(sequence), C.uint32_t(version), bytePtr(out[:])) == 1
	if !ok {
		return [32]byte{}, false
	}
	return out, ok
}

// SendContext derives the proof context for a confidential transfer.
func SendContext(account [20]byte, issuance [24]byte, sequence uint32, destination [20]byte, version uint32) ([32]byte, bool) {
	var out [32]byte
	ok := C.go_mpt_send_context(bytePtr(account[:]), bytePtr(issuance[:]), C.uint32_t(sequence), bytePtr(destination[:]), C.uint32_t(version), bytePtr(out[:])) == 1
	if !ok {
		return [32]byte{}, false
	}
	return out, ok
}

// ClawbackContext derives the proof context for a confidential clawback.
func ClawbackContext(account [20]byte, issuance [24]byte, sequence uint32, holder [20]byte) ([32]byte, bool) {
	var out [32]byte
	ok := C.go_mpt_clawback_context(bytePtr(account[:]), bytePtr(issuance[:]), C.uint32_t(sequence), bytePtr(holder[:]), bytePtr(out[:])) == 1
	if !ok {
		return [32]byte{}, false
	}
	return out, ok
}

func validParticipant(p Participant) bool {
	return len(p.PublicKey) == PublicKeySize && len(p.Ciphertext) == CiphertextSize
}

// VerifyRevealed verifies that a revealed amount matches participant ciphertexts.
func VerifyRevealed(amount uint64, blind [32]byte, holder, issuer Participant, auditor *Participant) bool {
	if !validParticipant(holder) || !validParticipant(issuer) {
		return false
	}
	zeroPub := make([]byte, PublicKeySize)
	zeroCT := make([]byte, CiphertextSize)
	hasAuditor, auditorPub, auditorCT := C.int(0), zeroPub, zeroCT
	if auditor != nil {
		if !validParticipant(*auditor) {
			return false
		}
		hasAuditor, auditorPub, auditorCT = 1, auditor.PublicKey, auditor.Ciphertext
	}
	return C.go_mpt_verify_revealed(C.uint64_t(amount), bytePtr(blind[:]), bytePtr(holder.PublicKey), bytePtr(holder.Ciphertext), bytePtr(issuer.PublicKey), bytePtr(issuer.Ciphertext), hasAuditor, bytePtr(auditorPub), bytePtr(auditorCT)) == 1
}

// VerifyConvert verifies a confidential conversion proof.
func VerifyConvert(proof, pub []byte, context [32]byte) bool {
	return len(proof) == ConvertProofSize && len(pub) == PublicKeySize && C.go_mpt_verify_convert(bytePtr(proof), bytePtr(pub), bytePtr(context[:])) == 1
}

// VerifyConvertBack verifies a confidential conversion-back proof.
func VerifyConvertBack(proof, pub, spending, commitment []byte, amount uint64, context [32]byte) bool {
	return len(proof) == ConvertBackProofSize && len(pub) == PublicKeySize && len(spending) == CiphertextSize && len(commitment) == CommitmentSize && C.go_mpt_verify_convert_back(bytePtr(proof), bytePtr(pub), bytePtr(spending), bytePtr(commitment), C.uint64_t(amount), bytePtr(context[:])) == 1
}

// VerifySend verifies a confidential transfer proof.
func VerifySend(proof []byte, sender, destination, issuer Participant, auditor *Participant, spending, amountCommitment, balanceCommitment []byte, context [32]byte) bool {
	if len(proof) != SendProofSize || !validParticipant(sender) || !validParticipant(destination) || !validParticipant(issuer) || len(spending) != CiphertextSize || len(amountCommitment) != CommitmentSize || len(balanceCommitment) != CommitmentSize {
		return false
	}
	participants := []Participant{sender, destination, issuer}
	if auditor != nil {
		if !validParticipant(*auditor) {
			return false
		}
		participants = append(participants, *auditor)
	}
	var pubs [4 * PublicKeySize]byte
	var ciphertexts [4 * CiphertextSize]byte
	for i, value := range participants {
		copy(pubs[i*PublicKeySize:], value.PublicKey)
		copy(ciphertexts[i*CiphertextSize:], value.Ciphertext)
	}
	return C.go_mpt_verify_send(bytePtr(proof), bytePtr(pubs[:]), bytePtr(ciphertexts[:]), C.uint8_t(len(participants)), bytePtr(spending), bytePtr(amountCommitment), bytePtr(balanceCommitment), bytePtr(context[:])) == 1
}

// VerifyClawback verifies a confidential clawback proof.
func VerifyClawback(proof, pub, ciphertext []byte, amount uint64, context [32]byte) bool {
	return len(proof) == ClawbackProofSize && len(pub) == PublicKeySize && len(ciphertext) == CiphertextSize && C.go_mpt_verify_clawback(bytePtr(proof), C.uint64_t(amount), bytePtr(pub), bytePtr(ciphertext), bytePtr(context[:])) == 1
}

// RerandomizeCiphertext rerandomizes an encrypted balance.
func RerandomizeCiphertext(ciphertext, pub []byte, randomness [32]byte) ([]byte, bool) {
	if len(ciphertext) != CiphertextSize || len(pub) != PublicKeySize {
		return nil, false
	}
	out := make([]byte, CiphertextSize)
	return bytesResult(out, C.go_mpt_rerandomize(bytePtr(ciphertext), bytePtr(pub), bytePtr(randomness[:]), bytePtr(out)) == 1)
}

// GenerateKeyPair creates a confidential MPT key pair.
func GenerateKeyPair() ([32]byte, []byte, bool) {
	var private [32]byte
	public := make([]byte, PublicKeySize)
	ok := C.go_mpt_generate_keypair(bytePtr(private[:]), bytePtr(public)) == 1
	if !ok {
		return [32]byte{}, nil, false
	}
	return private, public, ok
}

// GenerateBlindingFactor creates a cryptographically secure blinding factor.
func GenerateBlindingFactor() ([32]byte, bool) {
	var blind [32]byte
	ok := C.go_mpt_generate_blinding(bytePtr(blind[:])) == 1
	if !ok {
		return [32]byte{}, false
	}
	return blind, ok
}

// EncryptAmount encrypts an amount for a public key.
func EncryptAmount(amount uint64, public []byte, blind [32]byte) ([]byte, bool) {
	if len(public) != PublicKeySize {
		return nil, false
	}
	out := make([]byte, CiphertextSize)
	return bytesResult(out, C.go_mpt_encrypt(C.uint64_t(amount), bytePtr(public), bytePtr(blind[:]), bytePtr(out)) == 1)
}

// GenerateConvertProof creates a confidential conversion proof.
func GenerateConvertProof(public []byte, private [32]byte, context [32]byte) ([]byte, bool) {
	if len(public) != PublicKeySize {
		return nil, false
	}
	out := make([]byte, ConvertProofSize)
	return bytesResult(out, C.go_mpt_generate_convert_proof(bytePtr(public), bytePtr(private[:]), bytePtr(context[:]), bytePtr(out)) == 1)
}

// PedersenCommitment creates a commitment to an amount and blinding factor.
func PedersenCommitment(amount uint64, blind [32]byte) ([]byte, bool) {
	out := make([]byte, CommitmentSize)
	return bytesResult(out, C.go_mpt_commitment(C.uint64_t(amount), bytePtr(blind[:]), bytePtr(out)) == 1)
}

// GenerateConvertBackProof creates a confidential conversion-back proof.
func GenerateConvertBackProof(private [32]byte, public []byte, context [32]byte, amount uint64, balanceCommitment []byte, balance uint64, spending []byte, balanceBlind [32]byte) ([]byte, bool) {
	if len(public) != PublicKeySize || len(balanceCommitment) != CommitmentSize || len(spending) != CiphertextSize {
		return nil, false
	}
	out := make([]byte, ConvertBackProofSize)
	ok := C.go_mpt_generate_convert_back_proof(bytePtr(private[:]), bytePtr(public), bytePtr(context[:]), C.uint64_t(amount), bytePtr(balanceCommitment), C.uint64_t(balance), bytePtr(spending), bytePtr(balanceBlind[:]), bytePtr(out)) == 1
	return bytesResult(out, ok)
}

// GenerateSendProof creates a confidential transfer proof.
func GenerateSendProof(private [32]byte, amount uint64, participants []Participant, transactionBlind [32]byte, context [32]byte, amountCommitment, balanceCommitment []byte, balance uint64, spending []byte, balanceBlind [32]byte) ([]byte, bool) {
	if (len(participants) != 3 && len(participants) != 4) || len(amountCommitment) != CommitmentSize || len(balanceCommitment) != CommitmentSize || len(spending) != CiphertextSize {
		return nil, false
	}
	var pubs [4 * PublicKeySize]byte
	var ciphertexts [4 * CiphertextSize]byte
	for i, value := range participants {
		if !validParticipant(value) {
			return nil, false
		}
		copy(pubs[i*PublicKeySize:], value.PublicKey)
		copy(ciphertexts[i*CiphertextSize:], value.Ciphertext)
	}
	out := make([]byte, SendProofSize)
	ok := C.go_mpt_generate_send_proof(bytePtr(private[:]), C.uint64_t(amount), bytePtr(pubs[:]), bytePtr(ciphertexts[:]), C.uint8_t(len(participants)), bytePtr(transactionBlind[:]), bytePtr(context[:]), bytePtr(amountCommitment), bytePtr(balanceCommitment), C.uint64_t(balance), bytePtr(spending), bytePtr(balanceBlind[:]), bytePtr(out)) == 1
	return bytesResult(out, ok)
}

// GenerateClawbackProof creates a confidential clawback proof.
func GenerateClawbackProof(private [32]byte, public []byte, context [32]byte, amount uint64, ciphertext []byte) ([]byte, bool) {
	if len(public) != PublicKeySize || len(ciphertext) != CiphertextSize {
		return nil, false
	}
	out := make([]byte, ClawbackProofSize)
	ok := C.go_mpt_generate_clawback_proof(bytePtr(private[:]), bytePtr(public), bytePtr(context[:]), C.uint64_t(amount), bytePtr(ciphertext), bytePtr(out)) == 1
	return bytesResult(out, ok)
}
