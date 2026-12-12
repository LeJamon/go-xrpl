package sign

import (
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

// SignerAccountState is the resolved ledger state of a multi-sign signer's
// account, as consumed by the shared authorization decision. found=false marks
// a phantom account (absent from the ledger); when found, flags and regularKey
// carry the values needed for the master/regular-key decision.
type SignerAccountState struct {
	found      bool
	flags      uint32
	regularKey string
}

// NewSignerAccountState builds a resolved signer account state. found=false
// marks a phantom account; otherwise flags and regularKey carry the values the
// master/regular-key decision needs.
func NewSignerAccountState(found bool, flags uint32, regularKey string) SignerAccountState {
	return SignerAccountState{found: found, flags: flags, regularKey: regularKey}
}

// authorizeMultiSigner is the single source of truth for the multi-sign signer
// authorization decision table, used by preclaim's multi-sign checks. It
// decides whether one signer is authorized to sign, given the account ID
// derived from the signer's public key and the signer account's ledger state.
//
// Returns TesSUCCESS when the signer is authorized, or the matching TER code:
//   - TefMASTER_DISABLED when signing with a disabled master key
//   - TefBAD_SIGNATURE when the key matches neither a phantom/master nor the
//     account's regular key
//
// The three accepted relationships mirror rippled Transactor::checkMultiSign
// (Transactor.cpp:825-895):
//  1. Phantom — derivedAccount == signerAccount and the account is not in the
//     ledger: always allowed.
//  2. Master key — derivedAccount == signerAccount and the account exists with
//     the master key enabled.
//  3. Regular key — derivedAccount != signerAccount and matches the account's
//     RegularKey.
//
// Sortedness/duplicate/quorum and crypto verification are the callers'
// responsibility — this function only renders the per-signer authorization
// verdict.
func AuthorizeMultiSigner(signerAccount, derivedAccount string, acct SignerAccountState) ter.Result {
	if derivedAccount == signerAccount {
		// Phantom or Master key. Phantoms (absent account) always pass.
		if acct.found && acct.flags&state.LsfDisableMaster != 0 {
			return ter.TefMASTER_DISABLED
		}
		return ter.TesSUCCESS
	}
	// Regular key: the account must exist and its RegularKey must match.
	if !acct.found || acct.regularKey == "" || derivedAccount != acct.regularKey {
		return ter.TefBAD_SIGNATURE
	}
	return ter.TesSUCCESS
}
