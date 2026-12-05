package escrow_test

import (
	"strings"
	"testing"
	"time"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/escrow"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/stretchr/testify/require"
)

func TestSmartEscrowLifecycle(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.EnableFeature("SmartEscrow")
	alice, bob := jtx.NewAccount("alice"), jtx.NewAccount("bob")
	fund5000(env, alice, bob)
	env.Close()
	seq := env.Seq(alice)
	create := escrow.EscrowCreate(alice, bob, xrp(5)).CancelTime(env.Now().Add(time.Minute)).Fee(2605).Build()
	code, data := strings.Repeat("AB", 501), ""
	create.Bytecode, create.Data = &code, &data
	jtx.RequireTxSuccess(t, env.Submit(create))
	key := keylet.Escrow(alice.ID, seq)
	blob, err := env.LedgerEntry(key)
	require.NoError(t, err)
	var stored entry.Escrow
	require.NoError(t, stored.Decode(blob))
	require.Equal(t, code, stored.Bytecode)
	require.True(t, stored.HasData())
	jtx.RequireOwnerCount(t, env, alice, 2)

	finish := escrow.EscrowFinish(bob, alice, seq).Fee(11).Build()
	jtx.RequireTxFail(t, env.Submit(finish), "tefBYTECODE_NOT_INCLUDED")
	gas := uint32(1)
	finish.Gas = &gas
	jtx.RequireTxClaimed(t, env.Submit(finish), "tecFAILED_PROCESSING")
	require.True(t, env.LedgerEntryExists(key))
	jtx.RequireOwnerCount(t, env, alice, 2)
	env.CloseToParentCloseTime(*create.CancelAfter + 1)
	jtx.RequireTxSuccess(t, env.Submit(escrow.EscrowCancel(alice, alice, seq).Build()))
	require.False(t, env.LedgerEntryExists(key))
	jtx.RequireOwnerCount(t, env, alice, 0)
}
