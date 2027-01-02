package vault_test

import (
	"fmt"
	"strings"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/permissioneddomain"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestVaultSetDomainPrecedence(t *testing.T) {
	const (
		exact      = "1.000001"
		offGrid    = "1.0000001"
		tooPrecise = "1.0000000000000001"
		overRange  = "1e96"
	)
	zero, missing := fmt.Sprintf("%064X", 0), fmt.Sprintf("%064X", 1)
	for _, tc := range []struct {
		name            string
		private         bool
		domain, maximum string
		createDomain    bool
		want            ter.Result
		disable         string
		nonOwner        bool
		txRoot          string
	}{
		{name: "public exact", maximum: exact, want: ter.TesSUCCESS},
		{name: "public clear only", domain: zero, want: ter.TecNO_PERMISSION},
		{name: "public off grid", maximum: offGrid, want: ter.TecPRECISION_LOSS},
		{name: "public clear exact", domain: zero, maximum: exact, want: ter.TecNO_PERMISSION},
		{name: "public clear off grid", domain: zero, maximum: offGrid, want: ter.TecNO_PERMISSION,
			txRoot: "315C7F2C531882A9F2F3CF8DEC12FEEA96FFEB64318C01B10D3E585CBA07556D"},
		{name: "public missing exact", domain: missing, maximum: exact, want: ter.TecNO_PERMISSION},
		{name: "public missing off grid", domain: missing, maximum: offGrid, want: ter.TecNO_PERMISSION,
			txRoot: "E39F0A2A418566E318D6D3FD610166C782558185DBA76D8D735CE67291E2F39E"},
		{name: "private exact", private: true, maximum: exact, want: ter.TesSUCCESS},
		{name: "private missing only", private: true, domain: missing, want: ter.TecOBJECT_NOT_FOUND},
		{name: "private listed exact", private: true, createDomain: true, maximum: exact, want: ter.TesSUCCESS},
		{name: "private listed off grid", private: true, createDomain: true, maximum: offGrid, want: ter.TecPRECISION_LOSS},
		{name: "private off grid", private: true, maximum: offGrid, want: ter.TecPRECISION_LOSS},
		{name: "private clear exact", private: true, domain: zero, maximum: exact, want: ter.TesSUCCESS},
		{name: "private clear off grid", private: true, domain: zero, maximum: offGrid, want: ter.TecPRECISION_LOSS},
		{name: "private missing exact", private: true, domain: missing, maximum: exact, want: ter.TecOBJECT_NOT_FOUND},
		{name: "private missing off grid", private: true, domain: missing, maximum: offGrid, want: ter.TecOBJECT_NOT_FOUND,
			txRoot: "583A6382C4522C330536D51AC7EFE8E7F00F868F32373C28A6FCE751C2ACC4FB"},
		{name: "owner before range", private: true, domain: missing, maximum: overRange, nonOwner: true, want: ter.TecNO_PERMISSION},
		{name: "range before domain", private: true, domain: missing, maximum: overRange, want: ter.TecPRECISION_LOSS},
		{name: "no range gate", private: true, domain: missing, maximum: overRange, disable: "fixCleanup3_5_0", want: ter.TecOBJECT_NOT_FOUND},
		{name: "no cleanup", domain: missing, maximum: offGrid, disable: "fixCleanup3_5_0", want: ter.TecNO_PERMISSION},
		{name: "cash basis with grid check", domain: missing, maximum: tooPrecise, disable: "fixCleanup3_4_0", want: ter.TecNO_PERMISSION},
		{name: "legacy with grid check", domain: missing, maximum: tooPrecise, disable: "LendingProtocolV1_1", want: ter.TecNO_PERMISSION},
		{name: "legacy precision only", maximum: tooPrecise, disable: "LendingProtocolV1_1", want: ter.TecPRECISION_LOSS},
		{name: "supported off grid", maximum: offGrid, disable: "LendingProtocolV1_2", want: ter.TesSUCCESS},
		{name: "supported public", domain: zero, maximum: offGrid, disable: "LendingProtocolV1_2", want: ter.TecNO_PERMISSION},
		{name: "supported private", private: true, domain: missing, maximum: offGrid, disable: "LendingProtocolV1_2", want: ter.TecOBJECT_NOT_FOUND},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			if tc.disable != "LendingProtocolV1_2" {
				env.EnableFeature("LendingProtocolV1_2")
			}
			if tc.disable != "" {
				env.DisableFeature(tc.disable)
			}
			env.SetVerifySignatures(true)
			owner, bank := jtx.NewAccount("owner"), jtx.NewAccount("bank")
			env.FundAmount(owner, 10_000_000_000)
			env.FundAmount(bank, 10_000_000_000)
			env.CloseToParentCloseTime(835360800)
			env.EnableOpenLedgerReplay()

			key := keylet.Vault(owner.ID, env.Seq(owner))
			create := vault.NewVaultCreate(owner.Address, tx.Asset{Currency: "USD", Issuer: bank.Address})
			create.Fee = createFee
			create.Scale = new(uint8(6))
			if tc.private {
				create.SetFlags(vault.VaultFlagPrivate)
			}
			jtx.RequireTxSuccess(t, env.SubmitSignedBinary(create))
			env.Close()

			signer := owner
			if tc.nonOwner {
				signer = bank
			}
			set := vault.NewVaultSet(signer.Address, vaultIDFromKey(key))
			if tc.maximum != "" {
				set.AssetsMaximum = &tc.maximum
			}
			set.DomainID = tc.domain
			if tc.createDomain {
				set.DomainID = keyIndex(keylet.PermissionedDomain(bank.ID, env.Seq(bank)))
				domain := permissioneddomain.DomainSet(bank).Credential(owner, "41").Build()
				jtx.RequireTxSuccess(t, env.SubmitSignedBinary(domain))
				env.Close()
			}
			info, err := vault.ReadVaultInfo(env.Ledger(), key)
			require.NoError(t, err)
			require.NotNil(t, info)
			shares := keylet.MPTIssuance(info.ShareMPTID)
			beforeVault, beforeShares := mustLedgerEntry(t, env, key), mustLedgerEntry(t, env, shares)
			balance, seq, owners := env.Balance(signer), env.Seq(signer), env.OwnerCount(signer)
			result := env.SubmitSignedBinary(set)
			require.Equal(t, tc.want.String(), result.Code)
			require.True(t, result.Applied)
			require.Equal(t, tc.want == ter.TesSUCCESS, result.ApplyInvoked)
			require.Equal(t, uint64(10), result.Fee)
			requireAccountMetadata(t, result, balance, seq, owners, env, signer)

			env.Close()
			id, err := tx.ComputeTransactionHash(set)
			require.NoError(t, err)
			ledger := env.LastClosedLedger()
			stored, found, err := ledger.GetTransaction(id)
			require.NoError(t, err)
			require.True(t, found)
			_, meta, err := tx.SplitTxWithMetaBlobStrict(stored)
			require.NoError(t, err)
			require.NotEmpty(t, meta)
			require.Equal(t, byte(tc.want), meta[len(meta)-1])
			if tc.want == ter.TesSUCCESS {
				requireAssetsMaximum(t, env, key, tc.maximum)
				if tc.createDomain {
					domainID := vaultShareIssuance(t, env, info.ShareMPTID).DomainID
					require.NotNil(t, domainID)
					require.Equal(t, set.DomainID, strings.ToUpper(*domainID))
				}
				return
			}
			require.Len(t, meta, 151)
			require.Len(t, result.Metadata.AffectedNodes, 1)
			require.Equal(t, beforeVault, mustLedgerEntry(t, env, key))
			require.Equal(t, beforeShares, mustLedgerEntry(t, env, shares))
			if tc.txRoot != "" {
				require.Equal(t, tc.txRoot, fmt.Sprintf("%X", ledger.Header().TxHash))
			}
		})
	}
}
