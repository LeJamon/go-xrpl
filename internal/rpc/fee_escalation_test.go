package rpc

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func TestFeeInitialEscalation(t *testing.T) {
	maxQueue := uint64(2)
	for _, tc := range []struct {
		name                           string
		base, size, count              uint64
		max                            *uint64
		level, minimum                 uint64
		medianFee, minimumFee, openFee string
	}{
		{"at target", 0, 32, 0, nil, 256, 256, "0", "0", "0"},
		{"first escalated", 0, 33, 0, nil, 136125, 256, "0", "1", "532"},
		{"still escalated", 0, 34, 0, nil, 144500, 256, "0", "1", "565"},
		{"initialized", 0, 33, 1, &maxQueue, 136125, 256, "0", "0", "532"},
		{"full", 0, 33, 2, &maxQueue, 136125, 768, "0", "3", "532"},
		{"positive base", 10, 33, 0, nil, 136125, 256, "5000", "10", "5318"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockLedgerServiceServerInfo()
			mock.currentLedgerIndex = 261
			mock.baseFee = tc.base
			services := &types.ServiceContainer{Ledger: mock, TxQFeeMetrics: func() types.TxQFeeMetrics {
				return types.TxQFeeMetrics{
					TxCount: tc.count, TxQMaxSize: tc.max, TxInLedger: tc.size, TxPerLedger: 32,
					ReferenceFeeLevel: 256, MinProcessingFeeLevel: tc.minimum, MedFeeLevel: 128000, OpenLedgerFeeLevel: tc.level,
				}
			}}
			want := map[string]any{
				"ledger_current_index": uint32(261),
				"current_ledger_size":  strconv.FormatUint(tc.size, 10),
				"current_queue_size":   strconv.FormatUint(tc.count, 10),
				"expected_ledger_size": "32",
				"levels": map[string]any{
					"reference_level": "256", "minimum_level": strconv.FormatUint(tc.minimum, 10),
					"median_level": "128000", "open_ledger_level": strconv.FormatUint(tc.level, 10),
				},
				"drops": map[string]any{
					"base_fee": strconv.FormatUint(tc.base, 10), "median_fee": tc.medianFee,
					"minimum_fee": tc.minimumFee, "open_ledger_fee": tc.openFee,
				},
			}
			if tc.max != nil {
				want["max_queue_size"] = "2"
			}
			require.Equal(t, want, feeRequest(t, services))
		})
	}
}
