package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/credential"
	"github.com/LeJamon/go-xrpl/internal/tx/nftoken"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// AccountInfoResult contains account information from the ledger
type AccountInfoResult struct {
	Account           string
	Balance           uint64
	Flags             uint32
	OwnerCount        uint32
	Sequence          uint32
	RegularKey        string
	Domain            string
	EmailHash         string
	TransferRate      uint32
	TickSize          uint8
	PreviousTxnID     [32]byte
	PreviousTxnLgrSeq uint32
	LedgerIndex       uint32
	LedgerHash        [32]byte
	Validated         bool
	RawData           []byte   // Raw SLE binary for full deserialization
	Index             [32]byte // SLE key (keylet hash)
}

// parseDirMarker decodes the resume marker shared by account_lines,
// account_offers and account_channels: "<entryKey>,<ownerNode>" — last entry's
// ledger key ("0" for the zero key) plus the owner-directory page it sat on,
// optionally prefixed with '+'. Empty means start from the beginning;
// malformed yields svcerr.ErrInvalidMarker.
func parseDirMarker(marker string) (afterKey [32]byte, page uint64, present bool, err error) {
	if marker == "" {
		return afterKey, 0, false, nil
	}
	keyStr, rest, found := strings.Cut(marker, ",")
	if !found {
		return afterKey, 0, false, svcerr.ErrInvalidMarker
	}
	var key [32]byte
	if keyStr != "0" {
		if derr := decodeHex32Into(keyStr, &key); derr != nil {
			return afterKey, 0, false, svcerr.ErrInvalidMarker
		}
	}
	// hint is the second comma-delimited field; ignore trailing content.
	pageStr, _, _ := strings.Cut(rest, ",")
	p, perr := strconv.ParseUint(strings.TrimPrefix(pageStr, "+"), 10, 64)
	if perr != nil {
		return afterKey, 0, false, svcerr.ErrInvalidMarker
	}
	return key, p, true, nil
}

func formatDirMarker(key [32]byte, page uint64) string {
	return protocol.Hash256Hex(key) + "," + strconv.FormatUint(page, 10)
}

func withAccountQuery[T any](
	s *Service,
	ctx context.Context,
	account string,
	ledgerIndex string,
	fn func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (T, error),
) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	targetLedger, validated, err := s.resolveLedgerForQuery(ctx, ledgerIndex)
	if err != nil {
		return zero, err
	}

	_, accountIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(account)
	if err != nil {
		return zero, fmt.Errorf("%w: %v", svcerr.ErrAccountMalformed, err)
	}
	var accountID [20]byte
	copy(accountID[:], accountIDBytes)

	return fn(targetLedger, accountID, validated)
}

// GetAccountInfo retrieves account information from the ledger
func (s *Service) GetAccountInfo(ctx context.Context, account string, ledgerIndex string) (*AccountInfoResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*AccountInfoResult, error) {
		accountKey := keylet.Account(accountID)

		exists, err := targetLedger.ExistsContext(ctx, accountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to check account existence: %w", err)
		}
		if !exists {
			return nil, svcerr.ErrAccountNotFound
		}

		data, err := targetLedger.ReadContext(ctx, accountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to read account: %w", err)
		}

		accountRoot, err := state.ParseAccountRoot(data)
		if err != nil {
			return nil, fmt.Errorf("failed to parse account data: %w", err)
		}

		return &AccountInfoResult{
			Account:           account,
			Balance:           accountRoot.Balance,
			Flags:             accountRoot.Flags,
			OwnerCount:        accountRoot.OwnerCount,
			Sequence:          accountRoot.Sequence,
			RegularKey:        accountRoot.RegularKey,
			Domain:            accountRoot.Domain,
			EmailHash:         accountRoot.EmailHash,
			TransferRate:      accountRoot.TransferRate,
			TickSize:          accountRoot.TickSize,
			PreviousTxnID:     accountRoot.PreviousTxnID,
			PreviousTxnLgrSeq: accountRoot.PreviousTxnLgrSeq,
			LedgerIndex:       targetLedger.Sequence(),
			LedgerHash:        targetLedger.Hash(),
			Validated:         validated,
			RawData:           data,
			Index:             accountKey.Key,
		}, nil
	})
}

// TrustLine represents a trust line from account_lines RPC
type TrustLine struct {
	Account        string `json:"account"`
	Balance        string `json:"balance"`
	Currency       string `json:"currency"`
	Limit          string `json:"limit"`
	LimitPeer      string `json:"limit_peer"`
	QualityIn      uint32 `json:"quality_in,omitempty"`
	QualityOut     uint32 `json:"quality_out,omitempty"`
	NoRipple       bool   `json:"no_ripple,omitempty"`
	NoRipplePeer   bool   `json:"no_ripple_peer,omitempty"`
	Authorized     bool   `json:"authorized,omitempty"`
	PeerAuthorized bool   `json:"peer_authorized,omitempty"`
	Freeze         bool   `json:"freeze,omitempty"`
	FreezePeer     bool   `json:"freeze_peer,omitempty"`
	DeepFreeze     bool   `json:"deep_freeze,omitempty"`
	DeepFreezePeer bool   `json:"deep_freeze_peer,omitempty"`
	HasReserve     bool   `json:"-"`
}

// AccountLinesResult contains the result of account_lines RPC
type AccountLinesResult struct {
	Account     string      `json:"account"`
	Lines       []TrustLine `json:"lines"`
	LedgerIndex uint32      `json:"ledger_index"`
	LedgerHash  [32]byte    `json:"ledger_hash"`
	Validated   bool        `json:"validated"`
	Marker      string      `json:"marker,omitempty"`
}

// GetAccountLines retrieves trust lines for an account
func (s *Service) GetAccountLines(ctx context.Context, account string, ledgerIndex string, peer string, limit uint32, marker string) (*AccountLinesResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*AccountLinesResult, error) {
		return QueryAccountLines(ctx, targetLedger, account, accountID, validated, peer, limit, marker)
	})
}

// QueryAccountLines executes account_lines against an already selected ledger.
func QueryAccountLines(ctx context.Context, targetLedger *ledger.Ledger, account string, accountID [20]byte, validated bool, peer string, limit uint32, marker string) (*AccountLinesResult, error) {
	afterKey, hintPage, hasMarker, err := parseDirMarker(marker)
	if err != nil {
		return nil, err
	}

	var peerID [20]byte
	hasPeer := false
	if peer != "" {
		_, peerIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(peer)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid peer address: %v", svcerr.ErrAccountMalformed, err)
		}
		copy(peerID[:], peerIDBytes)
		hasPeer = true
	}

	// Default an unset limit; the caller (handler ClampLimit) owns the upper bound.
	if limit == 0 {
		limit = 200
	}

	var lines []TrustLine
	visit := func(_ [32]byte, data []byte) {
		entryType, err := state.DecodeType(data)
		if err != nil || entryType != entry.TypeRippleState {
			return
		}
		rs, perr := state.ParseRippleState(data)
		if perr != nil {
			return
		}

		// Owner-directory membership guarantees one side matches; default is defensive.
		lowID, _ := decodeAccountIDLocal(rs.LowLimit.Issuer)
		highID, _ := decodeAccountIDLocal(rs.HighLimit.Issuer)

		var isLowAccount bool
		var peerAccount string
		if lowID == accountID {
			isLowAccount = true
			peerAccount = rs.HighLimit.Issuer
		} else if highID == accountID {
			isLowAccount = false
			peerAccount = rs.LowLimit.Issuer
		} else {
			return
		}

		if hasPeer {
			peerAccountID, _ := decodeAccountIDLocal(peerAccount)
			if peerAccountID != peerID {
				return
			}
		}

		line := TrustLine{
			Account:  peerAccount,
			Currency: rs.Balance.Currency,
		}

		// Balance from our account's perspective: positive = peer owes us.
		if isLowAccount {
			line.Balance = rs.Balance.Value()
			line.Limit = rs.LowLimit.Value()
			line.LimitPeer = rs.HighLimit.Value()
			line.NoRipple = (rs.Flags & state.LsfLowNoRipple) != 0
			line.NoRipplePeer = (rs.Flags & state.LsfHighNoRipple) != 0
			line.Authorized = (rs.Flags & state.LsfLowAuth) != 0
			line.PeerAuthorized = (rs.Flags & state.LsfHighAuth) != 0
			line.Freeze = (rs.Flags & state.LsfLowFreeze) != 0
			line.FreezePeer = (rs.Flags & state.LsfHighFreeze) != 0
			line.DeepFreeze = (rs.Flags & state.LsfLowDeepFreeze) != 0
			line.DeepFreezePeer = (rs.Flags & state.LsfHighDeepFreeze) != 0
			line.HasReserve = (rs.Flags & state.LsfLowReserve) != 0
			line.QualityIn = rs.LowQualityIn
			line.QualityOut = rs.LowQualityOut
		} else {
			line.Balance = rs.Balance.Negate().Value()
			line.Limit = rs.HighLimit.Value()
			line.LimitPeer = rs.LowLimit.Value()
			line.NoRipple = (rs.Flags & state.LsfHighNoRipple) != 0
			line.NoRipplePeer = (rs.Flags & state.LsfLowNoRipple) != 0
			line.Authorized = (rs.Flags & state.LsfHighAuth) != 0
			line.PeerAuthorized = (rs.Flags & state.LsfLowAuth) != 0
			line.Freeze = (rs.Flags & state.LsfHighFreeze) != 0
			line.FreezePeer = (rs.Flags & state.LsfLowFreeze) != 0
			line.DeepFreeze = (rs.Flags & state.LsfHighDeepFreeze) != 0
			line.DeepFreezePeer = (rs.Flags & state.LsfLowDeepFreeze) != 0
			line.HasReserve = (rs.Flags & state.LsfHighReserve) != 0
			line.QualityIn = rs.HighQualityIn
			line.QualityOut = rs.HighQualityOut
		}

		lines = append(lines, line)
	}

	markerStr, found, err := ownerDirAfter(ctx, targetLedger, accountID, limit, afterKey, hintPage, hasMarker, visit)
	if err != nil {
		return nil, err
	}
	if hasMarker && !found {
		return nil, svcerr.ErrInvalidMarker
	}

	return &AccountLinesResult{
		Account:     account,
		Lines:       lines,
		LedgerIndex: targetLedger.Sequence(),
		LedgerHash:  targetLedger.Hash(),
		Validated:   validated,
		Marker:      markerStr,
	}, nil
}

// AccountOffer represents an offer from account_offers RPC
type AccountOffer struct {
	Flags      uint32 `json:"flags"`
	Seq        uint32 `json:"seq"`
	TakerGets  any    `json:"taker_gets"`
	TakerPays  any    `json:"taker_pays"`
	Quality    string `json:"quality"`
	Expiration uint32 `json:"expiration,omitempty"`
}

// AccountOffersResult contains the result of account_offers RPC
type AccountOffersResult struct {
	Account     string         `json:"account"`
	Offers      []AccountOffer `json:"offers"`
	LedgerIndex uint32         `json:"ledger_index"`
	LedgerHash  [32]byte       `json:"ledger_hash"`
	Validated   bool           `json:"validated"`
	Marker      string         `json:"marker,omitempty"`
}

// GetAccountOffers retrieves offers for an account
func (s *Service) GetAccountOffers(ctx context.Context, account string, ledgerIndex string, limit uint32, marker string) (*AccountOffersResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*AccountOffersResult, error) {
		return QueryAccountOffers(ctx, targetLedger, account, accountID, validated, limit, marker)
	})
}

// QueryAccountOffers executes account_offers against an already selected ledger.
func QueryAccountOffers(ctx context.Context, targetLedger *ledger.Ledger, account string, accountID [20]byte, validated bool, limit uint32, marker string) (*AccountOffersResult, error) {
	afterKey, hintPage, hasMarker, err := parseDirMarker(marker)
	if err != nil {
		return nil, err
	}
	if hasMarker {
		data, readErr := targetLedger.ReadContext(ctx, keylet.Keylet{Key: afterKey})
		if readErr != nil {
			return nil, readErr
		}
		if data == nil {
			return nil, svcerr.ErrStaleMarker
		}
	}

	// Default an unset limit; the caller (handler ClampLimit) owns the upper bound.
	if limit == 0 {
		limit = 200
	}

	var offers []AccountOffer
	visit := func(_ [32]byte, data []byte) {
		entryType, err := state.DecodeType(data)
		if err != nil || entryType != entry.TypeOffer {
			return
		}
		offer, perr := state.ParseLedgerOffer(data)
		if perr != nil {
			return
		}

		accountOffer := AccountOffer{
			Flags: offer.Flags,
			Seq:   offer.Sequence,
		}

		if offer.TakerGets.IsNative() {
			accountOffer.TakerGets = offer.TakerGets.Value()
		} else {
			accountOffer.TakerGets = map[string]string{
				"currency": offer.TakerGets.Currency,
				"issuer":   offer.TakerGets.Issuer,
				"value":    offer.TakerGets.Value(),
			}
		}

		if offer.TakerPays.IsNative() {
			accountOffer.TakerPays = offer.TakerPays.Value()
		} else {
			accountOffer.TakerPays = map[string]string{
				"currency": offer.TakerPays.Currency,
				"issuer":   offer.TakerPays.Issuer,
				"value":    offer.TakerPays.Value(),
			}
		}

		accountOffer.Quality = qualityFromBookDir(offer.BookDirectory)

		if offer.Expiration > 0 {
			accountOffer.Expiration = offer.Expiration
		}

		offers = append(offers, accountOffer)
	}

	markerStr, found, err := ownerDirAfter(ctx, targetLedger, accountID, limit, afterKey, hintPage, hasMarker, visit)
	if err != nil {
		return nil, err
	}
	if hasMarker && !found {
		return nil, svcerr.ErrStaleMarker
	}

	return &AccountOffersResult{
		Account:     account,
		Offers:      offers,
		LedgerIndex: targetLedger.Sequence(),
		LedgerHash:  targetLedger.Hash(),
		Validated:   validated,
		Marker:      markerStr,
	}, nil
}

// AccountObjectsResult contains account objects
type AccountObjectsResult struct {
	Account        string              `json:"account"`
	AccountObjects []AccountObjectItem `json:"account_objects"`
	LedgerIndex    uint32              `json:"ledger_index"`
	LedgerHash     [32]byte            `json:"ledger_hash"`
	Validated      bool                `json:"validated"`
	Marker         string              `json:"marker,omitempty"`
}

// AccountObjectItem represents an account object
type AccountObjectItem struct {
	Index           string `json:"index"`
	LedgerEntryType string `json:"LedgerEntryType"`
	Data            []byte `json:"data"`
}

// GetAccountObjects enumerates an account's owned objects, paginated by an opaque
// marker: NFTokenPages first (not linked into the owner directory), then
// owner-directory entries. Marker is "<dirIndex>,<entryIndex>" ("0,<pageKey>" in
// the NFTokenPage region). limit counts every readable directory child, not just
// type-filter matches, so a filtered page can come back short with a marker.
func (s *Service) GetAccountObjects(ctx context.Context, account string, ledgerIndex string, objType string, limit uint32, marker string) (*AccountObjectsResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*AccountObjectsResult, error) {
		return QueryAccountObjects(ctx, targetLedger, account, accountID, validated, objType, limit, marker)
	})
}

// QueryAccountObjects executes account_objects against an already selected ledger.
func QueryAccountObjects(ctx context.Context, targetLedger *ledger.Ledger, account string, accountID [20]byte, validated bool, objType string, limit uint32, marker string) (*AccountObjectsResult, error) {
	accountKey := keylet.Account(accountID)
	exists, err := targetLedger.ExistsContext(ctx, accountKey)
	if err != nil {
		return nil, fmt.Errorf("failed to check account existence: %w", err)
	}
	if !exists {
		return nil, svcerr.ErrAccountNotFound
	}

	objType = normalizeObjectType(objType)
	if limit == 0 {
		limit = 200
	}

	var dirIndex, entryIndex [32]byte
	if marker != "" {
		di, ei, ok := parseAccountObjectsMarker(marker)
		if !ok {
			return nil, svcerr.ErrInvalidMarker
		}
		dirIndex, entryIndex = di, ei
	}

	result := &AccountObjectsResult{
		Account:        account,
		AccountObjects: make([]AccountObjectItem, 0),
		LedgerIndex:    targetLedger.Sequence(),
		LedgerHash:     targetLedger.Hash(),
		Validated:      validated,
	}

	if err := enumerateAccountObjects(ctx, targetLedger, accountID, objType, dirIndex, entryIndex, limit, result); err != nil {
		return nil, err
	}
	return result, nil
}

// parseAccountObjectsMarker splits an account_objects marker into its
// "<dirIndex>,<entryIndex>" halves. Each half is either the literal "0" (zero)
// or exactly 64 hex chars, matching rippled uint256::parseHex.
func parseAccountObjectsMarker(marker string) (dirIndex, entryIndex [32]byte, ok bool) {
	di, ei, found := strings.Cut(marker, ",")
	if !found {
		return dirIndex, entryIndex, false
	}
	if dirIndex, ok = markerUint256(di); !ok {
		return dirIndex, entryIndex, false
	}
	if entryIndex, ok = markerUint256(ei); !ok {
		return dirIndex, entryIndex, false
	}
	return dirIndex, entryIndex, true
}

// markerUint256 parses one marker component: "0" yields the zero value, any
// other value must be exactly 64 hex characters.
func markerUint256(s string) ([32]byte, bool) {
	var out [32]byte
	if s == "0" {
		return out, true
	}
	if err := decodeHex32Into(s, &out); err != nil {
		return out, false
	}
	return out, true
}

// enumerateAccountObjects walks an account's NFTokenPages then owner directory
// into result, resuming from (dirIndex, entryIndex) and visiting at most limit
// entries (charged per readable child, not per type-match); sets result.Marker
// when more remain. A missing dirIndex page or absent entryIndex is an invalid
// marker.
func enumerateAccountObjects(ctx context.Context, l *ledger.Ledger, accountID [20]byte, objType string, dirIndex, entryIndex [32]byte, limit uint32, result *AccountObjectsResult) error {
	var zero [32]byte
	var objTypeID entry.Type
	if objType != "" {
		if info, ok := protocol.LedgerEntryTypeByName(objType); ok {
			objTypeID = info.Type
		}
	}
	wantType := func(t entry.Type) bool { return objTypeID == 0 || t == objTypeID }

	if dirIndex != zero {
		d, err := l.ReadContext(ctx, keylet.Keylet{Key: dirIndex})
		if err != nil {
			return err
		}
		if d == nil {
			return svcerr.ErrInvalidMarker
		}
	}

	firstNFTPage := keylet.NFTokenPageMin(accountID).Key
	iterateNFT := (objTypeID == 0 || objTypeID == entry.TypeNFTokenPage) && dirIndex == zero
	if iterateNFT && entryIndex != zero {
		var maskedHigh [32]byte
		copy(maskedHigh[:20], entryIndex[:20])
		if maskedHigh != firstNFTPage {
			iterateNFT = false
		}
	}

	mlimit := limit

	if iterateNFT {
		first := firstNFTPage
		if entryIndex != zero {
			first = entryIndex
		}
		maxKey := keylet.NFTokenPageMax(accountID).Key
		pageKey, pageData, ok, err := l.SuccContext(ctx, first)
		if err != nil {
			return err
		}
		for ok && bytes.Compare(pageKey[:], maxKey[:]) <= 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			result.AccountObjects = append(result.AccountObjects, AccountObjectItem{
				Index:           protocol.Hash256Hex(pageKey),
				LedgerEntryType: "NFTokenPage",
				Data:            pageData,
			})

			page, perr := state.ParseNFTokenPage(pageData)
			hasNext := perr == nil && page.NextPageMin != zero
			var nextKey [32]byte
			var nextData []byte
			nextOK := false
			if hasNext {
				nextKey = page.NextPageMin
				nextData, err = l.ReadContext(ctx, keylet.Keylet{Key: nextKey})
				if err != nil {
					return err
				}
				nextOK = nextData != nil
			}

			mlimit--
			if mlimit == 0 && nextOK {
				result.Marker = "0," + protocol.Hash256Hex(pageKey)
				return nil
			}

			if !hasNext || !nextOK {
				break
			}
			pageKey, pageData = nextKey, nextData
		}
		entryIndex = zero
	}

	root := keylet.OwnerDir(accountID).Key
	found := false
	if dirIndex == zero {
		dirIndex = root
		found = true
	}

	dirData, err := l.ReadContext(ctx, keylet.Keylet{Key: dirIndex})
	if err != nil {
		return err
	}
	if dirData == nil {
		return nil
	}
	dir, err := state.ParseDirectoryNode(dirData)
	if err != nil {
		return err
	}

	i := uint32(0)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries := dir.Indexes
		start := 0
		if !found {
			start = indexOfHash(entries, entryIndex)
			if start < 0 {
				return svcerr.ErrInvalidMarker
			}
			found = true
		}

		// NFTokenPages exactly filled the limit; resume at the first dir entry.
		if i == mlimit && mlimit < limit && start < len(entries) {
			result.Marker = protocol.Hash256Hex(dirIndex) + "," + protocol.Hash256Hex(entries[start])
			return nil
		}

		for idx := start; idx < len(entries); idx++ {
			itemKey := entries[idx]
			data, rerr := l.ReadContext(ctx, keylet.Keylet{Key: itemKey})
			if rerr != nil {
				return rerr
			}
			if data == nil {
				continue
			}
			t, derr := state.DecodeType(data)
			if derr != nil {
				if objTypeID == entry.TypeSignerList {
					return derr
				}
			} else if t == entry.TypeDirectoryNode {
				continue
			} else if wantType(t) {
				result.AccountObjects = append(result.AccountObjects, AccountObjectItem{
					Index:           protocol.Hash256Hex(itemKey),
					LedgerEntryType: t.String(),
					Data:            data,
				})
			}
			i++
			if i == mlimit {
				if idx+1 < len(entries) {
					result.Marker = protocol.Hash256Hex(dirIndex) + "," + protocol.Hash256Hex(entries[idx+1])
					return nil
				}
				break
			}
		}

		nodeIndex := dir.IndexNext
		if nodeIndex == 0 {
			return nil
		}
		dirIndex = keylet.DirPage(root, nodeIndex).Key
		dirData, err = l.ReadContext(ctx, keylet.Keylet{Key: dirIndex})
		if err != nil {
			return err
		}
		if dirData == nil {
			return nil
		}
		dir, err = state.ParseDirectoryNode(dirData)
		if err != nil {
			return err
		}
		if i == mlimit {
			if len(dir.Indexes) > 0 {
				result.Marker = protocol.Hash256Hex(dirIndex) + "," + protocol.Hash256Hex(dir.Indexes[0])
			}
			return nil
		}
	}
}

// indexOfHash returns the position of key in entries, or -1 if absent.
func indexOfHash(entries [][32]byte, key [32]byte) int {
	for i := range entries {
		if entries[i] == key {
			return i
		}
	}
	return -1
}

// ownerDirAfter walks accountID's owner directory, invoking visit per entry and
// resuming strictly after afterKey when hasMarker (jumping to hintPage first, else
// scanning from the root). limit is charged per entry visited, not per entry kept,
// so a filtered page can come back short but still carry a marker. Returns the
// "<entryKey>,<ownerNode>" resume marker when an entry beyond the limit exists,
// and found=false when a non-empty marker could not be located.
func ownerDirAfter(
	ctx context.Context,
	l *ledger.Ledger,
	accountID [20]byte,
	limit uint32,
	afterKey [32]byte,
	hintPage uint64,
	hasMarker bool,
	visit func(key [32]byte, data []byte),
) (marker string, found bool, err error) {
	root := keylet.OwnerDir(accountID).Key

	readPage := func(page uint64) (*state.DirectoryNode, error) {
		key := root
		if page != 0 {
			key = keylet.DirPage(root, page).Key
		}
		data, rerr := l.ReadContext(ctx, keylet.Keylet{Key: key})
		if rerr != nil {
			return nil, rerr
		}
		if data == nil {
			return nil, nil
		}
		return state.ParseDirectoryNode(data)
	}

	// Resolve the starting page. When resuming, prefer the hint page if it still
	// holds afterKey; otherwise scan from the root and skip to afterKey.
	page := uint64(0)
	found = !hasMarker
	if hasMarker && hintPage != 0 {
		hp, herr := readPage(hintPage)
		if herr != nil {
			return "", false, herr
		}
		if hp != nil && indexOfHash(hp.Indexes, afterKey) >= 0 {
			page = hintPage
		}
	}

	var count uint32
	var markerKey [32]byte
	var markerPage uint64
	hasMore := false

	for {
		if cerr := ctx.Err(); cerr != nil {
			return "", found, cerr
		}
		node, perr := readPage(page)
		if perr != nil {
			return "", found, perr
		}
		if node == nil {
			break
		}
		for _, key := range node.Indexes {
			if !found {
				if key == afterKey {
					found = true
				}
				continue
			}
			data, rerr := l.ReadContext(ctx, keylet.Keylet{Key: key})
			if rerr != nil {
				return "", found, rerr
			}
			if data == nil {
				// Null-SLE entry: skip without charging the limit.
				continue
			}
			if count >= limit {
				// A further entry exists beyond the page limit.
				hasMore = true
				break
			}
			count++
			visit(key, data)
			if count == limit {
				markerKey = key
				markerPage = page
			}
		}
		if hasMore {
			break
		}
		next := node.IndexNext
		if next == 0 {
			break
		}
		page = next
	}

	if hasMore {
		marker = formatDirMarker(markerKey, markerPage)
	}
	return marker, found, nil
}

const ownerDirQueryMaxEntries uint32 = 10_000

type ownerDirQueryResult struct {
	Marker    string
	Inspected uint32
}

// ownerDirMarkerOnPage verifies both halves of an account marker. A page hint
// is an optimization, not an authority: the hinted page must be in the
// account's linked owner directory and must contain the marker key.
func ownerDirMarkerOnPage(ctx context.Context, l *ledger.Ledger, accountID [20]byte, markerKey [32]byte, hintPage uint64) (bool, error) {
	root := keylet.OwnerDir(accountID).Key
	page := uint64(0)
	visited := make(map[uint64]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if _, ok := visited[page]; ok {
			return false, errors.New("owner directory page cycle")
		}
		visited[page] = struct{}{}
		key := root
		if page != 0 {
			key = keylet.DirPage(root, page).Key
		}
		data, err := l.ReadContext(ctx, keylet.Keylet{Key: key})
		if err != nil {
			return false, err
		}
		if data == nil {
			return false, nil
		}
		node, err := state.ParseDirectoryNode(data)
		if err != nil {
			return false, err
		}
		if page == hintPage {
			return indexOfHash(node.Indexes, markerKey) >= 0, nil
		}
		if node.IndexNext == 0 {
			return false, nil
		}
		page = node.IndexNext
	}
}

// ownerDirAfterStrict walks an owner directory from an optional marker. It is
// intentionally separate from ownerDirAfter: the older account_* handlers
// retain their compatibility fallback for stale hints, while the final
// account_currencies/noripple_check contract rejects a hint that does not
// identify the marker's actual directory page.
//
// The callback returns true after the last result that should be examined. The
// walker probes one following non-empty entry to decide whether to emit a
// continuation marker, without charging that probe to Inspected.
func ownerDirAfterStrict(
	ctx context.Context,
	l *ledger.Ledger,
	accountID [20]byte,
	afterKey [32]byte,
	hintPage uint64,
	hasMarker bool,
	maxEntries uint32,
	stopAfter uint32,
	visit func(key [32]byte, data []byte) (stop bool, err error),
) (ownerDirQueryResult, error) {
	result := ownerDirQueryResult{}
	if maxEntries == 0 {
		return result, nil
	}
	root := keylet.OwnerDir(accountID).Key
	readPage := func(page uint64) (*state.DirectoryNode, error) {
		key := root
		if page != 0 {
			key = keylet.DirPage(root, page).Key
		}
		data, err := l.ReadContext(ctx, keylet.Keylet{Key: key})
		if err != nil {
			return nil, err
		}
		if data == nil {
			return nil, nil
		}
		return state.ParseDirectoryNode(data)
	}

	page := uint64(0)
	foundMarker := !hasMarker
	if hasMarker {
		valid, err := ownerDirMarkerOnPage(ctx, l, accountID, afterKey, hintPage)
		if err != nil {
			return result, err
		}
		if !valid {
			return result, svcerr.ErrInvalidMarker
		}
		page = hintPage
	}

	var lastKey [32]byte
	var lastPage uint64
	probe := false
	visited := make(map[uint64]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if _, ok := visited[page]; ok {
			return result, errors.New("owner directory page cycle")
		}
		visited[page] = struct{}{}
		node, err := readPage(page)
		if err != nil {
			return result, err
		}
		if node == nil {
			break
		}
		for _, key := range node.Indexes {
			if !foundMarker {
				if key == afterKey {
					foundMarker = true
				}
				continue
			}
			data, err := l.ReadContext(ctx, keylet.Keylet{Key: key})
			if err != nil {
				return result, err
			}
			if data == nil {
				continue
			}
			if probe {
				return ownerDirQueryResult{
					Marker:    formatDirMarker(lastKey, lastPage),
					Inspected: result.Inspected,
				}, nil
			}
			if result.Inspected >= maxEntries {
				probe = true
				continue
			}
			result.Inspected++
			lastKey, lastPage = key, page
			stop, err := visit(key, data)
			if err != nil {
				return result, err
			}
			if stop || (stopAfter > 0 && result.Inspected >= stopAfter) || result.Inspected >= maxEntries {
				probe = true
			}
		}
		if node.IndexNext == 0 {
			break
		}
		page = node.IndexNext
	}
	if hasMarker && !foundMarker {
		return result, svcerr.ErrInvalidMarker
	}
	return result, nil
}

// OwnerInfoResult groups an account's owner-directory offers and trust lines.
type OwnerInfoResult struct {
	Offers      []AccountObjectItem
	RippleLines []AccountObjectItem
	LedgerIndex uint32
	LedgerHash  [32]byte
	Validated   bool
}

// GetOwnerInfo walks the account's owner directory and groups offers and trust
// lines. Unlike GetAccountObjects it follows every page with no object cap; a
// missing owner directory yields empty slices.
func (s *Service) GetOwnerInfo(ctx context.Context, account string, ledgerIndex string) (*OwnerInfoResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*OwnerInfoResult, error) {
		result := &OwnerInfoResult{
			Offers:      make([]AccountObjectItem, 0),
			RippleLines: make([]AccountObjectItem, 0),
			LedgerIndex: targetLedger.Sequence(),
			LedgerHash:  targetLedger.Hash(),
			Validated:   validated,
		}

		dirKey := keylet.OwnerDir(accountID)
		walkErr := state.DirForEach(contextLedgerView{Ledger: targetLedger, ctx: ctx}, dirKey, func(itemKey [32]byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := targetLedger.ReadContext(ctx, keylet.Keylet{Key: itemKey})
			if err != nil {
				return err
			}
			if data == nil {
				return nil
			}
			entryType, err := state.DecodeType(data)
			if err != nil {
				return nil
			}
			switch entryType {
			case entry.TypeOffer:
				result.Offers = append(result.Offers, AccountObjectItem{
					Index:           protocol.Hash256Hex(itemKey),
					LedgerEntryType: entryType.String(),
					Data:            data,
				})
			case entry.TypeRippleState:
				result.RippleLines = append(result.RippleLines, AccountObjectItem{
					Index:           protocol.Hash256Hex(itemKey),
					LedgerEntryType: entryType.String(),
					Data:            data,
				})
			}
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}

		return result, nil
	})
}

// AccountChannel represents a payment channel for account_channels RPC
type AccountChannel struct {
	ChannelID          string `json:"channel_id"`
	Account            string `json:"account"`
	DestinationAccount string `json:"destination_account"`
	Amount             string `json:"amount"`
	Balance            string `json:"balance"`
	SettleDelay        uint32 `json:"settle_delay"`
	PublicKey          string `json:"public_key,omitempty"`
	PublicKeyHex       string `json:"public_key_hex,omitempty"`
	Expiration         uint32 `json:"expiration,omitempty"`
	CancelAfter        uint32 `json:"cancel_after,omitempty"`
	SourceTag          uint32 `json:"source_tag,omitempty"`
	DestinationTag     uint32 `json:"destination_tag,omitempty"`
	HasCancelAfter     bool   `json:"-"`
	HasSourceTag       bool   `json:"-"`
	HasDestTag         bool   `json:"-"`
}

// AccountChannelsResult contains the result of account_channels RPC
type AccountChannelsResult struct {
	Account     string           `json:"account"`
	Channels    []AccountChannel `json:"channels"`
	LedgerIndex uint32           `json:"ledger_index"`
	LedgerHash  [32]byte         `json:"ledger_hash"`
	Validated   bool             `json:"validated"`
	Marker      string           `json:"marker,omitempty"`
	Limit       uint32           `json:"limit,omitempty"`
}

// GetAccountChannels retrieves payment channels for an account
func (s *Service) GetAccountChannels(ctx context.Context, account string, destinationAccount string, ledgerIndex string, limit uint32, marker string) (*AccountChannelsResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*AccountChannelsResult, error) {
		afterKey, hintPage, hasMarker, err := parseDirMarker(marker)
		if err != nil {
			return nil, err
		}

		accountKey := keylet.Account(accountID)
		exists, err := targetLedger.ExistsContext(ctx, accountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to check account existence: %w", err)
		}
		if !exists {
			return nil, svcerr.ErrAccountNotFound
		}

		var destID [20]byte
		hasDestFilter := false
		if destinationAccount != "" {
			_, destIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(destinationAccount)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid destination_account address: %v", svcerr.ErrAccountMalformed, err)
			}
			copy(destID[:], destIDBytes)
			hasDestFilter = true
		}

		// Default an unset limit; the caller (handler ClampLimit) owns the upper bound.
		if limit == 0 {
			limit = 256
		}

		var channels []AccountChannel
		visit := func(key [32]byte, data []byte) {
			entryType, err := state.DecodeType(data)
			if err != nil || entryType != entry.TypePayChannel {
				return
			}
			payChan, perr := state.ParsePayChannel(data)
			if perr != nil {
				return
			}

			// account_channels reports only channels the account is source of.
			if payChan.Account != accountID {
				return
			}

			if hasDestFilter && payChan.DestinationID != destID {
				return
			}

			srcAddr, _ := addresscodec.EncodeAccountIDToClassicAddress(payChan.Account[:])
			destAddr, _ := addresscodec.EncodeAccountIDToClassicAddress(payChan.DestinationID[:])

			channel := AccountChannel{
				ChannelID:          protocol.Hash256Hex(key),
				Account:            srcAddr,
				DestinationAccount: destAddr,
				Amount:             strconv.FormatUint(payChan.Amount, 10),
				Balance:            strconv.FormatUint(payChan.Balance, 10),
				SettleDelay:        payChan.SettleDelay,
			}

			if payChan.PublicKey != "" {
				channel.PublicKeyHex = strings.ToUpper(payChan.PublicKey)
				pkBytes, derr := hex.DecodeString(payChan.PublicKey)
				if derr == nil && len(pkBytes) > 0 {
					if encoded, encErr := addresscodec.EncodeAccountPublicKey(pkBytes); encErr == nil {
						channel.PublicKey = encoded
					}
				}
			}

			if payChan.Expiration > 0 {
				channel.Expiration = payChan.Expiration
			}
			if payChan.HasCancelAfter {
				channel.CancelAfter = payChan.CancelAfter
				channel.HasCancelAfter = true
			}
			if payChan.HasSourceTag {
				channel.SourceTag = payChan.SourceTag
				channel.HasSourceTag = true
			}
			if payChan.HasDestTag {
				channel.DestinationTag = payChan.DestinationTag
				channel.HasDestTag = true
			}

			channels = append(channels, channel)
		}

		markerStr, found, err := ownerDirAfter(ctx, targetLedger, accountID, limit, afterKey, hintPage, hasMarker, visit)
		if err != nil {
			return nil, err
		}
		if hasMarker && !found {
			return nil, svcerr.ErrInvalidMarker
		}

		return &AccountChannelsResult{
			Account:     account,
			Channels:    channels,
			LedgerIndex: targetLedger.Sequence(),
			LedgerHash:  targetLedger.Hash(),
			Validated:   validated,
			Marker:      markerStr,
		}, nil
	})
}

// AccountCurrenciesResult contains the result of account_currencies RPC
type AccountCurrenciesResult struct {
	ReceiveCurrencies []string `json:"receive_currencies"`
	SendCurrencies    []string `json:"send_currencies"`
	LedgerIndex       uint32   `json:"ledger_index"`
	LedgerHash        [32]byte `json:"ledger_hash"`
	Validated         bool     `json:"validated"`
	Marker            string   `json:"marker,omitempty"`
	Inspected         uint32   `json:"-"`
}

// GetAccountCurrencies retrieves currencies an account can send and receive
func (s *Service) GetAccountCurrencies(ctx context.Context, account string, ledgerIndex string) (*AccountCurrenciesResult, error) {
	return s.GetAccountCurrenciesPage(ctx, account, ledgerIndex, 10_000, "")
}

// GetAccountCurrenciesPage retrieves one owner-directory page of currencies.
// The walk is bounded independently of the requested result limit so a large
// directory cannot turn this aggregation RPC into an unbounded ledger scan.
func (s *Service) GetAccountCurrenciesPage(ctx context.Context, account string, ledgerIndex string, limit uint32, marker string) (*AccountCurrenciesResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*AccountCurrenciesResult, error) {
		accountKey := keylet.Account(accountID)
		exists, err := targetLedger.ExistsContext(ctx, accountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to check account existence: %w", err)
		}
		if !exists {
			return nil, svcerr.ErrAccountNotFound
		}
		afterKey, hintPage, hasMarker, err := parseDirMarker(marker)
		if err != nil {
			return nil, err
		}
		if limit == 0 {
			limit = 10_000
		}

		receiveCurrencies := make(map[string]bool)
		sendCurrencies := make(map[string]bool)

		walked, walkErr := ownerDirAfterStrict(
			ctx,
			targetLedger,
			accountID,
			afterKey,
			hintPage,
			hasMarker,
			ownerDirQueryMaxEntries,
			limit,
			func(itemKey [32]byte, data []byte) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				entryType, err := state.DecodeType(data)
				if err != nil || entryType != entry.TypeRippleState {
					return false, nil
				}

				rs, err := state.ParseRippleState(data)
				if err != nil {
					return false, nil
				}

				// Owner-directory membership implies ownership; low/high selects our side.
				lowID, _ := decodeAccountIDLocal(rs.LowLimit.Issuer)
				highID, _ := decodeAccountIDLocal(rs.HighLimit.Issuer)

				// balance is from our perspective; receivable while balance < our limit,
				// sendable while -balance < peer limit.
				var balance, ownLimit, peerLimit tx.Amount
				if lowID == accountID {
					balance, ownLimit, peerLimit = rs.Balance, rs.LowLimit, rs.HighLimit
				} else if highID == accountID {
					balance, ownLimit, peerLimit = rs.Balance.Negate(), rs.HighLimit, rs.LowLimit
				} else {
					return false, nil // not our account
				}

				currency := rs.Balance.Currency
				if balance.Compare(ownLimit) < 0 {
					receiveCurrencies[currency] = true
				}
				if balance.Negate().Compare(peerLimit) < 0 {
					sendCurrencies[currency] = true
				}

				return false, nil
			},
		)
		if walkErr != nil {
			return nil, walkErr
		}

		// RippleState can't carry XRP; drop the reserved sentinel like rippled.
		delete(receiveCurrencies, "XRP")
		delete(sendCurrencies, "XRP")

		receiveList := make([]string, 0, len(receiveCurrencies))
		for currency := range receiveCurrencies {
			receiveList = append(receiveList, currency)
		}
		sort.Strings(receiveList)

		sendList := make([]string, 0, len(sendCurrencies))
		for currency := range sendCurrencies {
			sendList = append(sendList, currency)
		}
		sort.Strings(sendList)

		return &AccountCurrenciesResult{
			ReceiveCurrencies: receiveList,
			SendCurrencies:    sendList,
			LedgerIndex:       targetLedger.Sequence(),
			LedgerHash:        targetLedger.Hash(),
			Validated:         validated,
			Marker:            walked.Marker,
			Inspected:         walked.Inspected,
		}, nil
	})
}

// NFTInfo represents an individual NFT
type NFTInfo struct {
	Flags        uint16
	Issuer       string
	NFTokenID    string
	NFTokenTaxon uint32
	URI          string
	NFTSerial    uint32
	TransferFee  uint16
}

// AccountNFTsResult contains the result of account_nfts RPC
type AccountNFTsResult struct {
	Account     string
	AccountNFTs []NFTInfo
	LedgerIndex uint32
	LedgerHash  [32]byte
	Validated   bool
	Marker      string
}

func parseAccountNFTMarker(marker string) ([32]byte, bool, error) {
	var markerID [32]byte
	if marker == "" {
		return markerID, false, nil
	}
	if marker == "0" {
		return markerID, true, nil
	}
	if len(marker) != 64 {
		return markerID, true, svcerr.ErrInvalidMarker
	}
	decoded, err := hex.DecodeString(marker)
	if err != nil {
		return markerID, true, svcerr.ErrInvalidMarker
	}
	copy(markerID[:], decoded)
	return markerID, true, nil
}

func (s *Service) GetAccountNFTs(ctx context.Context, account string, ledgerIndex string, limit uint32, marker string) (*AccountNFTsResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*AccountNFTsResult, error) {
		accountKey := keylet.Account(accountID)
		exists, err := targetLedger.ExistsContext(ctx, accountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to check account existence: %w", err)
		}
		if !exists {
			return nil, svcerr.ErrAccountNotFound
		}

		// Default an unset limit; the caller (handler ClampLimit) owns the upper bound.
		if limit == 0 {
			limit = 256
		}

		markerID, markerSet, markerErr := parseAccountNFTMarker(marker)
		if markerErr != nil {
			return nil, markerErr
		}

		type nftPage struct {
			key  [32]byte
			page *state.NFTokenPageData
		}
		pages := make(map[[32]byte]*state.NFTokenPageData)
		pageKeys := make([][32]byte, 0)
		if err := targetLedger.ForEachContext(ctx, func(key [32]byte, data []byte) bool {
			if ctx.Err() != nil {
				return false
			}
			if len(data) < 3 {
				return true
			}

			if data[0] != 0x11 { // UInt16 type code 1, field code 1
				return true
			}
			entryType := uint16(data[1])<<8 | uint16(data[2])
			if entryType != 0x0050 { // NFTokenPage type
				return true
			}

			// NFTokenPage key has the owner account ID in bytes 0-19.
			var pageOwner [20]byte
			copy(pageOwner[:], key[0:20])
			if pageOwner != accountID {
				return true
			}

			page, err := state.ParseNFTokenPage(data)
			if err != nil {
				return true
			}
			pages[key] = page
			pageKeys = append(pageKeys, key)
			return true
		}); err != nil {
			return nil, err
		}

		sort.Slice(pageKeys, func(i, j int) bool {
			return bytes.Compare(pageKeys[i][:], pageKeys[j][:]) < 0
		})

		first := keylet.NFTokenPageMin(accountID)
		if markerSet {
			first = keylet.NFTokenPageForToken(first, markerID)
		}
		var current nftPage
		for _, pageKey := range pageKeys {
			if bytes.Compare(pageKey[:], first.Key[:]) > 0 {
				current = nftPage{key: pageKey, page: pages[pageKey]}
				break
			}
		}
		if current.page == nil {
			lastKey := keylet.NFTokenPageMax(accountID).Key
			current = nftPage{key: lastKey, page: pages[lastKey]}
		}

		result := &AccountNFTsResult{
			Account:     account,
			AccountNFTs: make([]NFTInfo, 0),
			LedgerIndex: targetLedger.Sequence(),
			LedgerHash:  targetLedger.Hash(),
			Validated:   validated,
		}

		pastMarker := markerID == ([32]byte{})
		markerFound := false
		visited := make(map[[32]byte]struct{})
		for current.page != nil {
			if _, duplicate := visited[current.key]; duplicate {
				return nil, errors.New("NFTokenPage chain contains a cycle")
			}
			visited[current.key] = struct{}{}

			for _, token := range current.page.NFTokens {
				tokenID := token.NFTokenID
				if !pastMarker {
					maskedComparison := bytes.Compare(tokenID[20:], markerID[20:])
					if maskedComparison < 0 {
						continue
					}
					if maskedComparison == 0 && bytes.Compare(tokenID[:], markerID[:]) < 0 {
						continue
					}
					if tokenID == markerID {
						markerFound = true
						continue
					}
				}
				if markerSet && !markerFound {
					return nil, svcerr.ErrInvalidMarker
				}
				pastMarker = true
				result.AccountNFTs = append(result.AccountNFTs, extractNFTInfo(tokenID, token.URI))
				if uint32(len(result.AccountNFTs)) == limit {
					result.Marker = formatHashHex(tokenID)
					return result, nil
				}
			}

			nextKey := current.page.NextPageMin
			if nextKey == ([32]byte{}) {
				current = nftPage{}
				continue
			}
			current = nftPage{key: nextKey, page: pages[nextKey]}
		}

		if markerSet && !markerFound {
			return nil, svcerr.ErrInvalidMarker
		}
		return result, nil
	})
}

// CurrencyBalance represents a currency balance for gateway_balances
type CurrencyBalance struct {
	Currency string
	Value    string
}

// GatewayBalancesResult contains the result of gateway_balances RPC
type GatewayBalancesResult struct {
	Account        string
	Obligations    map[string]string            // currency -> value
	Balances       map[string][]CurrencyBalance // account -> []balance (hotwallets)
	FrozenBalances map[string][]CurrencyBalance // account -> []balance
	Assets         map[string][]CurrencyBalance // account -> []balance
	Locked         map[string]string            // currency -> value (escrows)
	LedgerIndex    uint32
	LedgerHash     [32]byte
	Validated      bool
}

// addEscrowLocked sums an Escrow into locked by currency ("XRP" or the IOU code).
// MPT escrows are skipped because this response groups obligations by currency.
func addEscrowLocked(locked map[string]tx.Amount, data []byte) {
	esc, err := state.ParseEscrow(data)
	if err != nil {
		return
	}

	var amount tx.Amount
	var currency string
	switch {
	case esc.IsXRP:
		if esc.Amount > state.MaxNativeDrops {
			return
		}
		amount = state.NewXRPAmountFromInt(int64(esc.Amount))
		currency = "XRP"
	case esc.IOUAmount != nil && !esc.IOUAmount.IsMPT():
		amount = *esc.IOUAmount
		currency = amount.Currency
	default:
		return
	}

	existing, ok := locked[currency]
	if !ok {
		locked[currency] = amount
		return
	}
	locked[currency] = addIssuedSaturating(existing, amount)
}

func addIssuedSaturating(existing, add tx.Amount) (result tx.Amount) {
	defer func() {
		if recover() != nil {
			result = state.NewIssuedAmountFromValue(state.MaxMantissa, state.MaxExponent, add.Currency, add.Issuer)
		}
	}()
	sum, err := existing.Add(add)
	if err != nil {
		return existing
	}
	return sum
}

// GetGatewayBalances retrieves obligations and balances for a gateway account
func (s *Service) GetGatewayBalances(ctx context.Context, account string, hotWallets []string, ledgerIndex string) (*GatewayBalancesResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*GatewayBalancesResult, error) {
		hotWalletIDs := make(map[[20]byte]bool)
		for _, hw := range hotWallets {
			_, hwIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(hw)
			if err != nil {
				return nil, fmt.Errorf("%w: %s", svcerr.ErrInvalidHotWallet, hw)
			}
			var hwID [20]byte
			copy(hwID[:], hwIDBytes)
			hotWalletIDs[hwID] = true
		}

		obligations := make(map[string]tx.Amount)         // currency -> total obligations
		hotBalances := make(map[string][]CurrencyBalance) // account -> balances
		frozenBalances := make(map[string][]CurrencyBalance)
		assets := make(map[string][]CurrencyBalance)
		locked := make(map[string]tx.Amount) // currency -> total escrowed

		// Walk the gateway's owner directory: trust lines and escrows only.
		dirKey := keylet.OwnerDir(accountID)
		walkErr := state.DirForEach(contextLedgerView{Ledger: targetLedger, ctx: ctx}, dirKey, func(itemKey [32]byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := targetLedger.ReadContext(ctx, keylet.Keylet{Key: itemKey})
			if err != nil {
				return err
			}
			if data == nil {
				return nil
			}

			entryType, err := state.DecodeType(data)
			if err != nil {
				return nil
			}
			if entryType == entry.TypeEscrow {
				addEscrowLocked(locked, data)
				return nil
			}
			if entryType != entry.TypeRippleState {
				return nil
			}

			rs, err := state.ParseRippleState(data)
			if err != nil {
				return nil
			}

			lowID, _ := decodeAccountIDLocal(rs.LowLimit.Issuer)
			highID, _ := decodeAccountIDLocal(rs.HighLimit.Issuer)

			var isLowAccount bool
			var peerID [20]byte

			if lowID == accountID {
				isLowAccount = true
				peerID = highID
			} else if highID == accountID {
				isLowAccount = false
				peerID = lowID
			} else {
				return nil // Not our account
			}

			if rs.Balance.IsZero() {
				return nil
			}

			// Balance from the gateway's perspective: keep as-is if low, negate if high.
			// Negative = we owe (obligations), positive = they owe us (assets).
			var gatewayBalance tx.Amount
			if isLowAccount {
				gatewayBalance = rs.Balance
			} else {
				gatewayBalance = rs.Balance.Negate()
			}

			peerAddr, _ := addresscodec.EncodeAccountIDToClassicAddress(peerID[:])

			currency := rs.Balance.Currency

			// Gateway froze the line if it set the freeze flag on its own side.
			var isFrozen bool
			if isLowAccount {
				isFrozen = (rs.Flags & state.LsfLowFreeze) != 0
			} else {
				isFrozen = (rs.Flags & state.LsfHighFreeze) != 0
			}

			if hotWalletIDs[peerID] {
				balanceText := gatewayBalance.Negate().Value()
				hotBalances[peerAddr] = append(hotBalances[peerAddr], CurrencyBalance{
					Currency: currency,
					Value:    balanceText,
				})
			} else if gatewayBalance.Signum() > 0 {
				// Gateway holds currency from peer (unusual) — asset.
				balanceText := gatewayBalance.Value()
				assets[peerAddr] = append(assets[peerAddr], CurrencyBalance{
					Currency: currency,
					Value:    balanceText,
				})
			} else if isFrozen {
				balanceText := gatewayBalance.Negate().Value()
				frozenBalances[peerAddr] = append(frozenBalances[peerAddr], CurrencyBalance{
					Currency: currency,
					Value:    balanceText,
				})
			} else {
				// Normal obligation: negate the negative balance to the amount owed.
				owedAmount := gatewayBalance.Negate()
				if existing, ok := obligations[currency]; ok {
					obligations[currency] = addIssuedSaturating(existing, owedAmount)
				} else {
					obligations[currency] = owedAmount
				}
			}

			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}

		obligationsStr := make(map[string]string)
		for curr, amt := range obligations {
			obligationsStr[curr] = amt.Value()
		}

		lockedStr := make(map[string]string, len(locked))
		for curr, amt := range locked {
			lockedStr[curr] = amt.Value()
		}

		result := &GatewayBalancesResult{
			Account:     account,
			LedgerIndex: targetLedger.Sequence(),
			LedgerHash:  targetLedger.Hash(),
			Validated:   validated,
		}

		if len(obligationsStr) > 0 {
			result.Obligations = obligationsStr
		}
		if len(hotBalances) > 0 {
			result.Balances = hotBalances
		}
		if len(frozenBalances) > 0 {
			result.FrozenBalances = frozenBalances
		}
		if len(assets) > 0 {
			result.Assets = assets
		}
		if len(lockedStr) > 0 {
			result.Locked = lockedStr
		}

		return result, nil
	})
}

// NoRippleCheckResult contains the result of noripple_check RPC
type NoRippleCheckResult struct {
	Problems     []string
	Transactions []SuggestedTransaction
	LedgerIndex  uint32
	LedgerHash   [32]byte
	Validated    bool
	Marker       string
	Inspected    uint32
}

// SuggestedTransaction represents a suggested transaction to fix NoRipple issues
type SuggestedTransaction struct {
	TransactionType string
	Account         string
	Fee             string
	Sequence        uint32
	SetFlag         uint32
	Flags           uint32
	LimitAmount     map[string]any
}

// TrustSet transaction flags for NoRipple
const (
	tfSetNoRipple   uint32 = 0x00020000
	tfClearNoRipple uint32 = 0x00040000
)

func (s *Service) noRippleCheckFee(ctx context.Context, targetLedger *ledger.Ledger) (string, error) {
	baseFee, _, _, err := readFeesFromLedgerContext(ctx, targetLedger)
	if err != nil {
		return "", fmt.Errorf("read noripple_check fee: %w", err)
	}

	fee, err := feetrack.ScaleFeeLoad(baseFee, s.feeTrack, false)
	if err != nil {
		return "", fmt.Errorf("scale noripple_check fee: %w", err)
	}

	return strconv.FormatInt(int64(drops.XRPAmount(fee).JSONClipped()), 10), nil
}

// GetNoRippleCheck checks trust lines for proper NoRipple flag settings
func (s *Service) GetNoRippleCheck(ctx context.Context, account string, role string, ledgerIndex string, limit uint32, transactions bool) (*NoRippleCheckResult, error) {
	return s.GetNoRippleCheckPage(ctx, account, role, ledgerIndex, limit, "", transactions)
}

// GetNoRippleCheckPage checks one bounded owner-directory page for trust-line
// NoRipple problems. Account-level warnings are emitted only on the first
// page, matching the released RPC contract.
func (s *Service) GetNoRippleCheckPage(ctx context.Context, account string, role string, ledgerIndex string, limit uint32, marker string, transactions bool) (*NoRippleCheckResult, error) {
	return withAccountQuery(s, ctx, account, ledgerIndex, func(targetLedger *ledger.Ledger, accountID [20]byte, validated bool) (*NoRippleCheckResult, error) {
		accountKey := keylet.Account(accountID)
		exists, err := targetLedger.ExistsContext(ctx, accountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to check account existence: %w", err)
		}
		if !exists {
			return nil, svcerr.ErrAccountNotFound
		}
		afterKey, hintPage, hasMarker, err := parseDirMarker(marker)
		if err != nil {
			return nil, err
		}

		data, err := targetLedger.ReadContext(ctx, accountKey)
		if err != nil {
			return nil, fmt.Errorf("failed to read account: %w", err)
		}

		accountRoot, err := state.ParseAccountRoot(data)
		if err != nil {
			return nil, fmt.Errorf("failed to parse account data: %w", err)
		}

		roleGateway := role == "gateway"
		if !roleGateway && role != "user" {
			return nil, errors.New("invalid role: must be 'gateway' or 'user'")
		}

		// Default an unset limit; the caller (handler ClampLimit) owns the upper bound.
		if limit == 0 {
			limit = 300
		}

		bDefaultRipple := (accountRoot.Flags & state.LsfDefaultRipple) != 0

		var problems []string
		var suggestedTxs []SuggestedTransaction
		seq := accountRoot.Sequence
		feeStr := ""
		feeLoaded := false
		loadFee := func() error {
			if feeLoaded {
				return nil
			}
			var err error
			feeStr, err = s.noRippleCheckFee(ctx, targetLedger)
			if err != nil {
				return err
			}
			feeLoaded = true
			return nil
		}

		if !hasMarker && bDefaultRipple && !roleGateway {
			problems = append(problems, "You appear to have set your default ripple flag even though you are not a gateway. This is not recommended unless you are experimenting")
		} else if !hasMarker && roleGateway && !bDefaultRipple {
			problems = append(problems, "You should immediately set your default ripple flag")
			if transactions {
				if err := loadFee(); err != nil {
					return nil, err
				}
				suggestedTxs = append(suggestedTxs, SuggestedTransaction{
					TransactionType: "AccountSet",
					Account:         account,
					Fee:             feeStr,
					Sequence:        seq,
					SetFlag:         8, // asfDefaultRipple
				})
				seq++
			}
		}

		// Walk owner directory checking NoRipple, capping both reported problems
		// and inspected entries. The extra probe is not charged and only decides
		// whether the response needs a continuation marker.
		problemCount := uint32(0)
		walked, walkErr := ownerDirAfterStrict(
			ctx,
			targetLedger,
			accountID,
			afterKey,
			hintPage,
			hasMarker,
			ownerDirQueryMaxEntries,
			0,
			func(itemKey [32]byte, entryData []byte) (bool, error) {
				entryType, err := state.DecodeType(entryData)
				if err != nil || entryType != entry.TypeRippleState {
					return false, nil
				}

				rs, err := state.ParseRippleState(entryData)
				if err != nil {
					return false, nil
				}

				// Owner-directory membership implies ownership; low/high selects our side.
				lowID, _ := decodeAccountIDLocal(rs.LowLimit.Issuer)
				highID, _ := decodeAccountIDLocal(rs.HighLimit.Issuer)

				var isLowAccount bool
				var peerAccount string

				if lowID == accountID {
					isLowAccount = true
					peerAccount = rs.HighLimit.Issuer
				} else if highID == accountID {
					isLowAccount = false
					peerAccount = rs.LowLimit.Issuer
				} else {
					return false, nil // Not our account
				}

				var bNoRipple bool
				if isLowAccount {
					bNoRipple = (rs.Flags & state.LsfLowNoRipple) != 0
				} else {
					bNoRipple = (rs.Flags & state.LsfHighNoRipple) != 0
				}

				currency := rs.Balance.Currency

				var problem string
				needFix := false
				if bNoRipple && roleGateway {
					problem = "You should clear the no ripple flag on your " + currency + " line to " + peerAccount
					needFix = true
				} else if !roleGateway && !bNoRipple {
					problem = "You should probably set the no ripple flag on your " + currency + " line to " + peerAccount
					needFix = true
				}

				if needFix {
					problems = append(problems, problem)
					problemCount++

					if err := loadFee(); err != nil {
						return false, err
					}

					if transactions {
						var limitValue string
						if isLowAccount {
							limitValue = rs.LowLimit.Value()
						} else {
							limitValue = rs.HighLimit.Value()
						}

						var flags uint32
						if bNoRipple {
							flags = tfClearNoRipple
						} else {
							flags = tfSetNoRipple
						}

						suggestedTxs = append(suggestedTxs, SuggestedTransaction{
							TransactionType: "TrustSet",
							Account:         account,
							Fee:             feeStr,
							Sequence:        seq,
							Flags:           flags,
							LimitAmount: map[string]any{
								"currency": currency,
								"issuer":   peerAccount,
								"value":    limitValue,
							},
						})
						seq++
					}
				}

				return problemCount >= limit, nil
			},
		)
		if walkErr != nil {
			return nil, walkErr
		}

		return &NoRippleCheckResult{
			Problems:     problems,
			Transactions: suggestedTxs,
			LedgerIndex:  targetLedger.Sequence(),
			LedgerHash:   targetLedger.Hash(),
			Validated:    validated,
			Marker:       walked.Marker,
			Inspected:    walked.Inspected,
		}, nil
	})
}

// extractNFTInfo extracts NFT details from the NFTokenID
func extractNFTInfo(tokenID [32]byte, uri string) NFTInfo {
	// NFTokenID format (32 bytes):
	// Bytes 0-1: Flags (2 bytes, big endian)
	// Bytes 2-3: TransferFee (2 bytes, big endian)
	// Bytes 4-23: Issuer AccountID (20 bytes)
	// Bytes 24-27: Taxon (ciphered, 4 bytes, big endian)
	// Bytes 28-31: Sequence (4 bytes, big endian)

	flags := uint16(tokenID[0])<<8 | uint16(tokenID[1])
	transferFee := uint16(tokenID[2])<<8 | uint16(tokenID[3])

	var issuerID [20]byte
	copy(issuerID[:], tokenID[4:24])
	issuer, _ := addresscodec.EncodeAccountIDToClassicAddress(issuerID[:])

	cipheredTaxon := uint32(tokenID[24])<<24 | uint32(tokenID[25])<<16 | uint32(tokenID[26])<<8 | uint32(tokenID[27])
	sequence := uint32(tokenID[28])<<24 | uint32(tokenID[29])<<16 | uint32(tokenID[30])<<8 | uint32(tokenID[31])

	// The taxon cipher is an XOR mask, so applying it again recovers the taxon.
	taxon := nftoken.CipheredTaxon(sequence, cipheredTaxon)

	return NFTInfo{
		Flags:        flags,
		Issuer:       issuer,
		NFTokenID:    protocol.Hash256Hex(tokenID),
		NFTokenTaxon: taxon,
		URI:          uri,
		NFTSerial:    sequence,
		TransferFee:  transferFee,
	}
}

// DepositAuthorizedResult contains the result of deposit_authorized RPC
type DepositAuthorizedResult struct {
	SourceAccount      string
	DestinationAccount string
	DepositAuthorized  bool
	LedgerIndex        uint32
	LedgerHash         [32]byte
	Validated          bool
}

// GetDepositAuthorized reports whether sourceAccount may deposit to
// destinationAccount. Supplied credentials are validated on-ledger (existence,
// acceptance, expiry, ownership, duplicates) before the credential-based
// preauth check.
func (s *Service) GetDepositAuthorized(ctx context.Context, sourceAccount string, destinationAccount string, ledgerIndex string, credentials []string) (*DepositAuthorizedResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetLedger, validated, err := s.resolveLedgerForQuery(ctx, ledgerIndex)
	if err != nil {
		return nil, err
	}

	_, srcIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(sourceAccount)
	if err != nil {
		return nil, fmt.Errorf("invalid source_account address: %w", err)
	}
	var srcID [20]byte
	copy(srcID[:], srcIDBytes)

	_, dstIDBytes, err := addresscodec.DecodeClassicAddressToAccountID(destinationAccount)
	if err != nil {
		return nil, fmt.Errorf("invalid destination_account address: %w", err)
	}
	var dstID [20]byte
	copy(dstID[:], dstIDBytes)

	srcKey := keylet.Account(srcID)
	exists, err := targetLedger.ExistsContext(ctx, srcKey)
	if err != nil {
		return nil, fmt.Errorf("failed to check source account existence: %w", err)
	}
	if !exists {
		return nil, svcerr.ErrSrcAccountNotFound
	}

	dstKey := keylet.Account(dstID)
	exists, err = targetLedger.ExistsContext(ctx, dstKey)
	if err != nil {
		return nil, fmt.Errorf("failed to check destination account existence: %w", err)
	}
	if !exists {
		return nil, svcerr.ErrDstAccountNotFound
	}

	dstData, err := targetLedger.ReadContext(ctx, dstKey)
	if err != nil {
		return nil, fmt.Errorf("failed to read destination account: %w", err)
	}

	dstAccountRoot, err := state.ParseAccountRoot(dstData)
	if err != nil {
		return nil, fmt.Errorf("failed to parse destination account data: %w", err)
	}

	depositAuthRequired := (dstAccountRoot.Flags & state.LsfDepositAuth) != 0

	// Self-deposit is always authorized.
	sameAccount := srcID == dstID

	// Validate credentials on-ledger if provided.
	var sortedCredPairs []keylet.CredentialPair
	credentialsPresent := len(credentials) > 0
	if credentialsPresent {
		sortedCredPairs, err = validateCredentialsOnLedger(ctx, targetLedger, credentials, srcID)
		if err != nil {
			return nil, err
		}
	}

	depositAuthorized := true
	if depositAuthRequired && !sameAccount {
		// Direct account-to-account preauth.
		depositPreauthKey := keylet.DepositPreauth(dstID, srcID)
		exists, err := targetLedger.ExistsContext(ctx, depositPreauthKey)
		if err != nil {
			return nil, fmt.Errorf("failed to check deposit preauthorization: %w", err)
		}
		depositAuthorized = exists

		// Fall back to credential-based preauth.
		if !depositAuthorized && credentialsPresent {
			credPreauthKey := keylet.DepositPreauthCredentials(dstID, sortedCredPairs)
			exists, err := targetLedger.ExistsContext(ctx, credPreauthKey)
			if err != nil {
				return nil, fmt.Errorf("failed to check credential deposit preauthorization: %w", err)
			}
			depositAuthorized = exists
		}
	}

	return &DepositAuthorizedResult{
		SourceAccount:      sourceAccount,
		DestinationAccount: destinationAccount,
		DepositAuthorized:  depositAuthorized,
		LedgerIndex:        targetLedger.Sequence(),
		LedgerHash:         targetLedger.Hash(),
		Validated:          validated,
	}, nil
}

// validateCredentialsOnLedger checks each credential ID against the ledger
// (existence, acceptance, expiry, ownership subject==srcAcct, duplicate
// issuer+type) and returns the sorted pairs for the preauth lookup. Errors wrap
// svcerr.ErrBadCredentials so the handler maps them via errors.Is.
func validateCredentialsOnLedger(ctx context.Context, targetLedger *ledger.Ledger, credentials []string, srcAcct [20]byte) ([]keylet.CredentialPair, error) {
	type credKey struct {
		issuer         [20]byte
		credentialType string
	}

	seen := make(map[credKey]struct{})
	pairs := make([]keylet.CredentialPair, 0, len(credentials))

	// Parent close time in Ripple-epoch seconds for the expiry check.
	var parentCloseTimeSecs uint32
	if t := targetLedger.ParentCloseTime(); !t.IsZero() {
		switch secs := protocol.RippleSeconds(t); {
		case secs > math.MaxUint32:
			parentCloseTimeSecs = math.MaxUint32
		case secs > 0:
			parentCloseTimeSecs = uint32(secs)
		}
	}

	for _, credHex := range credentials {
		var credHash [32]byte
		if credHex != "0" {
			credHashBytes, err := hex.DecodeString(credHex)
			if err != nil || len(credHashBytes) != len(credHash) {
				return nil, fmt.Errorf("%w: credentials don't exist", svcerr.ErrBadCredentials)
			}
			copy(credHash[:], credHashBytes)
		}
		// A zero key names an entry that cannot exist.
		if credHash == ([32]byte{}) {
			return nil, fmt.Errorf("%w: credentials don't exist", svcerr.ErrBadCredentials)
		}

		credKeylet := keylet.CredentialByID(credHash)
		credData, err := targetLedger.ReadContext(ctx, credKeylet)
		if err != nil {
			return nil, err
		}
		if credData == nil {
			return nil, fmt.Errorf("%w: credentials don't exist", svcerr.ErrBadCredentials)
		}

		credEntry, err := credential.ParseCredentialEntry(credData)
		if err != nil {
			return nil, fmt.Errorf("%w: credentials don't exist", svcerr.ErrBadCredentials)
		}

		// Check accepted flag.
		if !credEntry.IsAccepted() {
			return nil, fmt.Errorf("%w: credentials aren't accepted", svcerr.ErrBadCredentials)
		}

		// Check expiry.
		if credential.CheckCredentialExpired(credEntry, parentCloseTimeSecs) {
			return nil, fmt.Errorf("%w: credentials are expired", svcerr.ErrBadCredentials)
		}

		// Check ownership: subject must match source account.
		if credEntry.Subject != srcAcct {
			return nil, fmt.Errorf("%w: credentials doesn't belong to the root account", svcerr.ErrBadCredentials)
		}

		// Check for duplicates (same issuer + credentialType).
		key := credKey{
			issuer:         credEntry.Issuer,
			credentialType: string(credEntry.CredentialType),
		}
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("%w: duplicates in credentials", svcerr.ErrBadCredentials)
		}
		seen[key] = struct{}{}

		pairs = append(pairs, keylet.CredentialPair{
			Issuer:         credEntry.Issuer,
			CredentialType: credEntry.CredentialType,
		})
	}

	// Sort by (issuer, credentialType) for a deterministic keylet.
	sort.Slice(pairs, func(i, j int) bool {
		cmp := bytes.Compare(pairs[i].Issuer[:], pairs[j].Issuer[:])
		if cmp != 0 {
			return cmp < 0
		}
		return bytes.Compare(pairs[i].CredentialType, pairs[j].CredentialType) < 0
	})

	return pairs, nil
}
