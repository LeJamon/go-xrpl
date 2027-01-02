package payment

import (
	"encoding/binary"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	tx "github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/stretchr/testify/require"
)

func requireXRPBalance(t *testing.T, sb *PaymentSandbox, accountID [20]byte, want uint64) {
	t.Helper()
	account, err := tx.ReadAccountRoot(sb, accountID)
	require.NoError(t, err)
	require.Equal(t, want, account.Balance)
}

func TestXRPCreditBeyondEncodedBalance(t *testing.T) {
	account, zero := [20]byte{1}, [20]byte{}
	endpointCredit := func(send func(*XRPEndpointStep, *PaymentSandbox, EitherAmount) (EitherAmount, EitherAmount)) func(*testing.T, *PaymentSandbox, int64) {
		return func(t *testing.T, sb *PaymentSandbox, amount int64) {
			step := NewXRPEndpointStep(account, true)
			in, out := send(step, sb, NewXRPEitherAmount(amount))
			require.Equal(t, NewXRPEitherAmount(amount), in)
			require.Equal(t, NewXRPEitherAmount(amount), out)
			require.Equal(t, out, *step.CachedOut())
		}
	}
	tests := []struct {
		name   string
		credit func(*testing.T, *PaymentSandbox, int64)
	}{
		{"offer owner", func(t *testing.T, sb *PaymentSandbox, amount int64) {
			require.NoError(t, (&BookStep{}).transferXRP(sb, zero, account, amount, [32]byte{}, 0))
		}},
		{"AMM account", func(t *testing.T, sb *PaymentSandbox, amount int64) {
			require.NoError(t, xrpTransferInSandbox(sb, zero, account, amount))
		}},
		{"destination in reverse", endpointCredit(func(s *XRPEndpointStep, sb *PaymentSandbox, amount EitherAmount) (EitherAmount, EitherAmount) {
			return s.Rev(sb, sb, nil, amount)
		})},
		{"destination in forward", endpointCredit(func(s *XRPEndpointStep, sb *PaymentSandbox, amount EitherAmount) (EitherAmount, EitherAmount) {
			return s.Fwd(sb, sb, nil, amount)
		})},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			view := newPaymentMockLedgerView()
			view.createAccount(account, maxEncodedDrops-10, 0)
			base := NewPaymentSandbox(view)
			sb := NewChildSandbox(base)

			test.credit(t, sb, 30)
			test.credit(t, sb, 5)
			require.ErrorIs(t, sb.Apply(base), errXRPBalanceOutOfRange)
			requireXRPBalance(t, base, account, maxEncodedDrops-10)

			require.NoError(t, (&BookStep{}).transferXRP(sb, account, zero, 26, [32]byte{}, 0))
			require.NoError(t, sb.Apply(base))
			requireXRPBalance(t, base, account, maxEncodedDrops-1)

			test.credit(t, base, 30)
			require.ErrorIs(t, base.ApplyToView(view), errXRPBalanceOutOfRange)

			sb = NewChildSandbox(base)
			test.credit(t, sb, 1)
			sb.Reset()
			require.NoError(t, sb.Apply(base))
		})
	}
}

func TestStrandLimitedBySourceAfterWideOwnerCredit(t *testing.T) {
	source, owner, gateway := [20]byte{1}, [20]byte{2}, [20]byte{3}
	view := newPaymentMockLedgerView()
	view.createAccount(source, 20_000_000, 0)
	view.createAccount(owner, maxEncodedDrops-50_000_000, 2)
	view.createAccount(gateway, 100_000_000, 0)
	view.createTrustLine(owner, gateway, "USD", 100, 1000, 0)

	endpoint := NewXRPEndpointStep(source, false)
	book := NewBookStep(Issue{Currency: "XRP"}, Issue{Currency: "USD", Issuer: gateway}, source, gateway, endpoint, false)
	pays, gets := tx.NewXRPAmount(100_000_000), tx.NewIssuedAmountFromFloat64(100, "USD", state.EncodeAccountIDSafe(gateway))
	directory := book.bookBaseKey()
	quality := QualityFromAmounts(ToEitherAmount(pays), ToEitherAmount(gets))
	binary.BigEndian.PutUint64(directory[24:], quality.Value)
	putMPTBookOffer(t, view, book, owner, 1, pays, gets, directory)

	base := NewPaymentSandbox(view)
	liquid := NewXRPEitherAmount(endpoint.xrpLiquid(base))
	result := ExecuteStrand(base, Strand{endpoint, book}, nil, ToEitherAmount(gets))

	require.True(t, result.Success)
	require.Equal(t, liquid, result.In)
	require.NoError(t, result.Sandbox.Apply(base))
	requireXRPBalance(t, base, owner, maxEncodedDrops-50_000_000+uint64(liquid.XRP))
}
