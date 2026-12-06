package config

import (
	"fmt"
	"math"

	"github.com/LeJamon/go-xrpl/drops"
)

// VotingConfig represents the [voting] section: the fee/reserve values
// this validator votes toward on flag ledgers. The Set fields distinguish an
// omitted value from an explicitly configured zero.
type VotingConfig struct {
	GasLimit          *int64 `toml:"gas_limit" mapstructure:"gas_limit"`
	BytecodeSizeLimit *int64 `toml:"bytecode_size_limit" mapstructure:"bytecode_size_limit"`
	GasPrice          *int64 `toml:"gas_price" mapstructure:"gas_price"`
	ReferenceFee      int    `toml:"reference_fee" mapstructure:"reference_fee"`
	AccountReserve    int    `toml:"account_reserve" mapstructure:"account_reserve"`
	OwnerReserve      int    `toml:"owner_reserve" mapstructure:"owner_reserve"`
	ReferenceFeeSet   bool   `toml:"-" mapstructure:"-"`
	AccountReserveSet bool   `toml:"-" mapstructure:"-"`
	OwnerReserveSet   bool   `toml:"-" mapstructure:"-"`
}

// Validate performs validation on the voting configuration
func (v *VotingConfig) Validate() error {
	if err := validateVotingValue("reference_fee", v.ReferenceFee, uint64(drops.MaxDrops)); err != nil {
		return err
	}
	if err := validateVotingValue("account_reserve", v.AccountReserve, math.MaxUint32); err != nil {
		return err
	}
	return validateVotingValue("owner_reserve", v.OwnerReserve, math.MaxUint32)
}

// SmartEscrowVotes returns the valid SmartEscrow preferences configured by the
// operator. An omitted or out-of-range value is left out so the caller can
// retain the protocol default or inherited schedule.
func (v VotingConfig) SmartEscrowVotes() drops.SmartEscrowVotes {
	return drops.SmartEscrowVotes{
		GasLimit:          optionalVotingUint32(v.GasLimit, 0, drops.MaxGasLimit),
		BytecodeSizeLimit: optionalVotingUint32(v.BytecodeSizeLimit, 0, drops.MaxBytecodeSizeLimit),
		GasPrice:          optionalVotingUint32(v.GasPrice, 1, math.MaxUint32),
	}
}

func optionalVotingUint32(value *int64, lower, upper int64) *uint32 {
	if value == nil || *value < lower || *value > upper {
		return nil
	}
	converted := uint32(*value)
	return &converted
}

func validateVotingValue(name string, value int, max uint64) error {
	if err := validateNonNegative(name, value); err != nil {
		return err
	}
	if uint64(value) > max {
		return fmt.Errorf("%s must be at most %d, got %d", name, max, value)
	}
	return nil
}
