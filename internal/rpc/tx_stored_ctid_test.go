package rpc

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/query"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

// Keep the same published ledger while changing only the transaction cache.
type storedCTIDBackend struct {
	adapter.Backend
	history *service.Service
}

func (b *storedCTIDBackend) GetTransaction(hash [32]byte) (*query.TransactionResult, error) {
	return b.history.GetTransaction(hash)
}

func TestTxStoredCTID(t *testing.T) {
	for _, network := range []uint32{0, 65534, 65535, 65536} {
		t.Run(fmt.Sprint(network), func(t *testing.T) {
			db, err := sqlite.NewRepositoryManager(t.Context(), t.TempDir(), sqlite.Settings{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			cfg := service.Config{Standalone: true, NetworkID: network, GenesisConfig: genesis.DefaultConfig(), RelationalDB: db}
			live, err := service.New(cfg)
			require.NoError(t, err)
			require.NoError(t, live.Start())
			t.Cleanup(live.Stop)
			env := jtx.NewTestEnv(t)
			env.SetVerifySignatures(true)
			txn := payment.Pay(jtx.MasterAccount(), jtx.NewAccount("stored-ctid"), 50_000_000).Sequence(1).Build()
			if network > 1024 {
				txn.GetCommon().NetworkID = &network
			}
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
			require.Eventually(t, func() bool {
				return live.GetServerInfo().ValidatedRangeMax == seq
			}, 5*time.Second, time.Millisecond)
			stored, err := live.GetTransaction(result.Hash)
			require.NoError(t, err)
			id, encodable := handlers.EncodeCTID(seq, stored.TxIndex, network)
			require.Equal(t, network <= 65535, encodable)
			backend := &storedCTIDBackend{Backend: live, history: live}
			graph := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter.NewLedgerServiceAdapter(backend)})
			check := func(phase string) {
				t.Helper()
				for _, version := range []int{1, 2, 3} {
					for _, binary := range []bool{false, true} {
						for _, key := range []string{"transaction", "ctid"} {
							if key == "ctid" && !encodable {
								continue
							}
							t.Run(fmt.Sprintf("%s/v%d/binary=%t/%s", phase, version, binary, key), func(t *testing.T) {
								ctx := &types.RpcContext{Context: t.Context(), Role: types.RoleAdmin, ApiVersion: version, Services: graph}
								value := protocol.Hash256Hex(result.Hash)
								if key == "ctid" {
									value = id
								}
								params, err := json.Marshal(map[string]any{key: value, "binary": binary})
								require.NoError(t, err)
								res, rpcErr := (&handlers.TxMethod{}).Handle(ctx, params)
								require.Nil(t, rpcErr)
								fields := resultToMap(t, res)
								require.Equal(t, true, fields["validated"])
								embedded := phase == "live" && encodable
								if network < 65535 || (version == 1 && embedded) {
									require.Equal(t, id, fields["ctid"])
								} else {
									require.NotContains(t, fields, "ctid")
								}
								if version > 1 && !binary {
									tx := fields["tx_json"].(map[string]any)
									if embedded {
										require.Equal(t, id, tx["ctid"])
									} else {
										require.NotContains(t, tx, "ctid")
									}
								}
							})
						}
					}
				}
			}
			check("live")
			backend.history, err = service.New(cfg)
			require.NoError(t, err)
			check("cold")
			check("repeat")
		})
	}
}
