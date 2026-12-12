package drops

// SmartEscrowVotes records a validator's optional preferences, including explicit zero limits.
type SmartEscrowVotes struct {
	GasLimit, BytecodeSizeLimit, GasPrice *uint32
}

// WithDefaults replaces omitted preferences with the protocol defaults.
func (v SmartEscrowVotes) WithDefaults() SmartEscrowFees {
	fees := DefaultSmartEscrowFees()
	if v.GasLimit != nil {
		fees.GasLimit = *v.GasLimit
	}
	if v.BytecodeSizeLimit != nil {
		fees.BytecodeSizeLimit = *v.BytecodeSizeLimit
	}
	if v.GasPrice != nil {
		fees.GasPrice = *v.GasPrice
	}
	return fees
}

// SmartEscrowFees are the ledger-voted gas and bytecode limits. GasPrice is
// expressed in millionths of a drop per gas unit.
type SmartEscrowFees struct {
	GasLimit          uint32
	BytecodeSizeLimit uint32
	GasPrice          uint32
}

// Protocol bounds and defaults for SmartEscrow fee voting.
const (
	MaxGasLimit              = 2_000_000
	MaxBytecodeSizeLimit     = 200_000
	DefaultGasLimit          = 1_000_000
	DefaultBytecodeSizeLimit = 100_000
	DefaultGasPrice          = 1_000_000
)

// DefaultSmartEscrowFees returns the schedule set on amendment activation.
func DefaultSmartEscrowFees() SmartEscrowFees {
	return SmartEscrowFees{GasLimit: DefaultGasLimit, BytecodeSizeLimit: DefaultBytecodeSizeLimit, GasPrice: DefaultGasPrice}
}

// EffectiveSmartEscrowFees supplies defaults for ledgers preceding activation.
// SmartEscrowSet keeps an explicitly voted all-zero schedule distinct from an
// entry that predates SmartEscrow and has no extension fields.
func (f Fees) EffectiveSmartEscrowFees() SmartEscrowFees {
	if !f.SmartEscrowSet && f.SmartEscrow == (SmartEscrowFees{}) {
		return DefaultSmartEscrowFees()
	}
	return f.SmartEscrow
}

// Fees reflects the fee and reserve settings in effect for a ledger. The values
// are fixed for every transaction applied to a given ledger and change only
// between ledgers:
//   - Base is the reference transaction cost (the base fee), in drops.
//   - Reserve is the base account reserve, in drops.
//   - Increment is the reserve charged per owned object, in drops.
type Fees struct {
	SmartEscrow    SmartEscrowFees
	SmartEscrowSet bool
	Base           XRPAmount
	Reserve        XRPAmount
	Increment      XRPAmount
}

const (
	// DefaultBaseFee is the network default transaction fee in drops.
	DefaultBaseFee XRPAmount = 10
	// DefaultReserveBase is the network default account reserve in drops.
	DefaultReserveBase XRPAmount = 10_000_000
	// DefaultReserveIncrement is the network default owner reserve in drops.
	DefaultReserveIncrement XRPAmount = 2_000_000
)

// DefaultFees returns the fee schedule used when a ledger has no readable
// FeeSettings entry.
func DefaultFees() Fees {
	return Fees{
		Base:      DefaultBaseFee,
		Reserve:   DefaultReserveBase,
		Increment: DefaultReserveIncrement,
	}
}

// AccountReserve returns the total reserve an account must hold to own
// ownerSize objects: the base reserve plus ownerSize reserve increments.
func (f *Fees) AccountReserve(ownerSize int64) XRPAmount {
	return f.Reserve + f.Increment.Mul(ownerSize)
}
