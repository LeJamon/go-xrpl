package service

import (
	"context"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/tx"
)

// Call EngineConfigForReplay before recording replay intent so a transient
// fee-settings read can be retried.
func (s *Service) EngineConfigForReplay(ctx context.Context, parent *ledger.Ledger) (tx.EngineConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if parent == nil {
		return tx.EngineConfig{}, errors.New("replay transition parent is required")
	}
	fees, err := readFeeScheduleFromLedgerContext(ctx, parent)
	if err != nil {
		return tx.EngineConfig{}, err
	}
	return tx.EngineConfig{
		BaseFee:                   uint64(fees.Base),
		ReserveBase:               uint64(fees.Reserve),
		ReserveIncrement:          uint64(fees.Increment),
		SmartEscrow:               fees.SmartEscrow,
		SmartEscrowSet:            fees.SmartEscrowSet,
		NetworkID:                 s.config.NetworkID,
		SkipSignatureVerification: false,
		Logger:                    s.config.Logger,
		Rules:                     parent.Rules(),
	}, nil
}
