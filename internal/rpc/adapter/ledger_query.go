package adapter

import (
	"context"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

func (a *LedgerServiceAdapter) GetLedgerContext(ctx context.Context, sequence uint32) (*types.LedgerContext, error) {
	result, err := a.backend().GetLedgerContext(ctx, sequence)
	if err != nil {
		return nil, err
	}
	return &types.LedgerContext{Hash: result.Hash, CloseTime: result.CloseTime}, nil
}

func rpcTxSearchResult(result relationaldb.TxSearchResult) types.TxSearchResult {
	switch result {
	case relationaldb.TxSearchSome:
		return types.TxSearchSome
	case relationaldb.TxSearchAll:
		return types.TxSearchAll
	default:
		return types.TxSearchUnknown
	}
}

// GetLedgerRange retrieves ledger hashes for a range of sequences
func (a *LedgerServiceAdapter) GetLedgerRange(ctx context.Context, minSeq, maxSeq uint32) (*types.LedgerRangeResult, error) {
	result, err := a.backend().GetLedgerRange(ctx, minSeq, maxSeq)
	if err != nil {
		return nil, err
	}

	return &types.LedgerRangeResult{
		LedgerFirst: result.LedgerFirst,
		LedgerLast:  result.LedgerLast,
		Hashes:      result.Hashes,
	}, nil
}

// GetLedgerEntry retrieves a specific ledger entry by its index/key
func (a *LedgerServiceAdapter) GetLedgerEntry(ctx context.Context, entryKey [32]byte, ledgerIndex string) (*types.LedgerEntryResult, error) {
	result, err := a.backend().GetLedgerEntry(ctx, entryKey, ledgerIndex)
	if err != nil {
		return nil, err
	}

	return &types.LedgerEntryResult{
		Index:       result.Index,
		LedgerIndex: result.LedgerIndex,
		LedgerHash:  result.LedgerHash,
		Node:        result.Node,
		NodeBinary:  formatHash(result.Node),
		Validated:   result.Validated,
	}, nil
}

// GetLedgerData retrieves all ledger state entries with pagination
func (a *LedgerServiceAdapter) GetLedgerData(ctx context.Context, ledgerIndex string, limit uint32, marker string) (*types.LedgerDataResult, error) {
	result, err := a.backend().GetLedgerData(ctx, ledgerIndex, limit, marker)
	if err != nil {
		return nil, err
	}
	return adaptLedgerDataResult(result), nil
}

// GetLedgerDataForLedger pages the supplied ledger without resolving its
// sequence again. The reader adapters use this to keep a page and its header
// on one selected ledger.
func GetLedgerDataForLedger(ctx context.Context, target *ledger.Ledger, validated bool, limit uint32, marker string) (*types.LedgerDataResult, error) {
	result, err := service.GetLedgerDataForLedger(ctx, target, validated, limit, marker)
	if err != nil {
		return nil, err
	}
	return adaptLedgerDataResult(result), nil
}

func adaptLedgerDataResult(result *service.LedgerDataResult) *types.LedgerDataResult {
	state := make([]types.LedgerDataItem, len(result.State))
	for i, item := range result.State {
		state[i] = types.LedgerDataItem{Index: item.Index, Data: item.Data}
	}

	rpcResult := &types.LedgerDataResult{
		LedgerIndex: result.LedgerIndex,
		LedgerHash:  result.LedgerHash,
		State:       state,
		Marker:      result.Marker,
		Validated:   result.Validated,
	}

	if result.LedgerHeader != nil {
		rpcResult.LedgerHeader = &types.LedgerHeaderInfo{
			AccountHash:         result.LedgerHeader.AccountHash,
			CloseFlags:          result.LedgerHeader.CloseFlags,
			CloseTime:           result.LedgerHeader.CloseTime,
			CloseTimeHuman:      result.LedgerHeader.CloseTimeHuman,
			CloseTimeISO:        result.LedgerHeader.CloseTimeISO,
			CloseTimeResolution: result.LedgerHeader.CloseTimeResolution,
			Closed:              result.LedgerHeader.Closed,
			LedgerHash:          result.LedgerHeader.LedgerHash,
			LedgerIndex:         result.LedgerHeader.LedgerIndex,
			ParentCloseTime:     result.LedgerHeader.ParentCloseTime,
			ParentHash:          result.LedgerHeader.ParentHash,
			TotalCoins:          result.LedgerHeader.TotalCoins,
			TransactionHash:     result.LedgerHeader.TransactionHash,
		}
	}

	return rpcResult
}
