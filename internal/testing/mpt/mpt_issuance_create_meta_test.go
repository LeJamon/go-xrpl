// Confirmation test that a plain MPTokenIssuanceCreate produces exactly the
// CreatedNode NewFields rippled does. Investigated as a candidate
// meta-completeness divergence; the goXRPL created SLE matches rippled
// (MPTokenIssuanceCreate.cpp:113-135): sfFlags (& ~tfUniversal),
// sfOutstandingAmount (soeREQUIRED, initialized to 0) and sfOwnerNode=0 hold
// their value-default, so the NewFields filter (ApplyStateTable.cpp:248-254,
// `!obj.isDefault()`) drops them, leaving {Issuer, Sequence}.
package mpt_test

import (
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	mpttx "github.com/LeJamon/go-xrpl/internal/tx/mpt"
	"github.com/stretchr/testify/require"
)

func TestMPTokenIssuanceCreate_Meta_NewFields(t *testing.T) {
	env := jtx.NewTestEnv(t)
	alice := jtx.NewAccount("alice")
	env.FundAmount(alice, uint64(jtx.XRP(100000)))
	env.Close()

	c := mpttx.NewMPTokenIssuanceCreate(alice.Address)
	c.Fee = "10"
	res := env.Submit(c)
	jtx.RequireTxSuccess(t, res)
	require.NotNil(t, res.Metadata)

	var nf map[string]any
	for _, n := range res.Metadata.AffectedNodes {
		if n.NodeType == "CreatedNode" && n.LedgerEntryType == "MPTokenIssuance" {
			nf = n.NewFields()
		}
	}
	require.NotNil(t, nf, "MPTokenIssuance CreatedNode expected")
	require.Equal(t, alice.Address, nf["Issuer"])
	require.Contains(t, nf, "Sequence")
	require.NotContains(t, nf, "OutstandingAmount", "OutstandingAmount=0 is default; excluded from NewFields")
	require.NotContains(t, nf, "OwnerNode", "OwnerNode=0 (page 0) is default; excluded from NewFields")
	require.NotContains(t, nf, "Flags", "Flags=0 is default; excluded from NewFields")
}

func TestMPTokenIssuanceCreate_Meta_ImmutableFlags(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeature("DynamicMPT")
	env.Close()
	alice := jtx.NewAccount("alice")
	env.FundAmount(alice, uint64(jtx.XRP(100000)))
	env.Close()

	immutable := mpttx.TifMPTCanTrade | mpttx.TifMPTMetadata
	create := mpttx.NewMPTokenIssuanceCreate(alice.Address)
	create.Fee = "10"
	create.ImmutableFlags = &immutable
	result := env.Submit(create)
	jtx.RequireTxSuccess(t, result)

	var newFields map[string]any
	for _, node := range result.Metadata.AffectedNodes {
		if node.NodeType == "CreatedNode" && node.LedgerEntryType == "MPTokenIssuance" {
			newFields = node.NewFields()
		}
	}
	require.NotNil(t, newFields)
	require.EqualValues(t, immutable, newFields["ImmutableFlags"])
}
