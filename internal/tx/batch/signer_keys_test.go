package batch

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/stretchr/testify/require"
)

const testSignerKey = "ED9434799226374926EDA3B54B1B461B4ABF7237962EAE18528FEA67595397FA32"

func orderedTestSigners(t *testing.T) (string, string) {
	t.Helper()
	first, err := state.DecodeAccountID(testSigner1)
	require.NoError(t, err)
	second, err := state.DecodeAccountID(testSigner2)
	require.NoError(t, err)
	if bytes.Compare(first[:], second[:]) < 0 {
		return testSigner1, testSigner2
	}
	return testSigner2, testSigner1
}

// Reference: rippled Batch.cpp preflightSigValidated, which checks each
// BatchSigner with Transactor.cpp preflightCheckSigningKeys.
func TestBatchSignerSigningKeys(t *testing.T) {
	const weak = "ED0000000000000000000000000000000000000000000000000000000000000000"
	notAKey := "04" + strings.Repeat("11", 32)
	low, high := orderedTestSigners(t)
	single := func(account, key string) BatchSigner {
		return BatchSigner{BatchSigner: BatchSignerData{Account: account, SigningPubKey: key}}
	}
	multi := func(account string, keys ...string) BatchSigner {
		signers := make([]tx.SignerWrapper, len(keys))
		for i, key := range keys {
			signers[i] = tx.SignerWrapper{Signer: tx.Signer{Account: testOuter, SigningPubKey: key}}
		}
		return BatchSigner{BatchSigner: BatchSignerData{Account: account, Signers: signers}}
	}
	presentKey := func(signer BatchSigner) BatchSigner {
		signer.BatchSigner.signingPubKeySet = true
		return signer
	}
	tests := []struct {
		name    string
		signers []BatchSigner
		before  ter.Result
		cleanup ter.Result
	}{
		{"regular keys", []BatchSigner{single(low, testSignerKey), single(high, testSignerKey)}, ter.TesSUCCESS, ter.TesSUCCESS},
		{"weak key", []BatchSigner{single(low, testSignerKey), single(high, weak)}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"invalid key", []BatchSigner{single(low, notAKey), single(high, testSignerKey)}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"weak nested key", []BatchSigner{multi(low, testSignerKey, weak), single(high, testSignerKey)}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"invalid nested key", []BatchSigner{multi(low, notAKey), single(high, testSignerKey)}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"empty key with nested signers", []BatchSigner{presentKey(multi(low, testSignerKey)), single(high, testSignerKey)}, ter.TesSUCCESS, ter.TemBAD_SIGNATURE},
		{"absent key with nested signers", []BatchSigner{multi(low, testSignerKey), single(high, testSignerKey)}, ter.TesSUCCESS, ter.TesSUCCESS},
		{"empty key beats its own required check", []BatchSigner{presentKey(multi(high, testSignerKey))}, ter.TemBAD_SIGNER, ter.TemBAD_SIGNATURE},
		{"empty key beats later outer signer", []BatchSigner{presentKey(multi(low, testSignerKey)), single(testOuter, testSignerKey)}, ter.TemBAD_SIGNER, ter.TemBAD_SIGNATURE},
		{"invalid key beats later outer signer", []BatchSigner{single(low, notAKey), single(testOuter, testSignerKey)}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"invalid key beats its own required check", []BatchSigner{single(high, notAKey)}, ter.TemBAD_SIGNATURE, ter.TemBAD_SIGNATURE},
		{"earlier required check beats invalid key", []BatchSigner{single(high, testSignerKey), single(high, notAKey)}, ter.TemBAD_SIGNER, ter.TemBAD_SIGNER},
		{"earlier duplicate beats invalid key", []BatchSigner{single(low, testSignerKey), single(low, notAKey)}, ter.TemBAD_SIGNER, ter.TemBAD_SIGNER},
	}
	for _, cleanup := range []bool{false, true} {
		rules := amendment.AllSupportedRules()
		if !cleanup {
			rules = amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported).Disable(amendment.FeatureFixCleanup3_5_0).Build()
		}
		for _, test := range tests {
			t.Run(fmt.Sprintf("cleanup=%t/%s", cleanup, test.name), func(t *testing.T) {
				b := NewBatch(testOuter)
				b.AddInnerTransaction(makeTestPaymentFrom(testSigner1))
				b.AddInnerTransaction(makeTestPaymentFrom(testSigner2))
				b.SetFlags(BatchFlagAllOrNothing)
				b.BatchSigners = test.signers
				require.NoError(t, b.Validate())
				want := test.before
				if cleanup {
					want = test.cleanup
				}
				err := b.PreflightSigValidated(rules)
				if want == ter.TesSUCCESS {
					require.NoError(t, err)
					return
				}
				var re *ter.ResultError
				require.True(t, errors.As(err, &re), "error %v", err)
				require.Equal(t, want, re.Code)
			})
		}
	}
}
