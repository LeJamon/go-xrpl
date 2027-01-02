package peermanagement

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/assert"
)

func TestChargeForReasonHaveSetHashSize(t *testing.T) {
	charge := chargeForReason("have-set-hashsize")

	assert.Equal(t, resource.FeeMalformedRequest(), charge)
}

func TestChargeForReasonHaveSetDuplicate(t *testing.T) {
	charge := chargeForReason("have-set-duplicate")

	assert.Equal(t, resource.FeeUselessData(), charge)
}

func TestChargeForReasonValidationNotCurrent(t *testing.T) {
	charge := chargeForReason("validation-not-current")

	assert.Equal(t, resource.FeeUselessData(), charge)
	assert.Equal(t, 150, charge.Cost())
}

func TestChargeForReasonProtocolTiers(t *testing.T) {
	tests := map[string]resource.Charge{
		"cluster-no-pubkey":               resource.FeeUselessData(),
		"cluster-not-member":              resource.FeeUselessData(),
		"get-objects-txn-unnegotiated":    resource.FeeMalformedRequest(),
		"get-ledger-sequence-mismatch":    resource.FeeMalformedRequest(),
		"have-transactions-unnegotiated":  resource.FeeMalformedRequest(),
		"have-transactions-hashsize":      resource.FeeMalformedRequest(),
		"transactions-batch-unnegotiated": resource.FeeMalformedRequest(),
		"proposal-malformed-pubkey-type":  resource.FeeInvalidSignature(),
		"proposal-invalid-signature":      resource.FeeInvalidSignature(),
		"replay-delta-malformed":          resource.FeeMalformedData(),
		"replay-delta-verify":             resource.FeeInvalidData(),
		"validation-invalid-signature":    resource.FeeInvalidSignature(),
		"vl-coll-oversized-manifest":      resource.FeeMalformedData(),
		"vl-coll-too-many-blobs":          resource.FeeInvalidData(),
		"transactions-batch-too-large":    resource.FeeInvalidData(),
		"endpoints-too-large":             resource.FeeInvalidData(),
	}
	for reason, want := range tests {
		t.Run(reason, func(t *testing.T) {
			assert.Equal(t, want, chargeForReason(reason))
		})
	}
}

func TestChargeForReasonOversizedGetObjectsWire(t *testing.T) {
	assert.Equal(t, OversizedGetObjectByHashFee(true, hardMaxReplyNodes), chargeForReason("get-objects-oversized-wire"))
}
