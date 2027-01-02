package delegate_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/delegate"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func setupPermissionMemberLedger(t *testing.T, cleanup, replace bool) (*jtx.TestEnv, *jtx.Account, *jtx.Account) {
	t.Helper()
	cfg := genesis.DefaultConfig()
	rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
	if !cleanup {
		rules.Disable(amendment.FeatureFixCleanup3_5_0)
	}
	cfg.Amendments = rules.Build().EnabledIDs()
	env := jtx.NewTestEnvWithConfig(t, cfg)
	env.SetVerifySignatures(true)
	env.EnableOpenLedgerReplay()
	env.SetOpenLedger(false)
	if !cleanup {
		env.DisableFeature("fixCleanup3_5_0")
	}
	env.Close()
	owner, auth := jtx.NewAccount("array-owner"), jtx.NewAccount("array-one")
	for _, acc := range []*jtx.Account{owner, auth, jtx.NewAccount("array-two")} {
		env.FundAmount(acc, 20_000_000_000)
	}
	env.Close()
	if replace {
		grant := delegate.NewDelegateSet(owner.Address)
		grant.Authorize = auth.Address
		grant.Permissions = []delegate.Permission{delegate.NewPermission("Payment")}
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(grant))
		env.Close()
	}
	return env, owner, auth
}

func TestDelegateSetPermissionMemberReplay(t *testing.T) {
	// Each pre-cleanup child and its transaction metadata were produced by rippled 3.5.0.
	var vectors map[string]struct{ Header, Metadata, Delegate string }
	data, err := os.ReadFile("testdata/legacy_permissions.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &vectors))
	for _, cleanup := range []bool{false, true} {
		for _, operation := range []string{"create", "replace"} {
			for _, position := range []string{"named", "first", "second"} {
				name := operation + "-" + position
				t.Run(fmt.Sprintf("cleanup=%t/%s", cleanup, name), func(t *testing.T) {
					env, owner, auth := setupPermissionMemberLedger(t, cleanup, operation == "replace")
					first, second := "Permission", "Permission"
					switch position {
					case "first":
						first = "TemplateEntry"
					case "second":
						second = "TemplateEntry"
					}
					fields := map[string]any{
						"TransactionType": "DelegateSet",
						"Account":         owner.Address, "Authorize": auth.Address,
						"Sequence": env.Seq(owner), "Fee": "10",
						"Permissions": []any{
							map[string]any{first: map[string]any{"PermissionValue": "Payment"}},
							map[string]any{second: map[string]any{"PermissionValue": "EscrowCreate"}},
						},
					}
					encoded, err := json.Marshal(fields)
					require.NoError(t, err)
					tr, err := tx.ParseJSON(encoded)
					require.NoError(t, err)
					env.SignWith(tr, owner)
					raw, err := tx.SerializeTransaction(tr)
					require.NoError(t, err)
					candidate, err := openledger.ParsePendingTx(raw)
					require.NoError(t, err)
					local := ter.TesSUCCESS
					if position != "named" {
						local = ter.TemMALFORMED
					}
					require.Equal(t, local, tx.PassesTransactionLocalChecks(candidate.Parsed))
					parent := env.LastClosedLedger()
					cfg := openledger.BuildConfig{
						CloseTime: parent.CloseTime().Add(10 * time.Second),
						Apply: openledger.ApplyConfig{
							BaseFee: env.BaseFee(), ReserveBase: env.ReserveBase(), ReserveIncrement: env.ReserveIncrement(), Rules: env.Rules(),
						},
					}
					eng := engine.NewEngineForLedger(env.Ledger(), tx.EngineConfig{BaseFee: env.BaseFee(), Rules: env.Rules()})
					preflight := eng.Preflight(candidate.Parsed)
					build, err := openledger.BuildClosedLedger(parent, []openledger.PendingTx{candidate}, cfg)
					require.NoError(t, err)
					child := build.Ledger
					if cleanup && position != "named" {
						require.Equal(t, ter.TemMALFORMED, preflight)
						empty, err := openledger.BuildClosedLedger(parent, nil, cfg)
						require.NoError(t, err)
						require.Equal(t, empty.Ledger.Header(), child.Header())
						require.Zero(t, child.TxCount())
						return
					}
					require.Equal(t, ter.TesSUCCESS, preflight)
					leaf, found, err := child.GetTransaction(candidate.Hash)
					require.NoError(t, err)
					require.True(t, found)
					blob, meta, err := tx.SplitTxWithMetaBlobStrict(leaf)
					require.NoError(t, err)
					require.Equal(t, raw, blob)
					key := keylet.Delegate(owner.ID, auth.ID)
					entry, err := child.Read(key)
					require.NoError(t, err)
					if !cleanup {
						want := vectors[name]
						require.Equal(t, want.Delegate, fmt.Sprintf("%X", entry))
						require.Equal(t, want.Metadata, fmt.Sprintf("%X", meta))
						require.Equal(t, want.Header, fmt.Sprintf("%X", header.AddRaw(child.Header(), true)))
					}
					grant, err := state.ParseDelegate(entry)
					require.NoError(t, err)
					require.Equal(t, []uint32{1, 2}, grant.Permissions)
					require.True(t, grant.HasDestinationNode)
					for _, account := range []*jtx.Account{owner, auth} {
						directory, err := child.Read(keylet.OwnerDir(account.ID))
						require.NoError(t, err)
						dir, err := state.ParseDirectoryNode(directory)
						require.NoError(t, err)
						require.Contains(t, dir.Indexes, key.Key)
					}
					account, err := child.Read(keylet.Account(owner.ID))
					require.NoError(t, err)
					root, err := state.ParseAccountRoot(account)
					require.NoError(t, err)
					require.Equal(t, env.Balance(owner)-env.BaseFee(), root.Balance)
					require.Equal(t, env.Seq(owner)+1, root.Sequence)
					require.Equal(t, uint32(1), root.OwnerCount)
					replay, err := inbound.NewStoredLedgerReplay(parent, child, nil)
					require.NoError(t, err)
					defer replay.ReleaseMemory()
					rebuilt, err := replay.Apply(tx.EngineConfig{
						BaseFee: env.BaseFee(), ReserveBase: env.ReserveBase(), ReserveIncrement: env.ReserveIncrement(),
					})
					require.NoError(t, err)
					require.Equal(t, child.Hash(), rebuilt.Hash())
				})
			}
		}
	}
}
