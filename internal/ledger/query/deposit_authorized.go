package query

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sort"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx/credential"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// DepositAuthorized checks both accounts and any supplied credentials on one ledger.
func DepositAuthorized(ctx context.Context, targetLedger *ledger.Ledger, sourceAccount, destinationAccount string, credentials []string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, srcIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(sourceAccount)
	if err != nil {
		return false, fmt.Errorf("invalid source_account address: %w", err)
	}
	var srcID [20]byte
	copy(srcID[:], srcIDBytes)

	_, dstIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(destinationAccount)
	if err != nil {
		return false, fmt.Errorf("invalid destination_account address: %w", err)
	}
	var dstID [20]byte
	copy(dstID[:], dstIDBytes)

	srcKey := keylet.Account(srcID)
	exists, err := targetLedger.ExistsContext(ctx, srcKey)
	if err != nil {
		return false, fmt.Errorf("failed to check source account existence: %w", err)
	}
	if !exists {
		return false, svcerr.ErrSrcAccountNotFound
	}

	dstKey := keylet.Account(dstID)
	dstData, err := targetLedger.ReadContext(ctx, dstKey)
	if err != nil {
		return false, fmt.Errorf("failed to read destination account: %w", err)
	}
	if dstData == nil {
		return false, svcerr.ErrDstAccountNotFound
	}
	dstAccountRoot, err := state.ParseAccountRoot(dstData)
	if err != nil {
		return false, fmt.Errorf("failed to parse destination account data: %w", err)
	}

	depositAuthRequired := (dstAccountRoot.Flags & state.LsfDepositAuth) != 0

	// Self-deposit is always authorized.
	sameAccount := srcID == dstID

	// Validate credentials on-ledger if provided.
	var sortedCredPairs []keylet.CredentialPair
	credentialsPresent := credentials != nil
	if credentialsPresent {
		if len(credentials) == 0 {
			return false, svcerr.ErrEmptyCredentials
		}
		if len(credentials) > 8 {
			return false, svcerr.ErrTooManyCredentials
		}
		sortedCredPairs, err = validateCredentialsOnLedger(ctx, targetLedger, credentials, srcID)
		if err != nil {
			return false, err
		}
	}

	depositAuthorized := true
	if depositAuthRequired && !sameAccount {
		// Direct account-to-account preauth.
		depositPreauthKey := keylet.DepositPreauth(dstID, srcID)
		exists, err := targetLedger.ExistsContext(ctx, depositPreauthKey)
		if err != nil {
			return false, fmt.Errorf("failed to check deposit preauthorization: %w", err)
		}
		depositAuthorized = exists

		// Fall back to credential-based preauth.
		if !depositAuthorized && credentialsPresent {
			credPreauthKey := keylet.DepositPreauthCredentials(dstID, sortedCredPairs)
			exists, err := targetLedger.ExistsContext(ctx, credPreauthKey)
			if err != nil {
				return false, fmt.Errorf("failed to check credential deposit preauthorization: %w", err)
			}
			depositAuthorized = exists
		}
	}

	return depositAuthorized, nil
}

// validateCredentialsOnLedger checks each credential ID against the ledger
// (existence, acceptance, expiry, ownership subject==srcAcct, duplicate
// issuer+type) and returns the sorted pairs for the preauth lookup. Errors wrap
// svcerr.ErrBadCredentials so the handler maps them via errors.Is.
func validateCredentialsOnLedger(ctx context.Context, targetLedger *ledger.Ledger, credentials []string, srcAcct [20]byte) ([]keylet.CredentialPair, error) {
	type credKey struct {
		issuer         [20]byte
		credentialType string
	}

	seen := make(map[credKey]struct{})
	pairs := make([]keylet.CredentialPair, 0, len(credentials))

	// Parent close time in Ripple-epoch seconds for the expiry check.
	var parentCloseTimeSecs uint32
	if t := targetLedger.ParentCloseTime(); !t.IsZero() {
		switch secs := protocol.RippleSeconds(t); {
		case secs > math.MaxUint32:
			parentCloseTimeSecs = math.MaxUint32
		case secs > 0:
			parentCloseTimeSecs = uint32(secs)
		}
	}

	for _, value := range credentials {
		var credHash [32]byte
		if value != "0" {
			var err error
			credHash, err = protocol.Hash256FromHex(value)
			if err != nil {
				return nil, svcerr.ErrInvalidCredentialFormat
			}
		}
		// A zero key names an entry that cannot exist.
		if credHash == ([32]byte{}) {
			return nil, fmt.Errorf("%w: credentials don't exist", svcerr.ErrBadCredentials)
		}

		credKeylet := keylet.CredentialByID(credHash)
		credData, err := targetLedger.ReadContext(ctx, credKeylet)
		if err != nil {
			return nil, err
		}
		if credData == nil {
			return nil, fmt.Errorf("%w: credentials don't exist", svcerr.ErrBadCredentials)
		}

		credEntry, err := credential.ParseCredentialEntry(credData)
		if err != nil {
			return nil, fmt.Errorf("%w: credentials don't exist", svcerr.ErrBadCredentials)
		}

		// Check accepted flag.
		if !credEntry.IsAccepted() {
			return nil, fmt.Errorf("%w: credentials aren't accepted", svcerr.ErrBadCredentials)
		}

		// Check expiry.
		if credential.CheckCredentialExpired(credEntry, parentCloseTimeSecs) {
			return nil, fmt.Errorf("%w: credentials are expired", svcerr.ErrBadCredentials)
		}

		// Check ownership: subject must match source account.
		if credEntry.Subject != srcAcct {
			return nil, fmt.Errorf("%w: credentials doesn't belong to the root account", svcerr.ErrBadCredentials)
		}

		// Check for duplicates (same issuer + credentialType).
		key := credKey{
			issuer:         credEntry.Issuer,
			credentialType: string(credEntry.CredentialType),
		}
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("%w: duplicates in credentials", svcerr.ErrBadCredentials)
		}
		seen[key] = struct{}{}

		pairs = append(pairs, keylet.CredentialPair{
			Issuer:         credEntry.Issuer,
			CredentialType: credEntry.CredentialType,
		})
	}

	// Sort by (issuer, credentialType) for a deterministic keylet.
	sort.Slice(pairs, func(i, j int) bool {
		cmp := bytes.Compare(pairs[i].Issuer[:], pairs[j].Issuer[:])
		if cmp != 0 {
			return cmp < 0
		}
		return bytes.Compare(pairs[i].CredentialType, pairs[j].CredentialType) < 0
	})

	return pairs, nil
}
