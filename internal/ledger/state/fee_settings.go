package state

import (
	"errors"
	"fmt"

	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/keylet"
	ledgerfields "github.com/LeJamon/go-xrpl/ledger/entry"
)

var ErrInvalidFeeSettings = errors.New("invalid FeeSettings field combination")

// FeeSettings represents the singleton fee settings ledger entry.
// This entry stores the current network fee configuration.
// Reference: rippled LedgerFormats.h and Fees.h
type FeeSettings struct {
	// Only native amounts supply drops. Issued amounts stay in the decoded
	// entry and leave the corresponding inherited fee unchanged.
	BaseFeeDrops          drops.XRPAmount // Base transaction fee in drops
	ReserveBaseDrops      drops.XRPAmount // Account reserve base in drops
	ReserveIncrementDrops drops.XRPAmount // Owner reserve increment in drops

	// Legacy fee fields (pre-XRPFees amendment)
	BaseFee           uint64 // Base fee (legacy)
	ReferenceFeeUnits uint32 // Reference fee units (legacy, typically 10)
	ReserveBase       uint32 // Reserve base in drops (legacy, fits in uint32 for old values)
	ReserveIncrement  uint32 // Reserve increment in drops (legacy)

	// XRPFeesMode includes issued amounts, even when no native fees are present.
	XRPFeesMode bool
	// Has*Drops indicates a native value, including explicit zero.
	HasBaseFeeDrops          bool
	HasReserveBaseDrops      bool
	HasReserveIncrementDrops bool
	HasBaseFee               bool
	HasReserveBase           bool
	HasReserveIncrement      bool

	// Tracking fields (not always present)
	PreviousTxnID     [32]byte
	PreviousTxnLgrSeq uint32

	feeFieldsPresent bool
	decoded          ledgerfields.FeeSettings
}

// ParseFeeSettings parses fee settings data from binary format
func ParseFeeSettings(data []byte) (*FeeSettings, error) {
	if len(data) < 4 {
		return nil, errors.New("fee settings data too short")
	}

	var decoded ledgerfields.FeeSettings
	if err := decoded.Decode(data); err != nil {
		return nil, fmt.Errorf("failed to decode FeeSettings: %w", err)
	}
	fee := &FeeSettings{
		decoded: decoded,
	}

	if decoded.HasBaseFee() {
		var err error
		fee.BaseFee, err = decoded.GetBaseFee()
		if err != nil {
			return nil, fmt.Errorf("failed to decode FeeSettings.BaseFee: %w", err)
		}
		fee.HasBaseFee = true
	}
	hasReferenceFeeUnits := decoded.HasReferenceFeeUnits()
	if hasReferenceFeeUnits {
		fee.ReferenceFeeUnits = decoded.ReferenceFeeUnits
	}
	if decoded.HasReserveBase() {
		fee.ReserveBase = decoded.ReserveBase
		fee.HasReserveBase = true
	}
	if decoded.HasReserveIncrement() {
		fee.ReserveIncrement = decoded.ReserveIncrement
		fee.HasReserveIncrement = true
	}
	for _, amount := range []struct {
		name    string
		present bool
		value   func() (ledgerfields.AmountValue, error)
		dst     *drops.XRPAmount
		native  *bool
	}{
		{"BaseFeeDrops", decoded.HasBaseFeeDrops(), decoded.GetBaseFeeDrops, &fee.BaseFeeDrops, &fee.HasBaseFeeDrops},
		{"ReserveBaseDrops", decoded.HasReserveBaseDrops(), decoded.GetReserveBaseDrops, &fee.ReserveBaseDrops, &fee.HasReserveBaseDrops},
		{"ReserveIncrementDrops", decoded.HasReserveIncrementDrops(), decoded.GetReserveIncrementDrops, &fee.ReserveIncrementDrops, &fee.HasReserveIncrementDrops},
	} {
		if !amount.present {
			continue
		}
		amountValue, err := amount.value()
		if err != nil {
			return nil, fmt.Errorf("failed to decode FeeSettings.%s: %w", amount.name, err)
		}
		decodedAmount, err := decodeLedgerAmount("FeeSettings."+amount.name, amountValue)
		if err != nil {
			return nil, err
		}
		if decodedAmount.IsNative() {
			*amount.dst = drops.XRPAmount(decodedAmount.Drops())
			*amount.native = true
		}
	}
	if decoded.HasPreviousTxnID() {
		var err error
		fee.PreviousTxnID, err = decoded.GetPreviousTxnID()
		if err != nil {
			return nil, fmt.Errorf("failed to decode FeeSettings.PreviousTxnID: %w", err)
		}
	}
	if decoded.HasPreviousTxnLgrSeq() {
		fee.PreviousTxnLgrSeq = decoded.PreviousTxnLgrSeq
	}
	modern := decoded.HasBaseFeeDrops() || decoded.HasReserveBaseDrops() || decoded.HasReserveIncrementDrops()
	legacy := fee.HasBaseFee || fee.HasReserveBase || fee.HasReserveIncrement
	if modern && legacy {
		return nil, fmt.Errorf("%w: FeeSettings mixes legacy and XRPFees fields", ErrInvalidFeeSettings)
	}
	fee.XRPFeesMode = modern
	fee.feeFieldsPresent = modern || legacy || hasReferenceFeeUnits

	return fee, nil
}

// SetFeeAmounts replaces the entire modern schedule, including any previously issued amounts.
func (f *FeeSettings) SetFeeAmounts(base, reserve, increment Amount) {
	f.XRPFeesMode = true
	f.feeFieldsPresent = true
	f.decoded.SetBaseFeeDrops(base.BinaryValue())
	f.decoded.SetReserveBaseDrops(reserve.BinaryValue())
	f.decoded.SetReserveIncrementDrops(increment.BinaryValue())
	f.BaseFeeDrops, f.HasBaseFeeDrops = drops.XRPAmount(base.Drops()), base.IsNative()
	f.ReserveBaseDrops, f.HasReserveBaseDrops = drops.XRPAmount(reserve.Drops()), reserve.IsNative()
	f.ReserveIncrementDrops, f.HasReserveIncrementDrops = drops.XRPAmount(increment.Drops()), increment.IsNative()
	f.HasBaseFee, f.HasReserveBase, f.HasReserveIncrement = false, false, false
}

// HasNonNativeFees reports whether any stored amount needs an inherited native value.
func (f *FeeSettings) HasNonNativeFees() bool {
	return f != nil && f.XRPFeesMode && (f.decoded.HasBaseFeeDrops() && !f.HasBaseFeeDrops ||
		f.decoded.HasReserveBaseDrops() && !f.HasReserveBaseDrops ||
		f.decoded.HasReserveIncrementDrops() && !f.HasReserveIncrementDrops)
}

// SerializeFeeSettings preserves issued amounts and emits explicit zeros for native updates.
func SerializeFeeSettings(fee *FeeSettings) ([]byte, error) {
	// sfFlags is a soeREQUIRED common field (LedgerFormats.cpp commonFields), so
	// rippled serializes it on every entry — present at its default 0 from the
	// SLE template. The genesis FeeSettings (genesis.go) already emits Flags=0;
	// the runtime serializer (SetFee re-serialization) must match or the
	// post-fee-vote FeeSettings state diverges (account_hash fork).
	entry := fee.decoded
	if !entry.HasFlags() {
		entry.SetFlagsValue(0)
	}

	if fee.XRPFeesMode {
		if !fee.feeFieldsPresent || fee.HasBaseFeeDrops {
			entry.SetBaseFeeDrops(fee.BaseFeeDrops.String())
		}
		if !fee.feeFieldsPresent || fee.HasReserveBaseDrops {
			entry.SetReserveBaseDrops(fee.ReserveBaseDrops.String())
		}
		if !fee.feeFieldsPresent || fee.HasReserveIncrementDrops {
			entry.SetReserveIncrementDrops(fee.ReserveIncrementDrops.String())
		}
		entry.ClearBaseFee()
		entry.ClearReferenceFeeUnits()
		entry.ClearReserveBase()
		entry.ClearReserveIncrement()
	} else {
		entry.SetBaseFeeValue(fee.BaseFee)
		entry.SetReferenceFeeUnitsValue(fee.ReferenceFeeUnits)
		entry.SetReserveBaseValue(fee.ReserveBase)
		entry.SetReserveIncrementValue(fee.ReserveIncrement)
		entry.ClearBaseFeeDrops()
		entry.ClearReserveBaseDrops()
		entry.ClearReserveIncrementDrops()
	}

	var zeroHash [32]byte
	previousTxnIDUnchanged := false
	if entry.HasPreviousTxnID() {
		original, err := entry.GetPreviousTxnID()
		if err != nil {
			return nil, fmt.Errorf("failed to decode FeeSettings.PreviousTxnID: %w", err)
		}
		previousTxnIDUnchanged = original == fee.PreviousTxnID
	}
	if fee.PreviousTxnID != zeroHash || previousTxnIDUnchanged {
		entry.SetPreviousTxnIDValue(fee.PreviousTxnID)
	} else {
		entry.ClearPreviousTxnID()
	}
	previousTxnLgrSeqUnchanged := entry.HasPreviousTxnLgrSeq() && entry.PreviousTxnLgrSeq == fee.PreviousTxnLgrSeq
	if fee.PreviousTxnLgrSeq != 0 || previousTxnLgrSeqUnchanged {
		entry.SetPreviousTxnLgrSeqValue(fee.PreviousTxnLgrSeq)
	} else {
		entry.ClearPreviousTxnLgrSeq()
	}

	data, err := entry.Encode()
	if err != nil {
		return nil, fmt.Errorf("failed to encode FeeSettings: %w", err)
	}
	return data, nil
}

func (f *FeeSettings) HasSmartEscrowFees() bool {
	return f != nil && (f.decoded.HasGasLimit() || f.decoded.HasBytecodeSizeLimit() || f.decoded.HasGasPrice())
}

func (f *FeeSettings) smartEscrowFees() drops.SmartEscrowFees {
	fees := drops.DefaultSmartEscrowFees()
	entry := &f.decoded
	if entry.HasGasLimit() {
		fees.GasLimit = entry.GasLimit
	}
	if entry.HasBytecodeSizeLimit() {
		fees.BytecodeSizeLimit = entry.BytecodeSizeLimit
	}
	if entry.HasGasPrice() {
		fees.GasPrice = entry.GasPrice
	}
	return fees
}

func (f *FeeSettings) SetSmartEscrowFees(fees drops.SmartEscrowFees) {
	f.decoded.SetGasLimit(fees.GasLimit)
	f.decoded.SetBytecodeSizeLimit(fees.BytecodeSizeLimit)
	f.decoded.SetGasPrice(fees.GasPrice)
}

// GetBaseFee returns the base transaction fee in drops.
func (f *FeeSettings) GetBaseFee() drops.XRPAmount {
	if f.XRPFeesMode {
		return f.BaseFeeDrops
	}
	return drops.XRPAmount(f.BaseFee)
}

// GetReserveBase returns the account reserve base in drops.
func (f *FeeSettings) GetReserveBase() drops.XRPAmount {
	if f.XRPFeesMode {
		return f.ReserveBaseDrops
	}
	return drops.XRPAmount(f.ReserveBase)
}

// GetReserveIncrement returns the owner reserve increment in drops.
func (f *FeeSettings) GetReserveIncrement() drops.XRPAmount {
	if f.XRPFeesMode {
		return f.ReserveIncrementDrops
	}
	return drops.XRPAmount(f.ReserveIncrement)
}

// FeesForView returns the view's effective schedule, including inherited reserve fields.
func FeesForView(view ReadOnlyLedgerView) (drops.Fees, error) {
	if v, ok := view.(interface{ Fees() drops.Fees }); ok {
		return v.Fees(), nil
	}
	data, err := view.Read(keylet.Fees())
	if err != nil {
		return drops.Fees{}, err
	}
	fees := drops.DefaultFees()
	if data == nil {
		return fees, nil
	}
	settings, err := ParseFeeSettings(data)
	if err != nil {
		return drops.Fees{}, err
	}
	return settings.ApplyTo(fees), nil
}

// ApplyTo updates the inherited schedule with the fields present in the ledger entry.
func (f *FeeSettings) ApplyTo(fees drops.Fees) drops.Fees {
	if f == nil {
		return fees
	}
	if f.HasSmartEscrowFees() {
		fees.SmartEscrow = f.smartEscrowFees()
		fees.SmartEscrowSet = true
	} else if fees.SmartEscrowSet || fees.SmartEscrow != (drops.SmartEscrowFees{}) {
		// An omitted extension field resolves to the protocol default; it does
		// not inherit a prior custom schedule.
		fees.SmartEscrow = drops.DefaultSmartEscrowFees()
		fees.SmartEscrowSet = false
	}
	if f.HasBaseFeeDrops {
		fees.Base = f.BaseFeeDrops
	}
	if f.HasReserveBaseDrops {
		fees.Reserve = f.ReserveBaseDrops
	}
	if f.HasReserveIncrementDrops {
		fees.Increment = f.ReserveIncrementDrops
	}
	if f.HasBaseFee {
		fees.Base = drops.XRPAmount(f.BaseFee)
	}
	if f.HasReserveBase {
		fees.Reserve = drops.XRPAmount(f.ReserveBase)
	}
	if f.HasReserveIncrement {
		fees.Increment = drops.XRPAmount(f.ReserveIncrement)
	}
	return fees
}

// Fees resolves the active modern or legacy fields. The Go zero value uses the
// network defaults; parsed entries preserve explicitly serialized zero fees.
func (f *FeeSettings) Fees() drops.Fees {
	fees := drops.DefaultFees()
	if f.HasNonNativeFees() {
		return f.ApplyTo(fees)
	}
	if f.feeFieldsPresent || f.XRPFeesMode || f.BaseFee != 0 || f.ReferenceFeeUnits != 0 || f.ReserveBase != 0 || f.ReserveIncrement != 0 {
		fees.Base, fees.Reserve, fees.Increment = f.GetBaseFee(), f.GetReserveBase(), f.GetReserveIncrement()
	}
	if f.HasSmartEscrowFees() {
		fees.SmartEscrow = f.smartEscrowFees()
		fees.SmartEscrowSet = true
	}
	return fees
}

// IsUsingModernFees returns true if the entry encodes the post-XRPFees field
// set. Authoritative source is XRPFeesMode (set at Parse and at Apply time).
func (f *FeeSettings) IsUsingModernFees() bool {
	return f.XRPFeesMode
}
