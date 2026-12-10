package fieldpresence_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/crypto/mptcrypto"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	txcore "github.com/LeJamon/go-xrpl/internal/tx"
	mpttx "github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestConfidentialMPTClawbackPresentEmptyHolderIsZeroAccount(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeatureNow("ConfidentialTransfer")
	alice := jtx.NewAccount("confidential-alice")
	env.Fund(alice)
	env.Close()
	beforeBalance, beforeSequence := env.Balance(alice), env.Seq(alice)

	issuanceID := keylet.MakeMPTID(1, alice.ID)
	clawback := &mpttx.ConfidentialMPTClawback{
		BaseTx:            *txcore.NewBaseTx(txcore.TypeConfidentialMPTClawback, alice.Address),
		MPTokenIssuanceID: hex.EncodeToString(issuanceID[:]),
		MPTAmount:         1,
		ZKProof:           strings.Repeat("11", mptcrypto.ClawbackProofSize),
	}
	clawback.SetPresentFields(map[string]bool{"Holder": true})
	result := env.SubmitSignedBinary(clawback)

	jtx.RequireTxClaimed(t, result, "tecNO_TARGET")
	require.Equal(t, beforeSequence+1, env.Seq(alice))
	require.Equal(t, beforeBalance-result.Fee, env.Balance(alice))
}
