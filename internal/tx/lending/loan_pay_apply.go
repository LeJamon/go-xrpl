package lending

import (
	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/lending/lmath"
	"github.com/LeJamon/go-xrpl/internal/tx/mptutil"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/internal/tx/vault"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// paymentType maps the LoanPay flags to the amortization payment path.
func (l *LoanPay) paymentType() lmath.LoanPaymentType {
	switch {
	case l.GetFlags()&TfLoanLatePayment != 0:
		return lmath.PaymentLate
	case l.GetFlags()&TfLoanFullPayment != 0:
		return lmath.PaymentFull
	case l.GetFlags()&TfLoanOverpayment != 0:
		return lmath.PaymentOverpayment
	default:
		return lmath.PaymentRegular
	}
}

// loanToAccount marshals a Loan entry into the amortization LoanAccount.
func loanToAccount(loan *loanData, rules *amendment.Rules) *lmath.LoanAccount {
	number := func(value string) lmath.N { return lendNumForRules(value, rules) }
	return &lmath.LoanAccount{
		PrincipalOutstanding:     number(loan.PrincipalOutstanding),
		TotalValueOutstanding:    number(loan.TotalValueOutstanding),
		ManagementFeeOutstanding: number(loan.ManagementFeeOutstanding),
		PeriodicPayment:          number(loan.PeriodicPayment),
		PaymentRemaining:         loan.PaymentRemaining,
		PrevPaymentDueDate:       loan.PreviousPaymentDueDate,
		NextPaymentDueDate:       loan.NextPaymentDueDate,
		StartDate:                loan.StartDate,
		PaymentInterval:          loan.PaymentInterval,
		LoanScale:                int(loan.LoanScale),
		InterestRate:             loan.InterestRate,
		LateInterestRate:         loan.LateInterestRate,
		CloseInterestRate:        loan.CloseInterestRate,
		OverpaymentInterestRate:  loan.OverpaymentInterestRate,
		OverpaymentFee:           loan.OverpaymentFee,
		LoanServiceFee:           number(loan.LoanServiceFee),
		LatePaymentFee:           number(loan.LatePaymentFee),
		ClosePaymentFee:          number(loan.ClosePaymentFee),
		HasOverpaymentFlag:       loan.Flags&LsfLoanOverpayment != 0,
	}
}

// accountToLoan writes the mutated LoanAccount back onto the Loan entry.
func accountToLoan(loan *loanData, acc *lmath.LoanAccount) {
	loan.PrincipalOutstanding = numStr(acc.PrincipalOutstanding)
	loan.TotalValueOutstanding = numStr(acc.TotalValueOutstanding)
	loan.ManagementFeeOutstanding = numStr(acc.ManagementFeeOutstanding)
	loan.PeriodicPayment = numStr(acc.PeriodicPayment)
	loan.PaymentRemaining = acc.PaymentRemaining
	loan.PreviousPaymentDueDate = acc.PrevPaymentDueDate
	loan.NextPaymentDueDate = acc.NextPaymentDueDate
}

// CalculateBaseFee estimates the number of combined payments and charges one base
// fee per loanPaymentsPerFeeIncrement (5). With fixCleanup3_1_3 the estimate is
// capped: the payment handler never processes more than
// loanMaximumPaymentsPerTransaction payments, so the fee never exceeds
// loanMaximumPaymentsPerTransaction / loanPaymentsPerFeeIncrement increments.
func (l *LoanPay) CalculateBaseFee(view tx.ReadOnlyLedgerView, config tx.EngineConfig) (uint64, error) {
	number := func(value string) lmath.N { return lendNumForRules(value, config.RequireRules()) }
	normal, err := sign.CalculateDefaultBaseFee(l, config)
	if err != nil {
		return 0, err
	}
	if config.RequireRules().Enabled(amendment.FeatureFixCleanup3_4_0) && l.Amount.Signum() <= 0 {
		return normal, nil
	}
	if l.GetFlags()&(TfLoanFullPayment|TfLoanLatePayment) != 0 {
		return normal, nil
	}
	loanID, ok := hashBytes(l.LoanID)
	if !ok || loanID == [32]byte{} {
		return normal, nil
	}
	loan, err := readLoan(view, keylet.LoanByID(loanID))
	if err != nil {
		return 0, ter.Errorf(ter.TefEXCEPTION, "base fee loan read failed: %v", err)
	}
	if loan == nil {
		return normal, nil
	}
	if loan.PaymentRemaining <= protocol.LoanPaymentsPerFeeIncrement {
		return normal, nil
	}
	if lmath.IsPaymentLate(
		config.ParentCloseTime,
		loan.NextPaymentDueDate,
		config.RequireRules().Enabled(amendment.FeatureFixCleanup3_4_0),
	) {
		return normal, nil
	}
	b, berr := readLoanBroker(view, keylet.LoanBrokerByID(loan.LoanBrokerID))
	if berr != nil {
		return 0, ter.Errorf(ter.TefEXCEPTION, "base fee loan broker read failed: %v", berr)
	}
	if b == nil {
		return normal, nil
	}
	vinfo, verr := vault.ReadVaultInfo(view, keylet.VaultByID(b.VaultID))
	if verr != nil {
		return 0, ter.Errorf(ter.TefEXCEPTION, "base fee vault read failed: %v", verr)
	}
	if vinfo == nil {
		return normal, nil
	}
	if !amountAssetMatches(l.Amount, vinfo.Asset) {
		return normal, nil
	}
	mAsset := mathAsset(vinfo.Asset)
	scale := int(loan.LoanScale)
	regular := lmath.RoundAssetUpward(mAsset, number(loan.PeriodicPayment), scale).Add(number(loan.LoanServiceFee))
	// Post-fixCleanup3_1_3: cap the estimate at the maximum number of payments the
	// handler will process, so a large Amount does not inflate the fee unboundedly.
	if config.RequireRules().Enabled(amendment.FeatureFixCleanup3_1_3) {
		threshold := regular.Mul(lmath.FromInt(int64(protocol.LoanMaximumPaymentsPerTransaction)))
		if amountToLendNumForRules(l.Amount, config.RequireRules()).Cmp(threshold) >= 0 {
			maxFeeIncrements := protocol.LoanMaximumPaymentsPerTransaction / protocol.LoanPaymentsPerFeeIncrement
			return sign.MulFeeDrops(uint64(maxFeeIncrements), normal, config.Rules)
		}
	}
	mode := state.RoundDownward
	if l.GetFlags()&TfLoanOverpayment != 0 {
		mode = state.RoundUpward
	}
	est := amountToLendNumForRules(l.Amount, config.RequireRules()).DivRounded(regular, mode).ToInt64WithMode(mode)
	if est < 0 {
		est = 0
	}
	feeIncrements := (est + protocol.LoanPaymentsPerFeeIncrement - 1) / protocol.LoanPaymentsPerFeeIncrement
	if feeIncrements < 1 {
		feeIncrements = 1
	}
	return sign.MulFeeDrops(uint64(feeIncrements), normal, config.Rules)
}

func (l *LoanPay) Preclaim(view tx.ReadOnlyLedgerView, config tx.EngineConfig) ter.Result {
	number := func(value string) lmath.N { return lendNumForRules(value, config.RequireRules()) }
	accountID, err := state.DecodeAccountID(l.Account)
	if err != nil {
		return ter.TemBAD_SRC_ACCOUNT
	}
	loanID, ok := hashBytes(l.LoanID)
	if !ok {
		return ter.TemMALFORMED
	}
	loan, lerr := readLoan(view, keylet.LoanByID(loanID))
	if lerr != nil {
		return ter.TefINTERNAL
	}
	if loan == nil {
		return ter.TecNO_ENTRY
	}
	if loan.Borrower != accountID {
		return ter.TecNO_PERMISSION
	}
	if l.GetFlags()&TfLoanOverpayment != 0 && loan.Flags&LsfLoanOverpayment == 0 {
		if config.RequireRules().Enabled(amendment.FeatureFixCleanup3_1_3) {
			return ter.TecNO_PERMISSION
		}
		return ter.TemINVALID_FLAG
	}
	if loan.PaymentRemaining == 0 || number(loan.PrincipalOutstanding).IsZero() {
		return ter.TecKILLED
	}
	b, berr := readLoanBroker(view, keylet.LoanBrokerByID(loan.LoanBrokerID))
	if berr != nil || b == nil {
		return ter.TefBAD_LEDGER
	}
	vinfo, verr := vault.ReadVaultInfo(view, keylet.VaultByID(b.VaultID))
	if verr != nil || vinfo == nil {
		return ter.TefBAD_LEDGER
	}
	asset := vinfo.Asset
	if !amountAssetMatches(l.Amount, asset) {
		return ter.TecWRONG_ASSET
	}
	if r := mptutil.CheckFrozen(view, accountID, asset); r != ter.TesSUCCESS {
		return r
	}
	if r := mptutil.CheckDeepFrozen(view, vinfo.Account, asset); r != ter.TesSUCCESS {
		return r
	}
	if r := mptutil.RequireAssetAuthAt(view, asset, accountID, mptutil.LegacyAuth, config.ParentCloseTime); r != ter.TesSUCCESS {
		return r
	}
	holds, herr := vault.AccountHoldsFull(view, config, accountID, asset)
	if herr != nil {
		return ter.TefINTERNAL
	}
	if toLargeForRules(holds, config.RequireRules()).Cmp(amountToLendNumForRules(l.Amount, config.RequireRules())) < 0 {
		return ter.TecINSUFFICIENT_FUNDS
	}
	return ter.TesSUCCESS
}

func (l *LoanPay) Apply(ctx *tx.ApplyContext) ter.Result {
	number := func(value string) lmath.N { return lendNumForRules(value, ctx.Rules()) }
	accountID := ctx.AccountID
	loanID, ok := hashBytes(l.LoanID)
	if !ok {
		return ter.TefINTERNAL
	}
	loanKey := keylet.LoanByID(loanID)
	loan, lerr := readLoan(ctx.View, loanKey)
	if lerr != nil || loan == nil {
		return ter.TefBAD_LEDGER
	}
	brokerKey := keylet.LoanBrokerByID(loan.LoanBrokerID)
	b, berr := readLoanBroker(ctx.View, brokerKey)
	if berr != nil || b == nil {
		return ter.TefBAD_LEDGER
	}
	vaultKey := keylet.VaultByID(b.VaultID)
	vinfo, verr := vault.ReadVaultLending(ctx.View, vaultKey)
	if verr != nil || vinfo == nil {
		return ter.TefBAD_LEDGER
	}
	asset := vinfo.Asset
	mAsset := mathAsset(asset)
	integral := mAsset.Integral
	loanScale := int(loan.LoanScale)
	fixedPrecision := vinfo.FixedPrecision()
	vaultScale := vault.VaultScaleForLending(vinfo, ctx.Rules())

	// Where the broker's fee goes: to the owner while cover is above the minimum,
	// otherwise back into the first-loss cover pool.
	var minCover lmath.N
	if ctx.Rules().FixCleanup3_2_0Enabled() {
		minCover = minimumBrokerCoverForVault(number(b.DebtTotal), b.CoverRateMinimum, vinfo, ctx.Rules())
	} else {
		minCover = brokerCoverRateAtScale(number(b.DebtTotal), b.CoverRateMinimum, loanScale, integral)
	}
	sendFeeToOwner := number(b.CoverAvailable).Cmp(minCover) >= 0 &&
		mptutil.CheckDeepFrozen(ctx.View, b.Owner, asset) == ter.TesSUCCESS &&
		mptutil.RequireAssetAuthAt(ctx.View, asset, b.Owner, mptutil.StrongAuth, ctx.Config.ParentCloseTime) == ter.TesSUCCESS
	brokerPayee := b.Account
	if sendFeeToOwner {
		brokerPayee = b.Owner
	} else if r := mptutil.CheckDeepFrozen(ctx.View, brokerPayee, asset); r != ter.TesSUCCESS {
		return r
	}

	// Reverse any impairment before applying the payment.
	wasImpaired := loan.Flags&LsfLoanImpaired != 0
	var lossReversed lmath.N
	if wasImpaired {
		lossReversed = loanVaultExposureForRules(vinfo, loan, ctx.Rules())
		if r := reverseImpairment(ctx, loan, vinfo, vaultScale); r != ter.TesSUCCESS {
			return r
		}
	}
	scheduledInterestBefore := lmath.NumScaled(0, 0, lendingNumberScale(ctx.Rules()))
	if fixedPrecision {
		scheduledInterestBefore = number(loan.TotalValueOutstanding).
			Sub(number(loan.PrincipalOutstanding)).
			Sub(number(loan.ManagementFeeOutstanding))
	}

	acc := loanToAccount(loan, ctx.Rules())
	parts, t := lmath.LoanMakePayment(
		mAsset,
		ctx.Config.ParentCloseTime,
		acc,
		uint32(b.ManagementFeeRate),
		amountToLendNumForRules(l.Amount, ctx.Rules()),
		l.paymentType(),
		ctx.Rules().Enabled(amendment.FeatureFixCleanup3_1_3),
		ctx.Rules().FixCleanup3_2_0Enabled(),
		ctx.Rules().Enabled(amendment.FeatureFixCleanup3_4_0),
	)
	if t != ter.TesSUCCESS {
		return t
	}
	accountToLoan(loan, acc)
	scheduledInterestDelta := lmath.NumScaled(0, 0, lendingNumberScale(ctx.Rules()))
	if fixedPrecision {
		scheduledInterestAfter := number(loan.TotalValueOutstanding).
			Sub(number(loan.PrincipalOutstanding)).
			Sub(number(loan.ManagementFeeOutstanding))
		scheduledInterestDelta = scheduledInterestAfter.Sub(scheduledInterestBefore)
	}
	associateLoanAsset(loan, integral, ctx.Rules())
	if r := updateLoan(ctx, loanKey, loan); r != ter.TesSUCCESS {
		return r
	}

	// Vault + broker accounting.
	accountingDeltas := loanPaymentDeltas(vinfo, parts)
	rawToVault := parts.PrincipalPaid.Add(parts.InterestPaid)
	toVaultRounded := rawToVault
	if fixedPrecision {
		toVaultRounded = vault.CreditToPosteriorVaultScale(vinfo, rawToVault, ctx.Rules())
	} else {
		toVaultRounded = lmath.RoundAssetDownward(mAsset, rawToVault, vaultScale)
	}
	if fixedPrecision && toVaultRounded.Signum() == 0 && loan.PaymentRemaining != 0 {
		return ter.TecPRECISION_LOSS
	}
	toBroker := parts.FeePaid
	if fixedPrecision && !sendFeeToOwner {
		toBroker = creditToPosteriorBrokerCoverScale(vinfo, b, parts.FeePaid, ctx.Rules())
	}

	adjustBrokerDebtTotalForVault(b, vinfo, accountingDeltas.debtTotal.Negate(), vaultScale, ctx.Rules())
	if !sendFeeToOwner {
		b.CoverAvailable = numStr(number(b.CoverAvailable).Add(toBroker))
	}
	associateBrokerAsset(b, integral, ctx.Rules())
	if r := updateBroker(ctx, brokerKey, b); r != ter.TesSUCCESS {
		return r
	}

	if fixedPrecision {
		lossDelta := lmath.NumScaled(0, 0, lendingNumberScale(ctx.Rules()))
		if wasImpaired {
			lossDelta = lossReversed.Negate()
		}
		if r := vault.UpdateVaultFixedBalances(
			ctx,
			vaultKey,
			toVaultRounded,
			parts.PrincipalPaid.Negate(),
			lossDelta,
			scheduledInterestDelta,
		); r != ter.TesSUCCESS {
			return r
		}
	} else {
		if r := creditLoanPayment(vinfo, toVaultRounded, accountingDeltas.assetsTotal, ctx.Rules()); r != ter.TesSUCCESS {
			return r
		}
		if r := vault.UpdateVaultTotals(ctx, vaultKey, vinfo.AssetsTotal, vinfo.AssetsAvailable, vinfo.LossUnrealized); r != ter.TesSUCCESS {
			return r
		}
	}

	// Auth + holdings for the receivers, then move the funds.
	if toVaultRounded.Signum() != 0 {
		if !ctx.Rules().Enabled(amendment.FeatureFixCleanup3_4_0) {
			if r := mptutil.RequireAssetAuthAt(ctx.View, asset, vinfo.Account, mptutil.StrongAuth, ctx.Config.ParentCloseTime); r != ter.TesSUCCESS {
				return r
			}
		}
	}
	if toBroker.Signum() != 0 {
		if brokerPayee == accountID {
			if _, r := vault.AddEmptyHolding(ctx, brokerPayee, asset, ctx.Account.Balance); r != ter.TesSUCCESS && r != ter.TecDUPLICATE {
				return r
			}
		}
		if !ctx.Rules().Enabled(amendment.FeatureFixCleanup3_4_0) {
			if r := mptutil.RequireAssetAuthAt(ctx.View, asset, brokerPayee, mptutil.StrongAuth, ctx.Config.ParentCloseTime); r != ter.TesSUCCESS {
				return r
			}
		}
	}
	if r := vault.SendAssets(ctx, accountID, asset, []vault.AssetPayment{
		{Account: vinfo.Account, Amount: toVaultRounded},
		{Account: brokerPayee, Amount: toBroker},
	}); r != ter.TesSUCCESS {
		return r
	}
	ctx.SyncSenderOwnerCount()
	return ter.TesSUCCESS
}

func creditLoanPayment(v *vault.VaultLending, paid, totalDelta lmath.N, rules *amendment.Rules) ter.Result {
	availableBefore := lendNumForRules(v.AssetsAvailable, rules)
	totalBefore := lendNumForRules(v.AssetsTotal, rules)
	credited := *v
	credited.AssetsAvailable = numStr(availableBefore.Add(paid))
	credited.AssetsTotal = numStr(totalBefore.Add(totalDelta))
	if r := associateVaultAsset(&credited, rules); r != ter.TesSUCCESS {
		return r
	}
	availableAfter := lendNumForRules(credited.AssetsAvailable, rules)
	totalAfter := lendNumForRules(credited.AssetsTotal, rules)
	totalUnchanged := totalAfter.Equal(totalBefore)

	switch {
	case availableAfter.Equal(availableBefore), !totalDelta.IsZero() && totalUnchanged:
		return ter.TecPRECISION_LOSS
	case totalDelta.IsZero() && !totalUnchanged, availableAfter.Cmp(totalAfter) > 0:
		return ter.TecINTERNAL
	}

	*v = credited
	return ter.TesSUCCESS
}

// reverseImpairment clears an impaired loan's unrealized loss from the vault and
// clears the flag, restoring the normal payment schedule (rippled unimpairLoan,
// invoked at the top of LoanPay::doApply).
func reverseImpairment(ctx *tx.ApplyContext, loan *loanData, v *vault.VaultLending, vaultScale int) ter.Result {
	asset := mathAsset(v.Asset)
	loss := loanVaultExposureForRules(v, loan, ctx.Rules())
	if lendNumForRules(v.LossUnrealized, ctx.Rules()).Cmp(loss) < 0 {
		return ter.TefBAD_LEDGER
	}
	newLoss := lendNumForRules(v.LossUnrealized, ctx.Rules()).Sub(loss)
	if !v.FixedPrecision() {
		newLoss = lmath.AdjustImprecise(asset, lendNumForRules(v.LossUnrealized, ctx.Rules()), loss.Negate(), vaultScale)
	}
	v.LossUnrealized = numStr(newLoss)
	loan.Flags &^= LsfLoanImpaired
	if !ctx.Rules().Enabled(amendment.FeatureFixCleanup3_4_0) {
		prev := loan.PreviousPaymentDueDate
		if loan.StartDate > prev {
			prev = loan.StartDate
		}
		normalDue := prev + loan.PaymentInterval
		if !lmath.IsPaymentLate(ctx.Config.ParentCloseTime, normalDue, false) {
			loan.NextPaymentDueDate = normalDue
		} else {
			loan.NextPaymentDueDate = ctx.Config.ParentCloseTime + loan.PaymentInterval
		}
	}
	return ter.TesSUCCESS
}
