package service

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx/sigcache"
	"github.com/stretchr/testify/require"
)

func TestConsensusAcceptanceMixedSignatureSet(t *testing.T) {
	sigcache.Reset()
	t.Cleanup(sigcache.Reset)
	svc, recipient := roleRuleService(t, true)
	master := jtx.MasterAccount()
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	var blobs [][]byte
	var hashes [][32]byte
	for seq := uint32(2); seq <= 13; seq++ {
		txn := payment.Pay(master, recipient, 1_000_000).Sequence(seq).Build()
		env.SignWith(txn, master)
		blob := roleRuleBlob(t, txn)
		ptx, err := openledger.ParsePendingTx(blob)
		require.NoError(t, err)
		hashes = append(hashes, ptx.Hash)
		blobs = append(blobs, blob)
	}
	svc.PrewarmSignaturesContext(t.Context(), blobs[:4])
	slices.Reverse(blobs)
	bad := payment.Pay(master, recipient, 1_000_000).Sequence(15).Build()
	env.SignWith(bad, master)
	bad.GetCommon().SetSequence(14)
	invalid := roleRuleBlob(t, bad)
	parsed, err := openledger.ParsePendingTx(invalid)
	require.NoError(t, err)
	blobs = slices.Insert(blobs, 3, bytes.Repeat([]byte{0xff}, 32), invalid)

	parent := svc.GetClosedLedger()
	_, err = svc.AcceptConsensusResult(t.Context(), parent, blobs, nil, parent.CloseTime().Add(10*time.Second), true)
	require.NoError(t, err)
	require.Equal(t, uint32(len(hashes)), svc.GetClosedLedger().TxCount())
	for i, hash := range hashes {
		result, err := svc.GetTransaction(hash)
		require.NoError(t, err)
		require.Equal(t, uint32(i), result.TxIndex)
	}
	require.False(t, sigcache.VerifiedWithRules(parsed.Hash, false))
	_, found, err := svc.GetClosedLedger().GetTransaction(parsed.Hash)
	require.NoError(t, err)
	require.False(t, found)
}

func TestPrepareAgreedTransactionsRoleRules(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprint(cleanup), func(t *testing.T) {
			sigcache.Reset()
			t.Cleanup(sigcache.Reset)
			svc, sponsor := roleRuleService(t, cleanup)
			rules := svc.GetClosedLedger().Rules()
			valid, validHash := sponsoredRoleRuleBlob(t, sponsor, rules)
			invalid, invalidHash := sponsoredRoleRuleBlob(t, sponsor, oppositeServiceRoleRules(rules))
			blobs := [][]byte{nil, valid, nil, invalid, nil, nil, valid, nil}
			sigcache.MarkVerifiedWithRules(invalidHash, cleanup)
			for _, replay := range []bool{true, false} {
				pending, err := prepareAgreedTransactions(t.Context(), blobs, rules, replay)
				require.NoError(t, err)
				require.Len(t, pending, 3)
				require.Equal(t, validHash, pending[0].Hash)
				require.Equal(t, invalidHash, pending[1].Hash)
				require.Equal(t, validHash, pending[2].Hash)
				require.NotSame(t, pending[0].Parsed, pending[2].Parsed)
				require.False(t, sigcache.VerifiedWithRules(invalidHash, !cleanup))
				require.Equal(t, !replay && runtime.GOMAXPROCS(0) > 1, sigcache.VerifiedWithRules(validHash, !cleanup))
			}
		})
	}
}

func TestParseTransactionSetStopsOnCancellation(t *testing.T) {
	blob, _ := startupPaymentBlob(t, "cancel-set", 1)
	blobs := slices.Repeat([][]byte{blob}, 64)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var visits atomic.Int32
	err := parseTransactionSet(ctx, blobs, func(_ int, _ openledger.PendingTx) {
		visits.Add(1)
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, visits.Load())
	require.Less(t, visits.Load(), int32(len(blobs)))
}

func TestParseTransactionSetWorkerFailure(t *testing.T) {
	blob, _ := startupPaymentBlob(t, "failed-set", 1)
	err := parseTransactionSet(t.Context(), [][]byte{blob, blob}, func(_ int, _ openledger.PendingTx) {
		panic("worker failure")
	})
	require.ErrorContains(t, err, "worker failure")
}
