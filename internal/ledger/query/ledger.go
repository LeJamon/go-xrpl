package query

import (
	"context"
	"encoding/hex"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

// LedgerRangeResult contains ledger hashes for a range
type LedgerRangeResult struct {
	LedgerFirst uint32              `json:"ledger_first"`
	LedgerLast  uint32              `json:"ledger_last"`
	Hashes      map[uint32][32]byte `json:"hashes"`
}

// LedgerEntryResult contains a single ledger entry
type LedgerEntryResult struct {
	Index       string   `json:"index"`
	LedgerIndex uint32   `json:"ledger_index"`
	LedgerHash  [32]byte `json:"ledger_hash"`
	Node        []byte   `json:"node"`
	NodeBinary  string   `json:"node_binary,omitempty"`
	Validated   bool     `json:"validated"`
}

// LedgerDataResult contains ledger state data
type LedgerDataResult struct {
	LedgerIndex uint32           `json:"ledger_index"`
	LedgerHash  [32]byte         `json:"ledger_hash"`
	State       []LedgerDataItem `json:"state"`
	Marker      string           `json:"marker,omitempty"`
	Validated   bool             `json:"validated"`
	// Ledger header information for first query (without marker)
	LedgerHeader *LedgerHeaderInfo `json:"ledger,omitempty"`
}

// LedgerHeaderInfo contains complete ledger header data for responses
type LedgerHeaderInfo struct {
	AccountHash         [32]byte `json:"account_hash"`
	CloseFlags          uint8    `json:"close_flags"`
	CloseTime           int64    `json:"close_time"`       // Seconds since Ripple epoch
	CloseTimeHuman      string   `json:"close_time_human"` // Human-readable format
	CloseTimeISO        string   `json:"close_time_iso"`   // ISO 8601 format
	CloseTimeResolution uint32   `json:"close_time_resolution"`
	Closed              bool     `json:"closed"`
	LedgerHash          [32]byte `json:"ledger_hash"`
	LedgerIndex         uint32   `json:"ledger_index"`
	ParentCloseTime     int64    `json:"parent_close_time"`
	ParentHash          [32]byte `json:"parent_hash"`
	TotalCoins          uint64   `json:"total_coins"` // Total XRP drops
	TransactionHash     [32]byte `json:"transaction_hash"`
}

// LedgerDataItem represents a single state entry
type LedgerDataItem struct {
	Index string `json:"index"`
	Data  []byte `json:"data"`
}

// LedgerEntry reads the ledger entry stored under entryKey.
func LedgerEntry(ctx context.Context, targetLedger *ledger.Ledger, validated bool, entryKey [32]byte) (*LedgerEntryResult, error) {
	k := keylet.Keylet{Key: entryKey}
	exists, err := targetLedger.ExistsContext(ctx, k)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, svcerr.ErrLedgerEntryNotFound
	}

	data, err := targetLedger.ReadContext(ctx, k)
	if err != nil {
		return nil, err
	}

	return &LedgerEntryResult{
		Index:       protocol.Hash256Hex(entryKey),
		LedgerIndex: targetLedger.Sequence(),
		LedgerHash:  targetLedger.Hash(),
		Node:        data,
		Validated:   validated,
	}, nil
}

// LedgerData reads the page and its header from the same ledger snapshot.
func LedgerData(
	ctx context.Context,
	targetLedger *ledger.Ledger,
	validated bool,
	limit uint32,
	marker string,
) (*LedgerDataResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if targetLedger == nil {
		return nil, svcerr.ErrNoOpenLedger
	}

	result := &LedgerDataResult{
		LedgerIndex: targetLedger.Sequence(),
		LedgerHash:  targetLedger.Hash(),
		State:       make([]LedgerDataItem, 0),
		Validated:   validated,
	}

	// Parse marker if provided. A present-but-unparseable marker is rejected
	// (rippled returns "Invalid field 'marker', not valid."), not silently
	// treated as a fresh first-page query.
	var startKey [32]byte
	hasMarker := false
	if marker != "" {
		decoded, derr := hex.DecodeString(marker)
		if len(marker) != 64 || derr != nil {
			return nil, svcerr.ErrInvalidMarker
		}
		copy(startKey[:], decoded)
		hasMarker = true
	}

	// Include ledger header info only on first query (no marker)
	if !hasMarker {
		hdr := targetLedger.Header()
		result.LedgerHeader = &LedgerHeaderInfo{
			AccountHash:         hdr.AccountHash,
			CloseFlags:          hdr.CloseFlags,
			CloseTime:           protocol.RippleSeconds(hdr.CloseTime),
			CloseTimeHuman:      protocol.FormatCloseTimeHuman(hdr.CloseTime),
			CloseTimeISO:        protocol.FormatCloseTimeISO(hdr.CloseTime),
			CloseTimeResolution: uint32(hdr.CloseTimeResolution),
			Closed:              targetLedger.IsClosed() || targetLedger.IsValidated(),
			LedgerHash:          hdr.Hash,
			LedgerIndex:         hdr.LedgerIndex,
			ParentCloseTime:     protocol.RippleSeconds(hdr.ParentCloseTime),
			ParentHash:          hdr.ParentHash,
			TotalCoins:          hdr.Drops,
			TransactionHash:     hdr.TxHash,
		}
	}

	// Resume strictly after the marker via the state map's upper bound: a
	// since-deleted marker continues from the next entry (no O(n) rescan, no
	// silent empty page). The zero startKey starts from the first entry.
	count := uint32(0)

	err := targetLedger.IterateStateFrom(ctx, startKey, func(key [32]byte, data []byte) bool {
		if count >= limit {
			// One entry past the page → more remain. Resume is strictly-greater
			// than the marker, so emit the first un-emitted key minus one; the
			// next page then begins exactly at that entry, matching rippled.
			result.Marker = protocol.Hash256Hex(ledger.DecrementKey(key))
			return false
		}
		result.State = append(result.State, LedgerDataItem{
			Index: protocol.Hash256Hex(key),
			Data:  data,
		})
		count++
		return true
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}
