package rpc

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/kvstore/memorydb"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

type txLedgerAvailabilityBackend struct {
	adapter.Backend
	restored *ledger.Ledger
}

func (b *txLedgerAvailabilityBackend) GetLedgerBySequence(seq uint32) (*ledger.Ledger, error) {
	if b.restored != nil && seq == b.restored.Sequence() {
		return b.restored, nil
	}
	return b.Backend.GetLedgerBySequence(seq)
}

func TestTxStoredLedgerAvailability(t *testing.T) {
	db, err := sqlite.NewRepositoryManager(t.Context(), t.TempDir(), sqlite.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	cfg := service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig(), RelationalDB: db}
	live, err := service.New(cfg)
	require.NoError(t, err)
	require.NoError(t, live.Start())
	t.Cleanup(live.Stop)
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	txn := payment.Pay(jtx.MasterAccount(), jtx.NewAccount("available-ledger"), 50_000_000).Sequence(1).Build()
	env.SignWith(txn, jtx.MasterAccount())
	fields, err := txn.Flatten()
	require.NoError(t, err)
	blob, err := binarycodec.EncodeBytes(fields)
	require.NoError(t, err)
	result, err := live.SubmitTransaction(txn, blob, false)
	require.NoError(t, err)
	require.Equal(t, ter.TesSUCCESS, result.Result)
	seq, err := live.AcceptLedger(t.Context())
	require.NoError(t, err)
	live.FlushPersists()
	closed := live.GetClosedLedger()
	hash := protocol.Hash256Hex(result.Hash)

	nodes, err := nodestore.NewKVDatabase(memorydb.New(), nodestore.DatabaseConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, nodes.Close()) })
	cfg.NodeStore = nodes
	history, err := service.New(cfg)
	require.NoError(t, err)
	backend := &txLedgerAvailabilityBackend{Backend: history}
	graph := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter.NewLedgerServiceAdapter(backend)})
	check := func(stage string, full, date bool) {
		t.Helper()
		for _, version := range []int{1, 2, 3} {
			for _, binary := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/v%d/binary=%t", stage, version, binary), func(t *testing.T) {
					ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: version, Services: graph}
					out, rpcErr := (&handlers.TxMethod{}).Handle(ctx, txRequest(hash, binary))
					require.Nil(t, rpcErr)
					fields := resultToMap(t, out)
					require.Equal(t, hash, fields["hash"])
					require.Equal(t, full, fields["validated"])
					metadata := "meta"
					if version > 1 && binary {
						metadata = "meta_blob"
					}
					for _, name := range []string{"ctid", metadata} {
						_, ok := fields[name]
						require.Equal(t, full, ok, name)
					}
					if version > 1 {
						for _, name := range []string{"ledger_hash", "ledger_index", "close_time_iso"} {
							_, ok := fields[name]
							require.Equal(t, full, ok, name)
						}
						if binary {
							return
						}
						fields = fields["tx_json"].(map[string]any)
					} else {
						require.EqualValues(t, seq, fields["inLedger"])
					}
					require.EqualValues(t, seq, fields["ledger_index"])
					if date {
						require.EqualValues(t, protocol.RippleSeconds(closed.CloseTime()), fields["date"])
					} else {
						require.NotContains(t, fields, "date")
					}
				})
			}
		}
	}
	check("SQL only", false, false)
	require.NoError(t, nodes.Store(t.Context(), &nodestore.Node{Type: nodestore.NodeLedger, Hash: nodestore.Hash256(closed.Hash()), Data: closed.SerializeHeader(), LedgerSeq: seq}))
	check("header only", false, true)
	backend.restored = closed
	check("restored", true, true)
}
