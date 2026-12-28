package paychan

import (
	"fmt"
	"testing"

	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/paychan"
	"github.com/stretchr/testify/require"
)

func TestPaymentChannelFundPreflightOrder(t *testing.T) {
	issuer := jtx.NewAccount("gateway")
	for _, tc := range []struct {
		name   string
		amount tx.Amount
		want   string
	}{
		{"zero", tx.NewXRPAmount(0), "temBAD_AMOUNT"},
		{"negative", tx.NewXRPAmount(-1), "temBAD_AMOUNT"},
		{"issued", tx.NewIssuedAmount(1, 0, "USD", issuer.Address), "temBAD_AMOUNT"},
		{"positive", tx.NewXRPAmount(1), "tecNO_ENTRY"},
	} {
		for _, cleanup := range []bool{false, true} {
			for _, channel := range []uint32{0, 7} {
				want := tc.want
				if cleanup && channel == 0 {
					want = "temMALFORMED"
				}
				name := fmt.Sprintf("%s/cleanup=%t/channel=%d", tc.name, cleanup, channel)
				t.Run(name, func(t *testing.T) {
					checkFundPreflight(t, tc.amount, cleanup, channel, 0, want)
				})
				t.Run(name+"/invalid flag", func(t *testing.T) {
					checkFundPreflight(t, tc.amount, cleanup, channel, 0x00040000, "temINVALID_FLAG")
				})
			}
		}
	}
}

func checkFundPreflight(t *testing.T, amount tx.Amount, cleanup bool, channel, flag uint32, want string) {
	t.Helper()
	const noEntryMeta = "201C00000000F8E5110061562D6FE275B8B62F3B2C743090152CA05B8A28D5D20BEBED3A4B26745881180462E6240000000362400000003B9ACA00E1E7220080000024000000042D0000000062400000003B9AC9F68114634F00EE1F96A8BBF9CE76BC172AEA81E2C1B825E1E1F103108C"
	env := jtx.NewTestEnv(t)
	if cleanup {
		env.EnableFeature("fixCleanup3_2_0")
	} else {
		env.DisableFeature("fixCleanup3_2_0")
	}
	owner := jtx.NewAccount("owner")
	env.FundAmount(owner, uint64(jtx.XRP(1000)))
	env.Close()
	seq, balance := env.Seq(owner), env.Balance(owner)
	fund := paychan.NewPaymentChannelFund(owner.Address, fmt.Sprintf("%064X", channel), amount)
	if flag != 0 {
		fund.SetFlags(flag)
	}
	result := env.SubmitSignedBinary(fund)
	require.Equal(t, want, result.Code)
	id, err := tx.ComputeTransactionHash(fund)
	require.NoError(t, err)
	env.Close()
	closed := env.LastClosedLedger()
	record, found, err := closed.GetTransaction(id)
	require.NoError(t, err)
	charged := want == "tecNO_ENTRY"
	require.Equal(t, charged, result.Applied)
	require.Equal(t, charged, found)
	if charged {
		require.Equal(t, uint64(10), result.Fee)
		require.Equal(t, uint32(1), closed.TxCount())
		_, meta, err := tx.SplitTxWithMetaBlobStrict(record)
		require.NoError(t, err)
		require.Equal(t, noEntryMeta, fmt.Sprintf("%X", meta))
		seq++
		balance -= 10
	} else {
		require.Zero(t, result.Fee)
		require.Zero(t, closed.TxCount())
	}
	require.Equal(t, seq, env.Seq(owner))
	require.Equal(t, balance, env.Balance(owner))
}
