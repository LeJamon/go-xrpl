package node

import (
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/stretchr/testify/require"
)

func TestConfiguredLedgerLoadFees(t *testing.T) {
	feeDefault := 19
	fees := configuredLedgerLoadFees(&config.Config{
		Voting: config.VotingConfig{
			ReferenceFee:   17,
			AccountReserve: 23_000_000,
			OwnerReserve:   4_000_000,
		},
		FeeDefault: &feeDefault,
	})

	require.Equal(t, drops.Fees{
		Base:      19,
		Reserve:   23_000_000,
		Increment: 4_000_000,
	}, fees)

	zero := configuredLedgerLoadFees(&config.Config{
		Voting: config.VotingConfig{
			ReferenceFeeSet:   true,
			AccountReserveSet: true,
			OwnerReserveSet:   true,
		},
	})
	require.Equal(t, drops.Fees{}, zero)
}

func TestApplyGenesisVotingSmartEscrowFees(t *testing.T) {
	gasLimit := int64(0)
	gasPrice := int64(7)
	dst := genesis.DefaultConfig()
	dst.Amendments = append(dst.Amendments, amendment.FeatureSmartEscrow)
	applyGenesisVotingSmartEscrowFees(&dst, nil, config.VotingConfig{
		GasLimit: &gasLimit,
		GasPrice: &gasPrice,
	})
	require.Equal(t, uint32(0), dst.Fees.SmartEscrow.GasLimit)
	require.Equal(t, uint32(drops.DefaultBytecodeSizeLimit), dst.Fees.SmartEscrow.BytecodeSizeLimit)
	require.Equal(t, uint32(7), dst.Fees.SmartEscrow.GasPrice)

	jsonLimit := uint32(1234)
	mixed := &config.GenesisConfig{
		SmartEscrowVotes: drops.SmartEscrowVotes{GasLimit: &jsonLimit},
	}
	dst = genesis.DefaultConfig()
	dst.Amendments = [][32]byte{amendment.FeatureSmartEscrow}
	applyGenesisVotingSmartEscrowFees(&dst, mixed, config.VotingConfig{
		GasLimit: &gasLimit,
		GasPrice: &gasPrice,
	})
	require.Equal(t, jsonLimit, dst.Fees.SmartEscrow.GasLimit)
	require.Equal(t, uint32(7), dst.Fees.SmartEscrow.GasPrice)
}
