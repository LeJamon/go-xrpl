package lending

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

// readOnlyView serves crafted SLE bytes by keylet; every mutating method is a
// no-op. Sufficient for LoanPay.Preclaim, which only reads the Loan entry before
// the overpayment-flag check.
type readOnlyView struct {
	data map[[32]byte][]byte
}

func (v readOnlyView) Read(k keylet.Keylet) ([]byte, error)       { return v.data[k.Key], nil }
func (v readOnlyView) Exists(k keylet.Keylet) (bool, error)       { _, ok := v.data[k.Key]; return ok, nil }
func (v readOnlyView) Insert(k keylet.Keylet, data []byte) error  { return nil }
func (v readOnlyView) Update(k keylet.Keylet, data []byte) error  { return nil }
func (v readOnlyView) Erase(k keylet.Keylet) error                { return nil }
func (v readOnlyView) AdjustDropsDestroyed(drops.XRPAmount) error { return nil }
func (v readOnlyView) ForEach(fn func(key [32]byte, data []byte) bool) error {
	return nil
}
func (v readOnlyView) Succ(key [32]byte) ([32]byte, []byte, bool, error) {
	return [32]byte{}, nil, false, nil
}
func (v readOnlyView) TxExists(txID [32]byte) (bool, error) { return false, nil }
func (v readOnlyView) Rules() *amendment.Rules              { return nil }
func (v readOnlyView) LedgerSeq() uint32                    { return 0 }

type feeReadOverrideView struct {
	tx.LedgerView
	key  [32]byte
	data []byte
	err  error
}

func (v feeReadOverrideView) Read(k keylet.Keylet) ([]byte, error) {
	if k.Key == v.key {
		return v.data, v.err
	}
	return v.LedgerView.Read(k)
}

func TestLoanPayZeroIDBaseFee(t *testing.T) {
	pay := NewLoanPay("rAccount", strings.Repeat("0", 64), tx.NewXRPAmount(1))
	pay.Signers = make([]tx.SignerWrapper, 2)
	view := feeReadOverrideView{key: [32]byte{}, err: errors.New("unexpected read of zero LoanID")}
	cfg := tx.EngineConfig{BaseFee: 10, Rules: amendment.EmptyRules()}
	fee, err := pay.CalculateBaseFee(view, cfg)
	require.NoError(t, err)
	require.Equal(t, uint64(30), fee)
}

// TestLoanPay_OverpaymentOnNonOverpaymentLoan asserts the fixCleanup3_1_3 TER
// change: requesting an overpayment on a loan that does not allow it returns
// tecNO_PERMISSION post-amendment and temINVALID_FLAG pre-amendment.
func TestLoanPay_OverpaymentOnNonOverpaymentLoan(t *testing.T) {
	var accountID [20]byte
	for i := range accountID {
		accountID[i] = 0x44
	}
	accountAddr, err := state.EncodeAccountID(accountID)
	if err != nil {
		t.Fatalf("encode account: %v", err)
	}

	var loanID, previousTxnID [32]byte
	for i := range loanID {
		loanID[i] = 0x55
		previousTxnID[i] = 0x56
	}
	loanIDHex := strings.ToUpper(hex.EncodeToString(loanID[:]))

	// Loan owned by the submitter, without the lsfLoanOverpayment flag.
	loanBytes, err := serializeLoan(&loanData{
		Borrower: accountID, PreviousTxnID: previousTxnID, PreviousTxnLgrSeq: 1,
	})
	if err != nil {
		t.Fatalf("serializeLoan: %v", err)
	}
	view := readOnlyView{data: map[[32]byte][]byte{keylet.LoanByID(loanID).Key: loanBytes}}

	newPay := func() *LoanPay {
		lp := NewLoanPay(accountAddr, loanIDHex, tx.NewXRPAmount(1_000_000))
		lp.Common.SetFlags(TfLoanOverpayment)
		return lp
	}

	fixOn := tx.EngineConfig{Rules: amendment.NewRules([][32]byte{amendment.FeatureFixCleanup3_1_3})}
	fixOff := tx.EngineConfig{Rules: amendment.EmptyRules()}

	if got := newPay().Preclaim(view, fixOn); got != ter.TecNO_PERMISSION {
		t.Errorf("fixCleanup3_1_3 ON: got %v, want tecNO_PERMISSION", got)
	}
	if got := newPay().Preclaim(view, fixOff); got != ter.TemINVALID_FLAG {
		t.Errorf("fixCleanup3_1_3 OFF: got %v, want temINVALID_FLAG", got)
	}
}

// TestLoanPay_CalculateBaseFeeCap asserts the fixCleanup3_1_3 fee cap: a large
// Amount is charged at most loanMaximumPaymentsPerTransaction /
// loanPaymentsPerFeeIncrement (20) increments post-amendment, while pre-amendment
// the estimate scales unbounded with the Amount.
func TestLoanPay_CalculateBaseFeeCap(t *testing.T) {
	var brokerID, vaultID, loanID, previousTxnID [32]byte
	for i := range brokerID {
		brokerID[i] = 0x66
		vaultID[i] = 0x77
		loanID[i] = 0x88
		previousTxnID[i] = 0x99
	}
	var ownerID, pseudoID [20]byte
	for i := range ownerID {
		ownerID[i] = 0x11
		pseudoID[i] = 0x22
	}
	ownerAddr, _ := state.EncodeAccountID(ownerID)
	pseudoAddr, _ := state.EncodeAccountID(pseudoID)

	// PeriodicPayment of 10 drops, LoanServiceFee 0 → regularPayment = 10.
	loanBytes, err := serializeLoan(&loanData{
		LoanBrokerID:       brokerID,
		PeriodicPayment:    "10",
		NextPaymentDueDate: 1000,
		PaymentRemaining:   10, // > loanPaymentsPerFeeIncrement
		PreviousTxnID:      previousTxnID, PreviousTxnLgrSeq: 1,
	})
	if err != nil {
		t.Fatalf("serializeLoan: %v", err)
	}
	brokerBytes, err := serializeLoanBroker(&loanBrokerData{
		VaultID: vaultID, PreviousTxnID: previousTxnID, PreviousTxnLgrSeq: 1,
	})
	if err != nil {
		t.Fatalf("serializeLoanBroker: %v", err)
	}
	viewWithAsset := func(asset map[string]any) readOnlyView {
		vaultBytes, err := binarycodec.Encode(map[string]any{
			"LedgerEntryType":   "Vault",
			"Flags":             0,
			"Sequence":          1,
			"OwnerNode":         "0",
			"Owner":             ownerAddr,
			"Account":           pseudoAddr,
			"Asset":             asset,
			"ShareMPTID":        strings.Repeat("0", 48),
			"WithdrawalPolicy":  1,
			"PreviousTxnID":     strings.ToUpper(hex.EncodeToString(previousTxnID[:])),
			"PreviousTxnLgrSeq": 1,
		})
		if err != nil {
			t.Fatalf("encode vault: %v", err)
		}
		vaultRaw, _ := hex.DecodeString(vaultBytes)
		return readOnlyView{data: map[[32]byte][]byte{
			keylet.LoanByID(loanID).Key:         loanBytes,
			keylet.LoanBrokerByID(brokerID).Key: brokerBytes,
			keylet.VaultByID(vaultID).Key:       vaultRaw,
		}}
	}
	view := viewWithAsset(map[string]any{"currency": "XRP"})

	loanIDHex := strings.ToUpper(hex.EncodeToString(loanID[:]))
	// Amount = 2000 drops = regularPayment * 200: uncapped this estimates 200
	// payments → 40 fee increments; capped it is 20.
	pay := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(2000))

	cfg := func(fix313, fix320 bool) tx.EngineConfig {
		ids := [][32]byte{
			amendment.FeatureLendingProtocol,
			amendment.FeatureSingleAssetVault,
			amendment.FeatureMPTokensV1,
		}
		if fix313 {
			ids = append(ids, amendment.FeatureFixCleanup3_1_3)
		}
		if fix320 {
			ids = append(ids, amendment.FeatureFixCleanup3_2_0)
		}
		return tx.EngineConfig{BaseFee: 10, Rules: amendment.NewRules(ids)}
	}
	for _, object := range []struct {
		name string
		key  keylet.Keylet
	}{
		{name: "loan", key: keylet.LoanByID(loanID)},
		{name: "broker", key: keylet.LoanBrokerByID(brokerID)},
		{name: "vault", key: keylet.VaultByID(vaultID)},
	} {
		for _, failure := range []struct {
			name string
			data []byte
			err  error
		}{
			{name: "missing"},
			{name: "storage error", err: errors.New("ledger read failed")},
			{name: "decode error", data: []byte{0xFF}},
		} {
			t.Run(object.name+"/"+failure.name, func(t *testing.T) {
				feeView := feeReadOverrideView{LedgerView: view, key: object.key.Key, data: failure.data, err: failure.err}
				fee, err := pay.CalculateBaseFee(feeView, cfg(true, true))
				if failure.name == "missing" {
					require.NoError(t, err)
					require.Equal(t, uint64(10), fee)
				} else {
					var result *ter.ResultError
					require.ErrorAs(t, err, &result)
					require.Equal(t, ter.TefEXCEPTION, result.Code)
					require.Zero(t, fee)
				}
				dispatchedFee, dispatchedErr := sign.CalculateBaseFee(pay, feeView, cfg(true, true))
				require.Equal(t, fee, dispatchedFee)
				require.Equal(t, err, dispatchedErr)
			})
		}
	}

	if got, err := pay.CalculateBaseFee(view, cfg(true, true)); err != nil || got != 20*10 {
		t.Errorf("fixCleanup3_1_3 ON: got %d, want %d (capped at 20 increments)", got, 20*10)
	}
	if got, err := pay.CalculateBaseFee(view, cfg(false, true)); err != nil || got != 40*10 {
		t.Errorf("fixCleanup3_1_3 OFF: got %d, want %d (40 increments, uncapped)", got, 40*10)
	}
	multisignedPay := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(2000))
	multisignedPay.Common.Signers = make([]tx.SignerWrapper, 2)
	if got, err := multisignedPay.CalculateBaseFee(view, cfg(true, true)); err != nil || got != 20*30 {
		t.Errorf("multisigned capped payment: got %d, want %d", got, 20*30)
	}
	if got, err := multisignedPay.CalculateBaseFee(view, cfg(false, true)); err != nil || got != 40*30 {
		t.Errorf("multisigned uncapped payment: got %d, want %d", got, 40*30)
	}
	multisignedPay.Common.SetFlags(TfLoanFullPayment)
	if got, err := multisignedPay.CalculateBaseFee(view, cfg(true, true)); err != nil || got != 30 {
		t.Errorf("multisigned full payment: got %d, want 30", got)
	}

	overpayment := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(51))
	overpayment.Common.SetFlags(TfLoanOverpayment)
	for _, fix313 := range []bool{false, true} {
		for _, fix320 := range []bool{false, true} {
			if got, err := overpayment.CalculateBaseFee(view, cfg(fix313, fix320)); err != nil || got != 2*10 {
				t.Errorf("fixCleanup3_1_3=%t fixCleanup3_2_0=%t: got %d, want %d (2 upward-rounded increments)", fix313, fix320, got, 2*10)
			}
		}
	}

	multisignedOverpayment := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(51))
	multisignedOverpayment.Common.SetFlags(TfLoanOverpayment)
	multisignedOverpayment.Common.Signers = make([]tx.SignerWrapper, 2)
	if got, err := multisignedOverpayment.CalculateBaseFee(view, cfg(true, true)); err != nil || got != 6*10 {
		t.Errorf("multisigned overpayment: got %d, want %d", got, 6*10)
	}

	// An XRP Amount is at most 1e17 drops, so an ordinary base fee overflows
	// only through an issued-currency estimate: 5e19 / 10 is 5e18 payments, or
	// 1e18 fee increments of 10 drops.
	iouView := viewWithAsset(map[string]any{"currency": "USD", "issuer": ownerAddr})
	iouPay := NewLoanPay(ownerAddr, loanIDHex, tx.NewIssuedAmount(5, 19, "USD", ownerAddr))
	multisignedOverflowPay := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(2000))
	multisignedOverflowPay.Common.Signers = make([]tx.SignerWrapper, 2)
	for _, tc := range []struct {
		name    string
		pay     *LoanPay
		view    readOnlyView
		fix313  bool
		baseFee uint64
		units   uint64
	}{
		{name: "uncapped_increments_ordinary_base_fee", pay: iouPay, view: iouView, baseFee: 10, units: 1_000_000_000_000_000_000},
		{name: "uncapped_increments_large_base_fee", pay: pay, view: view, baseFee: uint64(math.MaxInt64)/40 + 1, units: 40},
		{name: "capped_increments_large_base_fee", pay: pay, view: view, fix313: true, baseFee: uint64(math.MaxInt64)/20 + 1, units: 20},
		{name: "multisigned_capped_increments", pay: multisignedOverflowPay, view: view, fix313: true, baseFee: uint64(math.MaxInt64)/60 + 1, units: 60},
	} {
		for _, cleanup := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_fixCleanup3_5_0=%t", tc.name, cleanup), func(t *testing.T) {
				ids := [][32]byte{
					amendment.FeatureLendingProtocol,
					amendment.FeatureSingleAssetVault,
					amendment.FeatureMPTokensV1,
					amendment.FeatureFixCleanup3_2_0,
				}
				if tc.fix313 {
					ids = append(ids, amendment.FeatureFixCleanup3_1_3)
				}
				if cleanup {
					ids = append(ids, amendment.FeatureFixCleanup3_5_0)
				}
				rules := amendment.NewRules(ids)
				require.Greater(t, tc.units*tc.baseFee, uint64(math.MaxInt64))

				fee, err := tc.pay.CalculateBaseFee(tc.view, tx.EngineConfig{BaseFee: tc.baseFee, Rules: rules})
				if cleanup {
					var result *ter.ResultError
					require.ErrorAs(t, err, &result)
					require.Equal(t, ter.TefEXCEPTION, result.Code)
					require.Zero(t, fee)
				} else {
					// Known difference: rippled's int64 fee goes negative here,
					// while Go reads the same wrapped bits as an unsigned fee.
					require.NoError(t, err)
					require.Equal(t, tc.units*tc.baseFee, fee)
				}
			})
		}
	}

	for _, v11 := range []bool{false, true} {
		for _, cleanup := range []bool{false, true} {
			ids := [][32]byte{
				amendment.FeatureLendingProtocol,
				amendment.FeatureSingleAssetVault,
				amendment.FeatureMPTokensV1,
				amendment.FeatureFixCleanup3_1_3,
				amendment.FeatureFixCleanup3_2_0,
			}
			if v11 {
				ids = append(ids, amendment.FeatureLendingProtocolV1_1)
			}
			if cleanup {
				ids = append(ids, amendment.FeatureFixCleanup3_4_0)
			}
			rules := amendment.NewRules(ids)
			if rules.Enabled(amendment.FeatureLendingProtocol) != true {
				t.Fatalf("LendingProtocol must be enabled for v11=%t cleanup=%t", v11, cleanup)
			}
			if rules.Enabled(amendment.FeatureLendingProtocolV1_1) != v11 {
				t.Fatalf("LendingProtocolV1_1=%t, want %t", rules.Enabled(amendment.FeatureLendingProtocolV1_1), v11)
			}
			if rules.Enabled(amendment.FeatureFixCleanup3_4_0) != cleanup {
				t.Fatalf("fixCleanup3_4_0=%t, want %t", rules.Enabled(amendment.FeatureFixCleanup3_4_0), cleanup)
			}
			config := tx.EngineConfig{BaseFee: 10, Rules: rules}

			for _, drops := range []int64{0, -1} {
				pay := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(drops))
				feeView := tx.LedgerView(view)
				if cleanup {
					feeView = nil
				}
				if got, err := pay.CalculateBaseFee(feeView, config); err != nil || got != 10 {
					t.Errorf("v11=%t cleanup=%t amount=%d: fee=%d, want 10", v11, cleanup, drops, got)
				}
				if err := pay.Validate(); err == nil || !strings.Contains(err.Error(), "temBAD_AMOUNT") {
					t.Errorf("v11=%t cleanup=%t amount=%d: Validate()=%v, want temBAD_AMOUNT", v11, cleanup, drops, err)
				}
			}

			full := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(2000))
			full.Common.SetFlags(TfLoanFullPayment)
			if got, err := full.CalculateBaseFee(nil, config); err != nil || got != 10 {
				t.Errorf("v11=%t cleanup=%t full payment fee=%d, want 10", v11, cleanup, got)
			}
		}
	}

	loan, err := parseLoan(loanBytes)
	if err != nil {
		t.Fatal(err)
	}
	zeroRegularLoan := *loan
	zeroRegularLoan.PeriodicPayment = "0"
	zeroRegularBytes, err := serializeLoan(&zeroRegularLoan)
	if err != nil {
		t.Fatal(err)
	}
	view.data[keylet.LoanByID(loanID).Key] = zeroRegularBytes
	zeroRegularPay := NewLoanPay(ownerAddr, loanIDHex, tx.NewXRPAmount(1))
	zeroRegularCappedConfig := tx.EngineConfig{BaseFee: 10, Rules: amendment.NewRules([][32]byte{
		amendment.FeatureLendingProtocol,
		amendment.FeatureSingleAssetVault,
		amendment.FeatureMPTokensV1,
		amendment.FeatureFixCleanup3_1_3,
		amendment.FeatureFixCleanup3_2_0,
		amendment.FeatureFixCleanup3_4_0,
	})}
	fee, feeErr := sign.CalculateBaseFee(zeroRegularPay, view, zeroRegularCappedConfig)
	if fee != 20*10 || feeErr != nil {
		t.Errorf("zero regular payment with cleanup3.4 and cap: fee=%d err=%v, want %d and no error", fee, feeErr, 20*10)
	}
	fee, feeErr = sign.CalculateBaseFee(zeroRegularPay, view, cfg(false, true))
	if fee != 0 {
		t.Errorf("zero regular payment fee=%d, want 0 on calculation failure", fee)
	}
	resultErr, ok := ter.AsResultError(feeErr)
	if !ok || resultErr.Code != ter.TefEXCEPTION {
		t.Fatalf("zero regular payment error=%v, want tefEXCEPTION", feeErr)
	}
	view.data[keylet.LoanByID(loanID).Key] = loanBytes

	for _, due := range []uint32{0, 1000} {
		loan.NextPaymentDueDate = due
		loanBytes, err = serializeLoan(loan)
		if err != nil {
			t.Fatal(err)
		}
		view.data[keylet.LoanByID(loanID).Key] = loanBytes
		for _, cleanup := range []bool{false, true} {
			for _, now := range []uint32{0, 999, 1000, 1001} {
				config := cfg(true, true)
				if cleanup {
					config.Rules = amendment.NewRules([][32]byte{
						amendment.FeatureLendingProtocol,
						amendment.FeatureSingleAssetVault,
						amendment.FeatureMPTokensV1,
						amendment.FeatureFixCleanup3_1_3,
						amendment.FeatureFixCleanup3_2_0,
						amendment.FeatureFixCleanup3_4_0,
					})
				}
				config.ParentCloseTime = now
				want := uint64(200)
				if now > due || now == due && !cleanup {
					want = 10
				}
				if got, err := pay.CalculateBaseFee(view, config); err != nil || got != want {
					t.Errorf("cleanup=%t due=%d time=%d: fee=%d, want %d", cleanup, due, now, got, want)
				}
			}
		}
	}
}
