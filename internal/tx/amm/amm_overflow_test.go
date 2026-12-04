package amm

import (
	"fmt"
	"math"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type unrelatedAMMPanic struct{}

func (unrelatedAMMPanic) Error() string { return "index out of range" }
func (unrelatedAMMPanic) RuntimeError() {}

type panicAMMLogger struct{ xrpllog.Logger }

func (panicAMMLogger) Trace(string, ...any) { panic(unrelatedAMMPanic{}) }

func TestAMMDepositIntegralOverflowCleanupGate(t *testing.T) {
	for _, test := range []struct {
		name       string
		cleanup    bool
		wantResult ter.Result
		wantPanic  bool
	}{
		{name: "before cleanup", wantPanic: true},
		{name: "after cleanup", cleanup: true, wantResult: ter.TecAMM_FAILED},
	} {
		t.Run(test.name, func(t *testing.T) {
			view, account, deposit := overflowDepositFixture(t, test.cleanup)
			ctx := ammMPTContext(view, account, accountIDForFixture(account))

			var recovered any
			var result ter.Result
			func() {
				defer func() { recovered = recover() }()
				result = deposit.Apply(ctx)
			}()

			if test.wantPanic {
				require.NotNil(t, recovered)
				return
			}
			require.Nil(t, recovered)
			require.Equal(t, test.wantResult, result)
		})
	}
}

func TestAMMOverflowCleanupPropagatesUnrelatedPanic(t *testing.T) {
	view, account, deposit := overflowDepositFixture(t, true)
	ctx := ammMPTContext(view, account, accountIDForFixture(account))
	ctx.Log = panicAMMLogger{Logger: xrpllog.Discard()}

	require.PanicsWithValue(t, unrelatedAMMPanic{}, func() {
		deposit.Apply(ctx)
	})
}

func TestAMMOverflowLPTokenPropagatesUnrelatedPanic(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanup=%t", cleanup), func(t *testing.T) {
			view, account, deposit := overflowDepositFixture(t, cleanup)
			ammKey := computeAMMKeylet(deposit.Asset, deposit.Asset2)
			raw, err := view.Read(ammKey)
			require.NoError(t, err)
			amm, err := parseAMMData(raw)
			require.NoError(t, err)

			lpTokenOut := state.NewIssuedAmountFromValue(
				1, 0, amm.LPTokenBalance.Currency, amm.LPTokenBalance.Issuer,
			)
			deposit.Amount = nil
			deposit.Amount2 = nil
			deposit.LPTokenOut = &lpTokenOut
			deposit.SetFlags(tfLPToken)

			ctx := ammMPTContext(view, account, accountIDForFixture(account))
			ctx.Log = panicAMMLogger{Logger: xrpllog.Discard()}
			require.PanicsWithValue(t, unrelatedAMMPanic{}, func() {
				deposit.Apply(ctx)
			})
		})
	}
}

type panicOnWriteAMMView struct {
	*ammMPTView
	value  any
	writes [][32]byte
}

func (v *panicOnWriteAMMView) write(k keylet.Keylet) {
	v.writes = append(v.writes, k.Key)
	if v.value != nil {
		panic(v.value)
	}
}

func (v *panicOnWriteAMMView) Insert(k keylet.Keylet, data []byte) error {
	v.write(k)
	return v.ammMPTView.Insert(k, data)
}

func (v *panicOnWriteAMMView) Update(k keylet.Keylet, data []byte) error {
	v.write(k)
	return v.ammMPTView.Update(k, data)
}

func (v *panicOnWriteAMMView) Erase(k keylet.Keylet) error {
	v.write(k)
	return v.ammMPTView.Erase(k)
}

func TestAMMDepositSendPropagatesUnrelatedPanic(t *testing.T) {
	for _, mode := range []string{"lp-token", "two-asset"} {
		for _, cleanup := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cleanup=%t", mode, cleanup), func(t *testing.T) {
				apply := func(value any) (*panicOnWriteAMMView, [32]byte, func() ter.Result) {
					view, account, deposit := overflowDepositFixture(t, cleanup)
					raw, err := view.Read(computeAMMKeylet(deposit.Asset, deposit.Asset2))
					require.NoError(t, err)
					amm, err := parseAMMData(raw)
					require.NoError(t, err)
					switch mode {
					case "lp-token":
						lpTokenOut := state.NewIssuedAmountFromValue(
							1, 0, amm.LPTokenBalance.Currency, amm.LPTokenBalance.Issuer,
						)
						deposit.Amount = nil
						deposit.Amount2 = nil
						deposit.LPTokenOut = &lpTokenOut
						deposit.SetFlags(tfLPToken)
					case "two-asset":
						mptAmount := state.NewMPTAmountWithIssuanceID(1, deposit.Amount.Issuer, deposit.Amount.MPTIssuanceID())
						xrpAmount := state.NewXRPAmountFromInt(10_000_000)
						deposit.Amount = &mptAmount
						deposit.Amount2 = &xrpAmount
					}
					mptID, err := mptutil.DecodeID(deposit.Asset.MPTIssuanceID)
					require.NoError(t, err)
					wrapped := &panicOnWriteAMMView{ammMPTView: view, value: value}
					ctx := ammMPTContext(view, account, accountIDForFixture(account))
					ctx.View = wrapped
					return wrapped, keylet.MPTokenByID(mptID, amm.Account).Key, func() ter.Result { return deposit.Apply(ctx) }
				}

				control, sendKey, run := apply(nil)
				require.Equal(t, ter.TesSUCCESS, run())
				require.NotEmpty(t, control.writes)
				require.Equal(t, sendKey, control.writes[0])

				_, _, run = apply(unrelatedAMMPanic{})
				require.PanicsWithValue(t, unrelatedAMMPanic{}, func() {
					run()
				})
			})
		}
	}
}

func accountIDForFixture(account *state.AccountRoot) [20]byte {
	id, _ := state.DecodeAccountID(account.Account)
	return id
}

func overflowDepositFixture(t *testing.T, cleanup bool) (*ammMPTView, *state.AccountRoot, *AMMDeposit) {
	t.Helper()
	view := newAMMMPTView()
	rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
	if cleanup {
		rules.Enable(amendment.FeatureFixCleanup3_4_0)
	} else {
		rules.Disable(amendment.FeatureFixCleanup3_4_0)
	}
	view.rules = rules.Build()

	var issuerID, depositorID, ammID [20]byte
	copy(issuerID[:], []byte("overflow-mpt-issuer"))
	copy(depositorID[:], []byte("overflow-mpt-deposit"))
	copy(ammID[:], []byte("overflow-mpt-amm----"))
	issuerAddr := state.EncodeAccountIDSafe(issuerID)
	insertAMMMPTAccount(t, view, issuerID, 100_000_000, 0)
	depositor := insertAMMMPTAccount(t, view, depositorID, 100_000_000, 0)
	insertAMMMPTAccount(t, view, ammID, 10_000_000, 0)

	id := ammMPTID(11, issuerID)
	idHex := mptutil.EncodeID(id)
	flags := entry.LsfMPTCanTrade | entry.LsfMPTCanTransfer
	insertAMMMPTIssuance(t, view, id, flags, 0)
	issuance, issuanceKey, result := mptutil.ReadIssuance(view, id)
	require.Equal(t, ter.TesSUCCESS, result)
	maximum := protocol.MaxMPTokenAmount
	issuance.MaximumAmount = &maximum
	raw, err := state.SerializeMPTokenIssuance(issuance)
	require.NoError(t, err)
	require.NoError(t, view.Update(issuanceKey, raw))
	require.Equal(t, ter.TesSUCCESS, mptutil.EnsureHolding(view, id, depositorID, entry.LsfMPTAuthorized, false))
	require.Equal(t, ter.TesSUCCESS, mptutil.Credit(view, id, issuerID, depositorID, 10_000_000_000_000, false))
	require.Equal(t, ter.TesSUCCESS, mptutil.EnsureHolding(view, id, ammID, entry.LsfMPTAMM|entry.LsfMPTAuthorized, false))
	require.Equal(t, ter.TesSUCCESS, mptutil.Credit(view, id, issuerID, ammID, 1, false))

	mptAsset := tx.Asset{MPTIssuanceID: idHex}
	xrpAsset := tx.Asset{Currency: "XRP"}
	ammAddr := state.EncodeAccountIDSafe(ammID)
	amm := &AMMData{
		Account:        ammID,
		Asset:          mptAsset,
		Asset2:         xrpAsset,
		LPTokenBalance: state.NewIssuedAmountFromValue(1, 0, GenerateAMMLPTCurrencyForAssets(mptAsset, xrpAsset), ammAddr),
	}
	raw, err = serializeAMMData(amm)
	require.NoError(t, err)
	require.NoError(t, view.Insert(computeAMMKeylet(mptAsset, xrpAsset), raw))

	depositAmount := state.NewMPTAmountWithIssuanceID(10_000_000_000_000, issuerAddr, idHex)
	depositAmount2 := state.NewXRPAmountFromInt(1)
	deposit := NewAMMDeposit(depositor.Account, mptAsset, xrpAsset)
	deposit.Amount = &depositAmount
	deposit.Amount2 = &depositAmount2
	deposit.SetFlags(tfTwoAsset)
	return view, depositor, deposit
}

func TestAMMDepositLPTokenLineSaturatesOwnerCount(t *testing.T) {
	view, account, deposit := overflowDepositFixture(t, true)
	accountID := accountIDForFixture(account)
	account.OwnerCount = math.MaxUint32
	raw, err := state.SerializeAccountRoot(account)
	require.NoError(t, err)
	require.NoError(t, view.Update(keylet.Account(accountID), raw))

	single := state.NewMPTAmountWithIssuanceID(1, deposit.Amount.Issuer, deposit.Amount.MPTIssuanceID())
	deposit.Amount = &single
	deposit.Amount2 = nil
	deposit.SetFlags(tfSingleAsset)
	ctx := ammMPTContext(view, account, accountID)

	require.Equal(t, ter.TesSUCCESS, deposit.Apply(ctx))
	require.Equal(t, uint32(math.MaxUint32), ctx.Account.OwnerCount)
	stored, err := view.Read(keylet.Account(accountID))
	require.NoError(t, err)
	root, err := state.ParseAccountRoot(stored)
	require.NoError(t, err)
	require.Equal(t, uint32(math.MaxUint32), root.OwnerCount)
}
