package handlers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	sqlitedb "github.com/LeJamon/go-xrpl/storage/relationaldb/sqlite"
	"github.com/stretchr/testify/require"
)

func TestLedgerCurrentOpenAcceptedPaymentQueries(t *testing.T) {
	for _, ingress := range []string{"rpc", "open-ledger"} {
		t.Run(ingress, func(t *testing.T) {
			svc, err := service.New(service.Config{
				Standalone:    true,
				GenesisConfig: genesis.DefaultConfig(),
			})
			require.NoError(t, err)
			require.NoError(t, svc.Start())
			t.Cleanup(svc.Stop)

			env := jtx.NewTestEnv(t)
			env.SetVerifySignatures(true)
			sender := jtx.MasterAccount()
			receiver := jtx.NewAccount("current-ledger-rpc")
			txn := payment.Pay(sender, receiver, 100_000_000).Fee(10).Sequence(1).Build()
			env.SignWith(txn, sender)
			txJSON, err := txn.Flatten()
			require.NoError(t, err)
			hexBlob, err := binarycodec.Encode(txJSON)
			require.NoError(t, err)
			blob, err := hex.DecodeString(hexBlob)
			require.NoError(t, err)
			hash, err := tx.ComputeTransactionHash(txn)
			require.NoError(t, err)
			hashString := strings.ToUpper(hex.EncodeToString(hash[:]))

			if ingress == "rpc" {
				parsed, parseErr := tx.ParseFromBinary(blob)
				require.NoError(t, parseErr)
				result, submitErr := svc.SubmitTransaction(parsed, blob, false)
				require.NoError(t, submitErr)
				require.Equal(t, ter.TesSUCCESS, result.Result)
				require.True(t, result.Applied)
			} else {
				result, submitErr := svc.SubmitOpenLedgerTxDetailed(blob, true)
				require.NoError(t, submitErr)
				require.Equal(t, openledger.ResultSuccess, result.Class)
				require.True(t, result.Applied)
			}
			present, err := svc.OpenLedgerHasTx(hash)
			require.NoError(t, err)
			require.True(t, present)

			adapter := rpcadapter.NewLedgerServiceAdapter(svc)
			ctx := &types.RpcContext{
				Context:    t.Context(),
				Role:       types.RoleGuest,
				ApiVersion: types.ApiVersion1,
				Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter}),
			}
			currentSequence := svc.GetCurrentLedgerIndex()
			closedSequence := svc.GetClosedLedgerIndex()
			for _, selector := range []string{"current", strconv.FormatUint(uint64(currentSequence), 10)} {
				for _, expand := range []bool{false, true} {
					params, marshalErr := json.Marshal(map[string]any{
						"ledger_index": selector,
						"transactions": true,
						"expand":       expand,
					})
					require.NoError(t, marshalErr)
					response, rpcErr := (&LedgerMethod{}).Handle(ctx, params)
					require.Nil(t, rpcErr)
					transactions := ledgerTransactions(t, response)
					require.Len(t, transactions, 1, "selector=%s expand=%t", selector, expand)
					if !expand {
						require.Equal(t, hashString, transactions[0])
						continue
					}
					entry := transactions[0].(map[string]any)
					require.Equal(t, hashString, entry["hash"])
					require.Equal(t, "Payment", entry["TransactionType"])
					require.Equal(t, sender.Address, entry["Account"])
					require.NotContains(t, entry, "metaData")
					require.NotContains(t, entry, "meta")
					require.NotContains(t, entry, "meta_blob")
				}
			}

			for _, params := range []string{
				`{"account":"` + sender.Address + `"}`,
				`{"account":"` + sender.Address + `","ledger_index":"current"}`,
			} {
				response, rpcErr := (&AccountInfoMethod{}).Handle(ctx, json.RawMessage(params))
				require.Nil(t, rpcErr)
				responseMap := response.(map[string]any)
				accountData := responseMap["account_data"].(map[string]any)
				require.EqualValues(t, 2, accountData["Sequence"], "params=%s", params)
				require.EqualValues(t, currentSequence, responseMap["ledger_current_index"], "params=%s", params)
			}

			for _, selector := range []string{"closed", strconv.FormatUint(uint64(closedSequence), 10)} {
				params, marshalErr := json.Marshal(map[string]any{
					"ledger_index": selector,
					"transactions": true,
					"expand":       true,
				})
				require.NoError(t, marshalErr)
				response, rpcErr := (&LedgerMethod{}).Handle(ctx, params)
				require.Nil(t, rpcErr)
				require.Empty(t, ledgerTransactions(t, response), "selector=%s", selector)
			}

			_, err = svc.AcceptLedger(t.Context())
			require.NoError(t, err)
			newClosedSequence := svc.GetClosedLedgerIndex()
			require.Equal(t, currentSequence, newClosedSequence)
			params, marshalErr := json.Marshal(map[string]any{
				"ledger_index": "closed",
				"transactions": true,
				"expand":       true,
			})
			require.NoError(t, marshalErr)
			response, rpcErr := (&LedgerMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr)
			transactions := ledgerTransactions(t, response)
			require.Len(t, transactions, 1)
			closedEntry := transactions[0].(map[string]any)
			require.Equal(t, hashString, closedEntry["hash"])
			require.Contains(t, closedEntry, "metaData")
		})
	}
}

func TestRawOpenTransactionQueriesThroughRPC(t *testing.T) {
	rm, err := sqlitedb.NewRepositoryManager(t.Context(), t.TempDir(), sqlitedb.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rm.Close() })
	svc, err := service.New(service.Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
		RelationalDB:  rm,
	})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	sender := jtx.MasterAccount()
	txn := payment.Pay(sender, jtx.NewAccount("raw-open-rpc"), 1_000_000).Fee(10).Sequence(1).Build()
	env.SignWith(txn, sender)
	txJSON, err := txn.Flatten()
	require.NoError(t, err)
	hexBlob, err := binarycodec.Encode(txJSON)
	require.NoError(t, err)
	raw, err := hex.DecodeString(hexBlob)
	require.NoError(t, err)
	hash, err := tx.ComputeTransactionHash(txn)
	require.NoError(t, err)
	hashString := strings.ToUpper(hex.EncodeToString(hash[:]))
	require.NoError(t, svc.GetOpenLedger().AddTransaction(hash, raw))

	adapter := rpcadapter.NewLedgerServiceAdapter(svc)
	for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2} {
		ctx := &types.RpcContext{
			Context:    t.Context(),
			Role:       types.RoleGuest,
			ApiVersion: apiVersion,
			Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter}),
		}
		for _, binary := range []bool{false, true} {
			params, marshalErr := json.Marshal(map[string]any{
				"transaction": hashString,
				"binary":      binary,
			})
			require.NoError(t, marshalErr)
			response, rpcErr := (&TxMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr, "api=%d binary=%t", apiVersion, binary)
			responseMap := response.(map[string]any)
			require.Equal(t, hashString, responseMap["hash"])
			require.Equal(t, false, responseMap["validated"])
			if binary {
				binaryKey := "tx"
				if apiVersion > 1 {
					binaryKey = "tx_blob"
				}
				require.Equal(t, strings.ToUpper(hexBlob), responseMap[binaryKey])
				require.NotContains(t, responseMap, "meta")
				require.NotContains(t, responseMap, "meta_blob")
				continue
			}
			if apiVersion == types.ApiVersion1 {
				require.Equal(t, "Payment", responseMap["TransactionType"])
			} else {
				txResponse, ok := responseMap["tx_json"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, "Payment", txResponse["TransactionType"])
			}
			require.NotContains(t, responseMap, "meta")
		}

		for _, binary := range []bool{false, true} {
			params, marshalErr := json.Marshal(map[string]any{
				"ledger_index": "current",
				"transactions": true,
				"expand":       true,
				"binary":       binary,
			})
			require.NoError(t, marshalErr)
			response, rpcErr := (&LedgerMethod{}).Handle(ctx, params)
			require.Nil(t, rpcErr, "api=%d binary=%t", apiVersion, binary)
			transactions := ledgerTransactions(t, response)
			require.Len(t, transactions, 1)
			entry := transactions[0].(map[string]any)
			if binary {
				require.Equal(t, strings.ToUpper(hexBlob), entry["tx_blob"])
				require.NotContains(t, entry, "meta_blob")
				continue
			}
			require.Equal(t, hashString, entry["hash"])
			if apiVersion == types.ApiVersion1 {
				require.Equal(t, "Payment", entry["TransactionType"])
			} else {
				txResponse, ok := entry["tx_json"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, "Payment", txResponse["TransactionType"])
			}
			require.NotContains(t, entry, "meta")
		}
	}
}

func ledgerTransactions(t *testing.T, response any) []any {
	t.Helper()
	responseMap, ok := response.(map[string]any)
	require.True(t, ok)
	ledgerJSON, ok := responseMap["ledger"].(map[string]any)
	require.True(t, ok)
	transactions, ok := ledgerJSON["transactions"].([]any)
	require.True(t, ok)
	return transactions
}

func storeLedgerForTest(t *testing.T, svc *service.Service, l *ledger.Ledger) {
	t.Helper()
	stateMap, err := l.StateMapSnapshot()
	require.NoError(t, err)
	txMap, err := l.TxMapSnapshot()
	require.NoError(t, err)
	h := l.Header()
	require.NoError(t, svc.StoreLedgerWithState(t.Context(), &h, stateMap, txMap))
}

func newServiceBehindValidatedLedger(t *testing.T) (*service.Service, []*ledger.Ledger) {
	t.Helper()
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)

	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	sender := jtx.MasterAccount()
	txn := payment.Pay(sender, jtx.NewAccount("behind-validated-rpc"), 100_000_000).Fee(10).Sequence(1).Build()
	env.SignWith(txn, sender)
	txJSON, err := txn.Flatten()
	require.NoError(t, err)
	hexBlob, err := binarycodec.Encode(txJSON)
	require.NoError(t, err)
	blob, err := hex.DecodeString(hexBlob)
	require.NoError(t, err)

	parent := svc.GetClosedLedger()
	_, err = svc.AcceptConsensusResult(t.Context(), parent, [][]byte{blob}, nil, parent.CloseTime().Add(10*time.Second), true)
	require.NoError(t, err)
	closed := svc.GetClosedLedger()
	tip := parent
	chain := make([]*ledger.Ledger, 0, 3)
	for range 3 {
		tip, err = ledger.NewOpen(tip, tip.CloseTime().Add(20*time.Second))
		require.NoError(t, err)
		require.NoError(t, tip.Close(tip.CloseTime(), 0))
		chain = append(chain, tip)
	}
	storeLedgerForTest(t, svc, tip)
	svc.PromoteStoredValidatedLedgerAt(tip.Sequence(), tip.Hash(), tip.CloseTime())
	require.Equal(t, tip.Hash(), svc.GetValidatedLedger().Hash())
	require.Equal(t, closed.Hash(), svc.GetClosedLedger().Hash())
	return svc, chain
}

func TestClosedLedgerQueriesBehindValidatedLedger(t *testing.T) {
	svc, _ := newServiceBehindValidatedLedger(t)
	closed := svc.GetClosedLedger()
	closedHash := closed.Hash()
	want := strings.ToUpper(hex.EncodeToString(closedHash[:]))
	for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2} {
		ctx := &types.RpcContext{
			Context:    t.Context(),
			Role:       types.RoleGuest,
			ApiVersion: apiVersion,
			Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: rpcadapter.NewLedgerServiceAdapter(svc)}),
		}
		response, rpcErr := (&LedgerClosedMethod{}).Handle(ctx, nil)
		require.Nil(t, rpcErr)
		require.Equal(t, want, response.(map[string]any)["ledger_hash"])
		require.Equal(t, closed.Sequence(), response.(map[string]any)["ledger_index"])
		response, rpcErr = (&LedgerMethod{}).Handle(ctx, json.RawMessage(`{"ledger_index":"closed"}`))
		require.Nil(t, rpcErr)
		require.Equal(t, want, response.(map[string]any)["ledger_hash"])
		response, rpcErr = (&LedgerMethod{}).Handle(ctx, nil)
		require.Nil(t, rpcErr)
		summary := response.(map[string]any)["closed"].(map[string]any)["ledger"].(map[string]any)
		require.Equal(t, want, summary["ledger_hash"])
		view, meta, rpcErr := resolvePathFindLedger(ctx, types.LedgerSpecifier{LedgerIndex: "closed"}, true)
		require.Nil(t, rpcErr)
		require.NotNil(t, view)
		require.Equal(t, closedHash, meta.hash)

		response, rpcErr = (&LedgerMethod{}).Handle(ctx, json.RawMessage(`{"ledger_index":`+strconv.FormatUint(uint64(closed.Sequence()), 10)+`}`))
		require.Nil(t, response)
		require.NotNil(t, rpcErr)
		require.Equal(t, "lgrNotFound", rpcErr.ErrorString)
	}
}

type switchingAccountService struct {
	*rpcadapter.LedgerServiceAdapter
	beforeRead func()
}

func (s *switchingAccountService) GetAccountInfo(ctx context.Context, account, selector string) (*types.AccountInfo, error) {
	if s.beforeRead != nil {
		s.beforeRead()
		s.beforeRead = nil
	}
	return s.LedgerServiceAdapter.GetAccountInfo(ctx, account, selector)
}

func TestAccountInfoKeepsSelectedViewAcrossTipSwitch(t *testing.T) {
	svc, chain := newServiceBehindValidatedLedger(t)
	before := svc.GetCurrentLedgerIndex()
	adapter := &switchingAccountService{
		LedgerServiceAdapter: rpcadapter.NewLedgerServiceAdapter(svc),
		beforeRead: func() {
			require.NoError(t, svc.SwitchToPreferredLedger(chain[2]))
		},
	}
	ctx := &types.RpcContext{
		Context:    t.Context(),
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: adapter}),
	}
	params := json.RawMessage(`{"account":"` + jtx.MasterAccount().Address + `","ledger_index":"current","signer_lists":true}`)
	check := func(index, sequence uint32) {
		t.Helper()
		result, rpcErr := (&AccountInfoMethod{}).Handle(ctx, params)
		require.Nil(t, rpcErr)
		response := result.(map[string]any)
		require.Equal(t, index, response["ledger_current_index"])
		require.Equal(t, sequence, response["account_data"].(map[string]any)["Sequence"])
	}
	check(before, 2)
	after := svc.GetCurrentLedgerIndex()
	require.NotEqual(t, before, after)
	check(after, 1)
}

func TestLedgerSelectorQueriesBehindValidatedLedger(t *testing.T) {
	svc, chain := newServiceBehindValidatedLedger(t)
	canonical := chain[1]
	openSequence := svc.GetCurrentLedgerIndex()
	require.Equal(t, canonical.Sequence(), openSequence)
	numeric := strconv.FormatUint(uint64(openSequence), 10)
	canonicalHash, tipHash := FormatLedgerHash(canonical.Hash()), FormatLedgerHash(chain[2].Hash())
	ctx := &types.RpcContext{
		Context:    t.Context(),
		Role:       types.RoleGuest,
		ApiVersion: types.ApiVersion2,
		Services:   types.NewTestServiceGraph(&types.ServiceContainer{Ledger: rpcadapter.NewLedgerServiceAdapter(svc)}),
	}
	account := `"account":"` + jtx.MasterAccount().Address + `",`
	requests := []struct {
		method types.MethodHandler
		params string
	}{
		{&AccountInfoMethod{}, account},
		{&LedgerEntryMethod{}, account},
		{&LedgerMethod{}, ""},
		{&AccountChannelsMethod{}, account},
		{&AccountCurrenciesMethod{}, account},
		{&AccountLinesMethod{}, account},
		{&AccountNftsMethod{}, account},
		{&AccountObjectsMethod{}, account},
		{&AccountOffersMethod{}, account},
		{&NoRippleCheckMethod{}, account + `"role":"user",`},
		{&BookOffersMethod{}, `"taker_pays":{"currency":"XRP"},"taker_gets":{"currency":"USD","issuer":"` + jtx.MasterAccount().Address + `"},`},
	}
	requireLedger := func(selector, wantHash string, wantAccountSequence uint32) {
		t.Helper()
		for _, request := range requests {
			result, rpcErr := request.method.Handle(ctx, json.RawMessage("{"+request.params+selector+"}"))
			require.Nil(t, rpcErr, "%T %s", request.method, selector)
			response := result.(map[string]any)
			if wantHash == "" {
				require.Equal(t, openSequence, response["ledger_current_index"], "%T %s", request.method, selector)
				require.NotContains(t, response, "ledger_hash")
			} else {
				require.Equal(t, wantHash, response["ledger_hash"], "%T %s", request.method, selector)
			}
			require.Equal(t, wantHash == canonicalHash || wantHash == tipHash, response["validated"], "%T %s", request.method, selector)
			switch request.method.(type) {
			case *AccountInfoMethod:
				require.Equal(t, wantAccountSequence, response["account_data"].(map[string]any)["Sequence"], selector)
			case *LedgerEntryMethod:
				require.EqualValues(t, wantAccountSequence, response["node"].(map[string]any)["Sequence"], selector)
			}
		}
	}
	requireLedger(`"ledger_index":`+numeric, "", 2)
	openView, openMeta, rpcErr := resolvePathFindLedger(ctx, types.LedgerSpecifier{LedgerIndex: types.LedgerIndex(numeric)}, true)
	require.Nil(t, rpcErr)
	require.True(t, openMeta.current)
	require.Equal(t, openSequence, openMeta.seq)
	require.NotSame(t, svc.GetOpenLedger(), openView)
	require.True(t, openView.(*ledger.Ledger).IsImmutable())

	storeLedgerForTest(t, svc, canonical)
	_, storedMeta, rpcErr := resolvePathFindLedger(ctx, types.LedgerSpecifier{LedgerIndex: types.LedgerIndex(numeric)}, true)
	require.Nil(t, rpcErr)
	require.False(t, storedMeta.current)
	require.True(t, storedMeta.validated)
	require.Equal(t, canonical.Hash(), storedMeta.hash)
	requireLedger(`"ledger_index":`+numeric, canonicalHash, 1)
	requireLedger(`"ledger_hash":"`+canonicalHash+`"`, canonicalHash, 1)
	requireLedger(`"ledger_index":"current"`, "", 2)
	requireLedger(`"ledger_index":"validated"`, tipHash, 1)
	requireLedger(`"ledger_index":"closed"`, FormatLedgerHash(svc.GetClosedLedger().Hash()), 2)

	response, rpcErr := (&LedgerMethod{}).Handle(ctx, nil)
	require.Nil(t, rpcErr)
	summary := response.(map[string]any)["open"].(map[string]any)["ledger"].(map[string]any)
	require.Equal(t, false, summary["closed"])
	_, meta, rpcErr := resolvePathFindLedger(ctx, types.LedgerSpecifier{LedgerIndex: "current"}, true)
	require.Nil(t, rpcErr)
	require.True(t, meta.current)
	current, _, rpcErr := lookupLedger(ctx, types.LedgerSpecifier{LedgerIndex: "current"})
	require.Nil(t, rpcErr)
	view, err := resolvedLedgerStateView(ctx, current)
	require.NoError(t, err)
	require.True(t, view.(*ledger.Ledger).IsOpen())
}
