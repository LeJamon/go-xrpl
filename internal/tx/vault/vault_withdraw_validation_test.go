package vault

import (
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestVaultWithdraw_DestinationTagWithoutDestinationIsValid(t *testing.T) {
	withdraw := NewVaultWithdraw("rOwner", makeValidVaultID(), tx.NewXRPAmount(1))
	withdraw.Common.Fee = "12"
	sequence := uint32(1)
	withdraw.Common.Sequence = &sequence
	tag := uint32(7)
	withdraw.DestinationTag = &tag

	if err := withdraw.Validate(); err != nil {
		t.Fatalf("Validate() returned %v", err)
	}
}

func TestVaultWithdrawWithoutSupply(t *testing.T) {
	view := newMPTArmsView()
	var account [20]byte
	account[19] = 1
	ctx := buildArmsCtx(t, view, account, rulesWithFix(true))
	shareID := [24]byte{1}
	var shareIssuer [20]byte
	copy(shareIssuer[:], shareID[4:])
	amount := state.NewMPTAmountWithIssuanceID(
		1,
		state.EncodeAccountIDSafe(shareIssuer),
		hex.EncodeToString(shareID[:]),
	)
	vd := &vaultData{
		Account:          [20]byte{2},
		ShareMPTID:       shareID,
		Asset:            tx.Asset{Currency: "XRP"},
		AssetsTotal:      "10",
		AssetsAvailable:  "10",
		WithdrawalPolicy: VaultStrategyFirstComeFirstServe,
	}
	for _, tc := range []struct {
		name   string
		amount tx.Amount
		want   ter.Result
	}{
		{"shares", amount, ter.TecPATH_DRY},
		{"assets", tx.NewXRPAmount(1), ter.TecPRECISION_LOSS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withdraw := NewVaultWithdraw(ctx.Account.Account, makeValidVaultID(), tc.amount)
			_, _, _, _, _, result := withdraw.withdrawalAmounts(ctx, vd, &state.MPTokenIssuanceData{})
			require.Equal(t, tc.want, result)
		})
	}
}

func TestVaultWithdrawShareConversionWithoutSupply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		assets string
		want   ter.Result
	}{
		{name: "empty", assets: "0", want: ter.TesSUCCESS},
		{name: "nonzero assets", assets: "10", want: ter.TecPATH_DRY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := newMPTArmsView()
			account := [20]byte{1}
			issuer := [20]byte{2}
			shareID := keylet.MakeMPTID(1, issuer)
			issuance, err := state.SerializeMPTokenIssuance(&state.MPTokenIssuanceData{
				Issuer:   issuer,
				Sequence: 1,
			})
			require.NoError(t, err)
			require.NoError(t, view.Insert(keylet.MPTIssuance(shareID), issuance))
			vd := &vaultData{
				ShareMPTID:  shareID,
				Asset:       tx.Asset{Currency: "USD", Issuer: state.EncodeAccountIDSafe(issuer)},
				AssetsTotal: tc.assets,
			}
			withdraw := NewVaultWithdraw(
				state.EncodeAccountIDSafe(account),
				makeValidVaultID(),
				state.NewMPTAmountWithIssuanceID(1, "", hex.EncodeToString(shareID[:])),
			)
			config := tx.EngineConfig{Rules: rulesWithFix(true)}
			buildArmsCtx(t, view, account, config.Rules)
			require.Equal(t, tc.want, withdraw.canWithdrawShares(view, vd, account, account, config))
			if tc.want == ter.TesSUCCESS {
				amount, result := withdraw.sharesToAssetAmount(vd, &state.MPTokenIssuanceData{}, false, config.Rules)
				require.Equal(t, ter.TesSUCCESS, result)
				require.Zero(t, amount.Signum())
				require.Equal(t, vd.Asset.Currency, amount.Currency)
				require.Equal(t, vd.Asset.Issuer, amount.Issuer)
			}
		})
	}
}
