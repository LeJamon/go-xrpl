package handlers

import (
	"encoding/json"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// ConsensusInfoMethod handles the consensus_info RPC method.
type ConsensusInfoMethod struct{ adminHandler }

func (m *ConsensusInfoMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	var info map[string]any
	if read := ctx.Services.ConsensusInfo(); read != nil {
		info = read(true)
	}
	if info == nil {
		info = map[string]any{}
		if ledger := ctx.Services.Ledger(); ledger != nil && ledger.IsStandalone() {
			info = standaloneConsensusInfo(ledger)
		}
	}
	return map[string]any{"info": info}, nil
}

func standaloneConsensusInfo(ledger types.LedgerReadService) map[string]any {
	seq := ledger.GetCurrentLedgerIndex()
	resolution := uint32(genesis.GenesisTimeResolution)
	if open, err := currentLedger(ledger); err == nil && open != nil {
		seq = open.Sequence()
		if seconds := open.CloseTimeResolution(); seconds != 0 {
			resolution = seconds
		}
	}
	// Without a consensus engine the open round has no peers or prior result.
	return map[string]any{
		"phase":               consensus.PhaseOpen.String(),
		"validating":          false,
		"proposing":           false,
		"proposers":           0,
		"synched":             true,
		"ledger_seq":          seq,
		"close_granularity":   resolution,
		"close_resolution":    resolution,
		"converge_percent":    0,
		"have_time_consensus": false,
		"previous_proposers":  0,
		"previous_mseconds":   consensus.DefaultTiming().LedgerIdleInterval.Milliseconds(),
	}
}
