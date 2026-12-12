package nft_test

import (
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/nft"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

func preclaimNFToken(t *testing.T, env *jtx.TestEnv, transaction tx.Transaction, signer *jtx.Account) string {
	t.Helper()
	common := transaction.GetCommon()
	common.Fee = fmt.Sprintf("%d", env.BaseFee())
	sequence := env.Seq(signer)
	common.Sequence = &sequence
	env.SignWith(transaction, signer)
	hash, err := tx.ComputeTransactionHash(transaction)
	require.NoError(t, err)
	preclaimEngine := engine.NewEngine(env.Ledger(), tx.EngineConfig{
		BaseFee:                   env.BaseFee(),
		ReserveBase:               env.ReserveBase(),
		ReserveIncrement:          env.ReserveIncrement(),
		LedgerSequence:            env.LedgerSeq(),
		ParentCloseTime:           protocol.ToRippleTime(env.Ledger().ParentCloseTime()),
		Rules:                     env.Rules(),
		OpenLedger:                true,
		SkipSignatureVerification: true,
	})
	return preclaimEngine.Preclaim(transaction, hash).String()
}

func TestNFTokenOwnerPresentEmptyIsDefaultAccount(t *testing.T) {
	newURI := hex.EncodeToString([]byte("modified"))
	for _, test := range []struct {
		name     string
		present  bool
		wantCode string
		build    func(alice *jtx.Account, tokenID string) tx.Transaction
		modified bool
	}{
		{name: "burn present empty", present: true, wantCode: "tecNO_ENTRY",
			build: func(alice *jtx.Account, tokenID string) tx.Transaction {
				return nft.NFTokenBurn(alice, tokenID).Build()
			}},
		{name: "burn absent", wantCode: "tesSUCCESS", modified: true,
			build: func(alice *jtx.Account, tokenID string) tx.Transaction {
				return nft.NFTokenBurn(alice, tokenID).Build()
			}},
		{name: "modify present empty", present: true, wantCode: "tecNO_ENTRY",
			build: func(alice *jtx.Account, tokenID string) tx.Transaction {
				return nft.NFTokenModify(alice, tokenID).URIHex(newURI).Build()
			}},
		{name: "modify absent", wantCode: "tesSUCCESS", modified: true,
			build: func(alice *jtx.Account, tokenID string) tx.Transaction {
				return nft.NFTokenModify(alice, tokenID).URIHex(newURI).Build()
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := jtx.NewTestEnv(t)
			alice := jtx.NewAccount("alice")
			env.Fund(alice)
			env.Close()
			tokenID := nft.GetNextNFTokenID(env, alice, 0, nftoken.NFTokenFlagMutable, 0)
			jtx.RequireTxSuccess(t, env.Submit(nft.NFTokenMint(alice, 0).Mutable().Build()))
			env.Close()
			pageKey := keylet.NFTokenPageMax(alice.ID)
			pageBefore := readNFTokenPage(t, env, pageKey)
			require.NotNil(t, pageBefore)
			before := env.AccountInfo(alice)

			transaction := test.build(alice, tokenID)
			if test.present {
				transaction.GetCommon().SetPresentFields(map[string]bool{"Owner": true})
			}
			wantPreclaim := "tesSUCCESS"
			if test.present {
				wantPreclaim = test.wantCode
			}
			require.Equal(t, wantPreclaim, preclaimNFToken(t, env, transaction, alice))
			result := env.SubmitSignedBinary(transaction)

			after := env.AccountInfo(alice)
			require.Equal(t, before.Sequence+1, after.Sequence)
			require.Equal(t, before.Balance-10, after.Balance)
			pageAfter := readNFTokenPage(t, env, pageKey)
			if !test.modified {
				jtx.RequireTxClaimed(t, result, test.wantCode)
				require.Equal(t, pageBefore.NFTokens, pageAfter.NFTokens)
				require.Equal(t, before.BurnedNFTokens, after.BurnedNFTokens)
				require.Equal(t, before.OwnerCount, after.OwnerCount)
				return
			}
			jtx.RequireTxSuccess(t, result)
			require.NotEqual(t, pageBefore, pageAfter)
		})
	}
}
