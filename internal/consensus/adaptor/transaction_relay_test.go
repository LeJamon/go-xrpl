package adaptor

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	consensuscommon "github.com/LeJamon/go-xrpl/internal/consensus/common"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/txq"
	"github.com/stretchr/testify/require"
)

func TestDisputedTransactionSharesRelayInterval(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	overlay := &transactionRelayRecorder{}
	f.router.overlay = overlay
	now := time.Now()
	f.router.txSeen.now = func() time.Time { return now }
	blob, id := signedPaymentFrame(t, jtx.NewTestEnv(t), 1)
	require.True(t, f.router.RelaySubmittedTransaction(id, blob, false))
	f.router.txSeen.claim(id, 4)
	f.adaptor.ShareDisputedTransaction(id, blob)
	require.Len(t, overlay.relays, 1)

	now = now.Add(transactionRelayInterval)
	f.adaptor.ShareDisputedTransaction(id, blob)
	f.router.RelayRecoveredTransaction(id, blob)
	require.Len(t, overlay.relays, 2)
	require.Empty(t, overlay.relays[1].toSkip)
	_, decoded := decodeFrame(t, overlay.relays[1].frame)
	relayed := decoded.(*message.Transaction)
	require.Equal(t, blob, relayed.RawTransaction)
	require.Equal(t, message.TxStatusNew, relayed.Status)
	require.NotZero(t, relayed.ReceiveTimestamp)
	require.False(t, relayed.DeferredSet)
}

func TestDisputedTransactionDropsUnrelayableBlobs(t *testing.T) {
	seq := uint32(256)
	pseudoTx := func(txType tx.Type, build func(tx.BaseTx) tx.Transaction) []byte {
		t.Helper()
		blob, err := consensuscommon.BuildPseudoTx(txType, build)
		require.NoError(t, err)
		_, err = tx.ParseFromBinary(blob)
		require.NoError(t, err)
		return blob
	}
	paymentBlob, _ := signedPaymentFrame(t, jtx.NewTestEnv(t), 1)

	for _, tc := range []struct {
		name string
		blob []byte
	}{
		{"fee", pseudoTx(tx.TypeFee, func(base tx.BaseTx) tx.Transaction {
			return &pseudo.SetFee{BaseTx: base, LedgerSequence: &seq}
		})},
		{"amendment", pseudoTx(tx.TypeAmendment, func(base tx.BaseTx) tx.Transaction {
			return &pseudo.EnableAmendment{BaseTx: base, Amendment: strings.Repeat("AB", 32), LedgerSequence: &seq}
		})},
		{"negative UNL", pseudoTx(tx.TypeUNLModify, func(base tx.BaseTx) tx.Transaction {
			disabling := uint8(1)
			return &pseudo.UNLModify{
				BaseTx: base, UNLModifyDisabling: &disabling, LedgerSequence: &seq,
				UNLModifyValidator: "ED" + strings.Repeat("CD", 32),
			}
		})},
		{"too short", []byte{0xde, 0xad, 0xbe, 0xef}},
		{"truncated", paymentBlob[:len(paymentBlob)-1]},
		{"unreadable", bytes.Repeat([]byte{0xff}, 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withEngine(&mockEngine{}))
			overlay := &transactionRelayRecorder{}
			f.router.overlay = overlay
			f.adaptor.ShareDisputedTransaction([32]byte{1}, tc.blob)
			require.Empty(t, overlay.relays)
		})
	}
}

func TestHeldTransactionRelayAfterSequenceGapCloses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sequence uint32
		queued   bool
	}{
		{name: "applied", sequence: 2},
		{name: "queued", sequence: 3, queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withEngine(&mockEngine{}), withServiceConfig(func(cfg *service.Config) {
				queue := txq.StandaloneConfig()
				queue.MinimumTxnInLedgerStandalone = 1
				queue.TargetTxnInLedger = 1
				cfg.TxQ = &queue
			}))
			overlay := &transactionRelayRecorder{}
			f.router.overlay = overlay
			f.svc.SetTransactionRouter(f.router)
			env := jtx.NewTestEnv(t)
			env.SetVerifySignatures(true)
			next, id := signedPaymentFrame(t, env, tc.sequence)
			f.router.txSeen.claim(id, 4)
			result, err := f.svc.SubmitOpenLedgerTxDetailed(next, false)
			require.NoError(t, err)
			require.Equal(t, ter.TerPRE_SEQ, result.Result)
			for seq := uint32(1); seq < tc.sequence; seq++ {
				require.Empty(t, overlay.relays)
				blob, _ := signedPaymentFrame(t, env, seq)
				result, err = f.svc.SubmitOpenLedgerTxDetailed(blob, false)
				require.NoError(t, err)
				require.True(t, result.Applied)
			}
			got, included, deferred, ok := f.svc.TransactionForRelay(id)
			require.True(t, ok)
			require.Equal(t, next, got)
			require.Equal(t, !tc.queued, included)
			require.Equal(t, tc.queued, deferred)
			require.Len(t, overlay.relays, 1)
			require.Contains(t, overlay.relays[0].toSkip, peermanagement.PeerID(4))
			_, decoded := decodeFrame(t, overlay.relays[0].frame)
			relayed := decoded.(*message.Transaction)
			require.Equal(t, next, relayed.RawTransaction)
			require.Equal(t, message.TxStatusCurrent, relayed.Status)
			require.True(t, relayed.DeferredSet)
			require.Equal(t, tc.queued, relayed.Deferred)
			require.False(t, f.router.RelaySubmittedTransaction(id, next, tc.queued))
		})
	}
}

func TestMalformedRelayVerdictSharedAcrossIngress(t *testing.T) {
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	master := jtx.MasterAccount()
	txn := payment.Pay(master, jtx.NewAccount("malformed-relay"), 0).Fee(10).Sequence(1).Build()
	env.SignWith(txn, master)
	blob, err := tx.SerializeTransaction(txn)
	require.NoError(t, err)
	for _, origin := range []string{"rpc", "peer", "txset"} {
		t.Run(origin, func(t *testing.T) {
			f := newRouterFixture(t, withEngine(&mockEngine{}))
			overlay := &transactionRelayRecorder{}
			f.router.overlay = overlay
			now := time.Now()
			f.router.txSeen.now = func() time.Time { return now }
			f.svc.SetTransactionRouter(f.router)
			f.svc.SetServerStateFunc(func() string { return "tracking" })
			adapter := rpcadapter.NewLedgerServiceAdapter(f.svc)
			adapter.SetTxBroadcaster(f.router.RelaySubmittedTransaction)
			submit := func() (string, bool) {
				result, err := adapter.SubmitTransaction(nil, hex.EncodeToString(blob))
				require.NoError(t, err)
				return result.EngineResult, result.Broadcast
			}
			peer := func() transactionDispatchResult {
				return f.router.handleTransaction(&peermanagement.InboundMessage{
					PeerID: 1, Type: message.TypeTransaction,
					Tx: &message.Transaction{RawTransaction: blob, Status: message.TxStatusNew},
				})
			}
			switch origin {
			case "rpc":
				result, broadcast := submit()
				require.Equal(t, ter.TemBAD_AMOUNT.String(), result)
				require.True(t, broadcast)
				require.Len(t, overlay.relays, 1)
			case "peer":
				require.False(t, peer().relayed)
			case "txset":
				f.router.txSetAcquirer.learnTxFromLeaf(1, txLeafWire(blob))
			}
			overlay.relays = nil
			for _, elapsed := range []time.Duration{0, transactionRelayInterval + time.Second} {
				now = now.Add(elapsed)
				result, broadcast := submit()
				require.Equal(t, ter.TemBAD_SIGNATURE.String(), result)
				require.False(t, broadcast)
			}
			require.Equal(t, "transaction-known-bad-signature", peer().chargeContext)
			require.Empty(t, overlay.relays)
		})
	}
}
