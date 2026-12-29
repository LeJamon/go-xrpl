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
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

func TestTxPendingConsensusClose(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	txn := payment.Pay(jtx.MasterAccount(), jtx.NewAccount("closed-pending"), 50_000_000).Sequence(1).Build()
	env.SignWith(txn, jtx.MasterAccount())
	fields, err := txn.Flatten()
	require.NoError(t, err)
	blob, err := binarycodec.EncodeBytes(fields)
	require.NoError(t, err)
	hash, err := tx.ComputeTransactionHash(txn)
	require.NoError(t, err)
	for _, submitted := range []bool{false, true} {
		t.Run(fmt.Sprintf("submitted=%t", submitted), func(t *testing.T) {
			db, err := sqlite.NewRepositoryManager(t.Context(), t.TempDir(), sqlite.Settings{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig(), RelationalDB: db})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)
			graph := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter.NewLedgerServiceAdapter(svc)})
			parent := svc.GetClosedLedger()
			if submitted {
				result, err := svc.SubmitTransaction(txn, blob, false)
				require.NoError(t, err)
				require.Equal(t, ter.TesSUCCESS, result.Result)
			}
			id, ok := handlers.EncodeCTID(parent.Sequence()+1, 0, 0)
			require.True(t, ok)
			lookup := func(t *testing.T, version int, binary, compact, missing bool) map[string]any {
				t.Helper()
				ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: version, Services: graph}
				raw := txRequest(protocol.Hash256Hex(hash), binary)
				if compact {
					var err error
					raw, err = json.Marshal(map[string]any{"ctid": id, "binary": binary})
					require.NoError(t, err)
				}
				result, rpcErr := (&handlers.TxMethod{}).Handle(ctx, raw)
				if missing {
					require.NotNil(t, rpcErr)
					require.Equal(t, rpcerrors.RpcTXN_NOT_FOUND, rpcErr.Code)
					return nil
				}
				require.Nil(t, rpcErr)
				return resultToMap(t, result)
			}
			type format struct {
				version int
				binary  bool
				open    map[string]any
			}
			formats := make([]format, 0, 6)
			for _, version := range []int{1, 2, 3} {
				for _, binary := range []bool{false, true} {
					formats = append(formats, format{version, binary, lookup(t, version, binary, false, !submitted)})
				}
			}
			seq, err := svc.AcceptConsensusResult(t.Context(), parent, [][]byte{blob}, nil, parent.CloseTime().Add(10*time.Second), true)
			require.NoError(t, err)
			closed := svc.GetClosedLedger()
			require.False(t, closed.IsValidated())
			registered, _, err := db.Transaction().GetTransaction(t.Context(), hash, nil)
			require.NoError(t, err)
			require.Nil(t, registered)
			leaf, found, err := closed.GetTransaction(hash)
			require.NoError(t, err)
			require.True(t, found)
			raw, meta, err := tx.SplitTxWithMetaBlobStrict(leaf)
			require.NoError(t, err)
			require.Equal(t, blob, raw)
			for _, f := range formats {
				t.Run(fmt.Sprintf("pending/v%d/binary=%t", f.version, f.binary), func(t *testing.T) {
					lookup(t, f.version, f.binary, true, true)
					require.Equal(t, f.open, lookup(t, f.version, f.binary, false, !submitted))
				})
			}
			svc.SetValidatedLedger(seq, closed.Hash())
			require.Eventually(t, func() bool {
				return svc.GetServerInfo().ValidatedRangeMax == seq
			}, 5*time.Second, time.Millisecond)
			for _, f := range formats {
				got := lookup(t, f.version, f.binary, false, false)
				require.Equal(t, true, got["validated"])
				require.Equal(t, id, got["ctid"])
				require.EqualValues(t, seq, got["ledger_index"])
				compact := lookup(t, f.version, f.binary, true, false)
				require.Equal(t, got["hash"], compact["hash"])
				if f.binary {
					txKey, metaKey := "tx", "meta"
					if f.version > 1 {
						txKey, metaKey = "tx_blob", "meta_blob"
					}
					require.Equal(t, protocol.UpperHex(blob), got[txKey])
					require.Equal(t, protocol.UpperHex(meta), got[metaKey])
				} else {
					require.Equal(t, "tesSUCCESS", got["meta"].(map[string]any)["TransactionResult"])
				}
			}
		})
	}
}
