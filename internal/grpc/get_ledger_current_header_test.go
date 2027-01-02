package grpc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	rpcv1 "github.com/LeJamon/go-xrpl/internal/grpc/pb/org/xrpl/rpc/v1"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/testing/offer"
	"github.com/LeJamon/go-xrpl/internal/testing/payment"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestGetLedgerCurrentHeader(t *testing.T) {
	previous, parent := currentHeaderParents(t)
	current, err := ledger.NewOpen(parent, parent.CloseTime())
	require.NoError(t, err)
	lookup := &fakeLookup{
		openLedger: current, closed: parent, validated: parent,
		bySeq: map[uint32]*ledger.Ledger{current.Sequence(): current},
	}
	srv := NewServer(lookup)
	before := current.Header()
	const want = "0000000A016345785D89FF7E" +
		"E227DCF529F2FA2D169675CAA20EDA744E78D4554FACF3377CD0E2AC95088722" +
		"87B3FB4A15ADF788DDD6A319A2726C67D0C9859014EC1D3BAD50A127300CA285" +
		"A8E72782447EFB6DB42A9688EEC653BAEB2036626747B0E70FFCA0E49E84FFB5" +
		"259E9DD0259E9DD00A00" +
		"E227DCF529F2FA2D169675CAA20EDA744E78D4554FACF3377CD0E2AC95088722"
	for _, tc := range []struct {
		name string
		spec *rpcv1.LedgerSpecifier
	}{
		{"omitted", nil},
		{"empty", &rpcv1.LedgerSpecifier{}},
		{"unspecified", ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_UNSPECIFIED)},
		{"current", ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_CURRENT)},
		{"sequence", ledgerSequenceSpec(current.Sequence())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.GetLedger(t.Context(), &rpcv1.GetLedgerRequest{Ledger: tc.spec})
			require.NoError(t, err)
			require.False(t, resp.Validated)
			require.Equal(t, want, protocol.UpperHex(resp.LedgerHeader))
		})
	}
	require.Equal(t, before, current.Header())
	require.Zero(t, current.Header().TxHash)
	require.Zero(t, current.Header().AccountHash)
	require.NotEqual(t, parent.Hash(), current.Hash())
	for _, shortcut := range []rpcv1.LedgerSpecifier_Shortcut{
		rpcv1.LedgerSpecifier_SHORTCUT_CLOSED, rpcv1.LedgerSpecifier_SHORTCUT_VALIDATED,
	} {
		resp, err := srv.GetLedger(t.Context(), &rpcv1.GetLedgerRequest{Ledger: ledgerShortcutSpec(shortcut)})
		require.NoError(t, err)
		require.True(t, resp.Validated)
		require.Equal(t, header.AddRaw(parent.Header(), true), resp.LedgerHeader)
	}

	published, err := openledger.New(previous, openledger.Config{Rules: previous.Rules()})
	require.NoError(t, err)
	checkPublished := func(name string, open, base *ledger.Ledger) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			// A later tip must not supply the roots for an earlier open view.
			lookup.openLedger = open
			resp, err := srv.GetLedger(t.Context(), &rpcv1.GetLedgerRequest{})
			require.NoError(t, err)
			require.False(t, resp.Validated)
			expected := base.Header()
			expected.LedgerIndex++
			expected.ParentHash = base.Hash()
			expected.ParentCloseTime = base.CloseTime()
			expected.CloseTime = open.CloseTime()
			require.NotZero(t, expected.TxHash)
			require.NotZero(t, expected.AccountHash)
			require.Equal(t, header.AddRaw(expected, true), resp.LedgerHeader)
		})
	}
	checkPublished("initial", published.Current(), previous)
	var retries []openledger.PendingTx
	require.NoError(t, published.Accept(parent, nil, false, &retries, openledger.ApplyConfig{Rules: parent.Rules()}, nil, nil, nil))
	checkPublished("accepted", published.Current(), parent)
	require.True(t, published.Modify(func(next *ledger.Ledger) bool {
		require.NoError(t, next.AddTransactionWithMeta([32]byte{1}, txWithMeta([]byte("open transaction"), []byte("metadata"))))
		return true
	}))
	checkPublished("modified", published.Current(), parent)
	snapshot, err := published.Current().Snapshot()
	require.NoError(t, err)
	checkPublished("immutable snapshot", snapshot, parent)
	staged, err := published.Current().MutableSnapshotUnflushed()
	require.NoError(t, err)
	checkPublished("unflushed snapshot", staged, parent)

	require.NoError(t, staged.Close(parent.CloseTime().Add(10*time.Second), 0))
	require.Equal(t, header.CalculateHash(staged.Header()), staged.Hash())
	lookup.closed = staged
	resp, err := srv.GetLedger(t.Context(), &rpcv1.GetLedgerRequest{Ledger: ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_CLOSED)})
	require.NoError(t, err)
	require.False(t, resp.Validated)
	require.Equal(t, header.AddRaw(staged.Header(), true), resp.LedgerHeader)
}

func currentHeaderParents(t *testing.T) (*ledger.Ledger, *ledger.Ledger) {
	t.Helper()
	env := jtx.NewTestEnv(t)
	env.SetVerifySignatures(true)
	env.EnableOpenLedgerReplay()
	a, b, c := jtx.NewAccount("atlas"), jtx.NewAccount("maeve"), jtx.NewAccount("camille")
	submit := func(tr tx.Transaction) {
		t.Helper()
		jtx.RequireTxSuccess(t, env.SubmitSignedBinary(tr))
	}
	env.Close()
	env.Fund(a, b, c)
	env.Close()
	env.Close()
	submit(payment.Pay(a, b, 500).Build())
	submit(payment.Pay(b, c, 600).Build())
	submit(payment.Pay(c, a, 400).Build())
	env.Close()
	first := env.Seq(a)
	usd := tx.NewIssuedAmountFromFloat64(1, "USD", a.Address)
	submit(offer.OfferCreate(a, tx.NewXRPAmount(1_000_000), usd).Build())
	env.Close()
	submit(offer.OfferCreate(a, tx.NewXRPAmount(2_000_000), usd).Build())
	env.Close()
	submit(offer.OfferCancel(a, first).Build())
	env.Close()
	previous := env.LastClosedLedger()
	submit(offer.OfferCancel(a, first+1).Build())
	env.Close()
	parent := env.LastClosedLedger()
	if !parent.IsValidated() {
		require.NoError(t, parent.SetValidated())
	}
	return previous, parent
}
