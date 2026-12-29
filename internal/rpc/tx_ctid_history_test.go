package rpc

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
	"github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

func TestTxCompactIDRequiresHistory(t *testing.T) {
	db, err := sqlite.NewRepositoryManager(t.Context(), t.TempDir(), sqlite.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig(), RelationalDB: db})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	type receipt struct {
		seq        uint32
		hash, ctid string
	}
	submit := func(sequence uint32) receipt {
		t.Helper()
		txn := payment.Pay(jtx.MasterAccount(), jtx.NewAccount("ctid-history"), 50_000_000).Sequence(sequence).Build()
		env.SignWith(txn, jtx.MasterAccount())
		fields, err := txn.Flatten()
		require.NoError(t, err)
		blob, err := binarycodec.EncodeBytes(fields)
		require.NoError(t, err)
		result, err := svc.SubmitTransaction(txn, blob, false)
		require.NoError(t, err)
		require.Equal(t, ter.TesSUCCESS, result.Result)
		seq, err := svc.AcceptLedger(t.Context())
		require.NoError(t, err)
		stored, err := svc.GetTransaction(result.Hash)
		require.NoError(t, err)
		id, ok := handlers.EncodeCTID(seq, stored.TxIndex, 0)
		require.True(t, ok)
		return receipt{seq, protocol.Hash256Hex(result.Hash), id}
	}
	first, second := submit(1), submit(2)
	require.Eventually(t, func() bool {
		return svc.GetServerInfo().ValidatedRangeMax == second.seq
	}, 5*time.Second, time.Millisecond)
	graph := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter.NewLedgerServiceAdapter(svc)})
	check := func(row receipt, missing bool) {
		t.Helper()
		for _, version := range []int{1, 2, 3} {
			for _, binary := range []bool{false, true} {
				for _, ranged := range []bool{false, true} {
					for _, lookup := range []struct{ key, id string }{{"transaction", row.hash}, {"ctid", row.ctid}} {
						key, id := lookup.key, lookup.id
						t.Run(fmt.Sprintf("%s/v%d/binary=%t/range=%t/missing=%t", id, version, binary, ranged, missing), func(t *testing.T) {
							ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: version, Services: graph}
							params := map[string]any{key: id, "binary": binary}
							if ranged {
								params["min_ledger"], params["max_ledger"] = second.seq, second.seq
							}
							raw, err := json.Marshal(params)
							require.NoError(t, err)
							result, rpcErr := (&handlers.TxMethod{}).Handle(ctx, raw)
							if !missing {
								require.Nil(t, rpcErr)
								require.Equal(t, row.hash, result.(map[string]any)["hash"])
								return
							}
							require.NotNil(t, rpcErr)
							require.Nil(t, result)
							require.Equal(t, rpcerrors.RpcTXN_NOT_FOUND, rpcErr.Code)
							require.Equal(t, "Transaction not found.", rpcErr.Message)
							if ranged {
								require.Equal(t, key == "transaction", rpcErr.Extra["searched_all"])
							} else {
								require.NotContains(t, rpcErr.Extra, "searched_all")
							}
						})
					}
				}
			}
		}
	}
	check(first, false)
	require.NoError(t, db.Transaction().DeleteTransactionsByLedgerSeq(t.Context(), relationaldb.LedgerIndex(first.seq)))
	retained, err := svc.GetLedgerBySequence(first.seq)
	require.NoError(t, err)
	require.Positive(t, retained.TxCount())
	check(first, true)
	check(second, false)
}

func TestTxCompactIDAdjacentRange(t *testing.T) {
	reader := newCTIDTestReader(t, 3, true, true)
	meta := validStoredMetadata()
	meta["TransactionIndex"] = uint32(2)
	data, err := json.Marshal(handlers.StoredTransaction{TxJSON: validStoredPaymentTransaction(), Meta: meta})
	require.NoError(t, err)
	reader.transactions[0].data = data
	svc := newMockLedgerServiceTx()
	configureCTIDMockPublishedRange(svc.mockLedgerService, 1, 3)
	svc.getLedgerBySequenceFn = func(uint32) (types.LedgerReader, error) { return reader, nil }
	ctx := &types.RpcContext{Context: t.Context(), ApiVersion: 2, Services: types.NewTestServiceGraph(&types.ServiceContainer{Ledger: svc})}
	params := json.RawMessage(`{"ctid":"C000000300020000","min_ledger":3,"max_ledger":3}`)
	_, rpcErr := (&handlers.TxMethod{}).Handle(ctx, params)
	require.NotNil(t, rpcErr)
	require.Equal(t, rpcerrors.RpcTXN_NOT_FOUND, rpcErr.Code)
	require.Equal(t, true, rpcErr.Extra["searched_all"])
}
