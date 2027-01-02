package state

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/keylet"
	ledgerfields "github.com/LeJamon/go-xrpl/ledger/entry"
)

// DirNodeMaxPages is the maximum number of directory pages allowed
// without the fixDirectoryLimit amendment.
// Reference: rippled Protocol.h dirNodeMaxPages = 262144
const DirNodeMaxPages uint64 = 262144

// ErrDirFull is returned when a directory cannot accept more entries
// because the page limit has been reached.
var ErrDirFull = errors.New("directory full")

var ErrMalformedDirectory = errors.New("malformed directory")

var ErrDirectoryRootOccupied = fmt.Errorf("%w: root is not a DirectoryNode", ErrMalformedDirectory)

// DirectoryNode represents a directory ledger entry
type DirectoryNode struct {
	// Common fields
	Flags         uint32
	RootIndex     [32]byte
	Indexes       [][32]byte // List of object keys in this directory page
	IndexNext     uint64     // Next page index (0 if none)
	IndexPrevious uint64     // Previous page index (0 if none)

	// indexNextSet / indexPreviousSet track whether the link fields are
	// *present* on the page, independent of their value. rippled writes
	// sfIndexNext / sfIndexPrevious via setFieldU64, which keeps a field present
	// even at value 0: a directory that grew to several pages and then collapsed
	// back to a single root carries zero-valued links, whereas a directory that
	// was only ever one page omits them entirely. Tracking presence lets a
	// collapsed root re-serialize IndexNext=0 / IndexPrevious=0 instead of
	// dropping them. Dropping the zero links forked both the SLE (account_hash)
	// and the ModifiedNode metadata, whose present-field set is parsed back from
	// these same serialized bytes.
	indexNextSet     bool
	indexPreviousSet bool

	// Owner directory specific
	Owner    [20]byte // Account that owns this directory (only for owner dirs)
	ownerSet bool

	// Book directory specific (for offer books)
	TakerPaysCurrency [20]byte
	TakerPaysIssuer   [20]byte
	TakerGetsCurrency [20]byte
	TakerGetsIssuer   [20]byte
	ExchangeRate      uint64 // Quality encoded as uint64

	// MPT-denominated book directories (MPTokensV2). When a book side is an
	// MPT, the directory carries the 192-bit MPTokenIssuanceID *instead of* the
	// currency/issuer pair for that side (rippled setBookDir visits the asset:
	// Issue → TakerPaysCurrency/Issuer, MPTIssue → TakerPaysMPT). nil = not an
	// MPT side.
	TakerPaysMPT *[24]byte
	TakerGetsMPT *[24]byte

	// Optional fields (per rippled ledger_entries.macro)
	NFTokenID [32]byte // For NFToken offer directories
	DomainID  [32]byte // For permissioned domain directories

	// Transaction threading fields. DirectoryNode is a threaded type once
	// the fixPreviousTxnID amendment is enabled, so these must survive a
	// parse→serialize round-trip. Dropping them caused an in-place
	// directory modify (dirRemove + dirInsert of the same key, e.g. a
	// SignerListSet replace) to differ from its pre-tx bytes only in the
	// threading fields; metadata then emitted a spurious ModifiedNode and
	// the threaded PreviousTxnID was bumped when rippled left it untouched
	// (rippled peeks the SLE and mutates sfIndexes in place, preserving
	// sfPreviousTxnID). Reference: ApplyStateTable.cpp:156-157.
	PreviousTxnID     [32]byte
	PreviousTxnLgrSeq uint32
	decoded           ledgerfields.DirectoryNode
}

// SetIndexNext sets the next-page link and marks it present, mirroring
// rippled's setFieldU64(sfIndexNext): the field then serializes even at value 0.
func (d *DirectoryNode) SetIndexNext(page uint64) {
	d.IndexNext = page
	d.indexNextSet = true
}

// SetIndexPrevious sets the previous-page link and marks it present, the
// counterpart to SetIndexNext.
func (d *DirectoryNode) SetIndexPrevious(page uint64) {
	d.IndexPrevious = page
	d.indexPreviousSet = true
}

// cMinValue is the minimum normalized mantissa value (10^15)
const cMinValue uint64 = 1000000000000000

// tenTo17 is 10^17
var tenTo17 = new(big.Int).Exp(big.NewInt(10), big.NewInt(17), nil)

// GetRateWithNumberContext calculates the quality/exchange rate for an offer.
// This matches rippled's getRate(offerOut, offerIn), which returns
// divide(offerIn, offerOut) packed into a 64-bit quality code.
// Reference: rippled STAmount.cpp getRate / STAmount.h line 693-694:
//
//	"Rate: smaller is better, the taker wants the most out: in/out"
//
// Lower rate value = better for taker (they pay less per unit they get).
// Returns uint64 encoded as: (exponent+100) << 56 | mantissa, or 0 when the
// offer is "too good" (zero result) or the rate overflows ("very bad offer"),
// mirroring rippled's try/catch that returns 0 on any divide exception.
//
// The quotient is rounded by the shared divideIOU core, which is gated on
// fixUniversalNumber: round-to-nearest-ties-to-even on mainnet, truncation in
// the legacy regime. A blind truncation here diverged from rippled (and from
// Amount.Div) on roughly half of non-terminating ratios, shifting the
// ExchangeRate baked into BookDirectory keys.
func GetRateWithNumberContext(
	offerOut, offerIn Amount,
	ctx NumberContext,
) (rate uint64) {
	// rippled wraps getRate's divide in try/catch and returns 0 on overflow.
	// divideIOU normalizes through the IOU/Number path, which panics on
	// exponent overflow, so recover here to reproduce the "very bad offer" 0.
	defer func() {
		if recover() != nil {
			rate = 0
		}
	}()

	if offerOut.IsZero() || offerIn.IsZero() {
		return 0
	}
	if r, ok := divideNoIssueNumber(offerIn, offerOut, ctx); ok {
		if r.IsZero() {
			return 0
		}
		mantissa, exponent := rateMantissa(r)
		return uint64(exponent+100)<<56 | mantissa
	}

	numVal, numOffset := rateMantissa(offerIn)
	denVal, denOffset := rateMantissa(offerOut)
	if numVal == 0 || denVal == 0 {
		return 0
	}

	r := divideIOUWithNumberContext(
		numVal,
		numOffset,
		denVal,
		denOffset,
		false,
		"",
		"",
		ctx,
		RoundToNearest,
	)
	if r.IsZero() {
		return 0
	}
	// Quality stores the magnitude even when quotient canonicalization changes the sign.
	mantissa, exponent := rateMantissa(r)
	return uint64(exponent+100)<<56 | mantissa
}

// rateMantissa returns a nonzero amount's unsigned mantissa and exponent,
// scaling integral amounts up to at least 10^15 for division.
func rateMantissa(a Amount) (uint64, int) {
	if raw, ok := a.RawMPTValue(); ok {
		return raw.Magnitude, 0
	}
	if a.isIntegral() {
		m := a.Mantissa()
		var v uint64
		if m < 0 {
			v = uint64(-(m + 1)) + 1
		} else {
			v = uint64(m)
		}
		offset := 0
		for v < cMinValue && v > 0 {
			v *= 10
			offset--
		}
		return v, offset
	}
	m := a.IOU().Mantissa()
	if m < 0 {
		m = -m
	}
	return uint64(m), a.IOU().Exponent()
}

// SerializeDirectoryNode serializes a DirectoryNode to binary format
func SerializeDirectoryNode(dir *DirectoryNode, isBookDir bool) ([]byte, error) {
	entry := dir.decoded
	entry.SetFlagsValue(dir.Flags)
	entry.SetRootIndexValue(dir.RootIndex)

	// Emit the link fields when present or non-zero. A multi-page directory
	// that collapses back to a single root keeps zero-valued links present (see
	// DirectoryNode.indexNextSet); emitting only on non-zero would drop them and
	// fork the ledger.
	if dir.IndexNext != 0 || dir.indexNextSet {
		entry.SetIndexNextValue(dir.IndexNext)
	} else if !entry.HasIndexNext() {
		entry.ClearIndexNext()
	}
	if dir.IndexPrevious != 0 || dir.indexPreviousSet {
		entry.SetIndexPreviousValue(dir.IndexPrevious)
	} else if !entry.HasIndexPrevious() {
		entry.ClearIndexPrevious()
	}

	var zeroAccount [20]byte
	ownerUnchanged := false
	if entry.HasOwner() {
		original, err := entry.GetOwner()
		if err != nil {
			return nil, fmt.Errorf("failed to decode directory owner: %w", err)
		}
		ownerUnchanged = original == dir.Owner
	}
	if !ownerUnchanged && (dir.ownerSet || dir.Owner != zeroAccount) {
		if err := entry.SetOwnerValue(dir.Owner); err != nil {
			return nil, fmt.Errorf("failed to encode directory owner: %w", err)
		}
	} else if !ownerUnchanged {
		entry.ClearOwner()
	}

	// Include book directory fields if they exist. These fields may exist even
	// on owner directory pages because they are stored in ledger state.
	hasBookFields := isBookDir || dir.ExchangeRate != 0 ||
		dir.TakerPaysCurrency != [20]byte{} || dir.TakerPaysIssuer != [20]byte{} ||
		dir.TakerGetsCurrency != [20]byte{} || dir.TakerGetsIssuer != [20]byte{} ||
		dir.TakerPaysMPT != nil || dir.TakerGetsMPT != nil ||
		entry.HasTakerPaysCurrency() || entry.HasTakerPaysIssuer() ||
		entry.HasTakerGetsCurrency() || entry.HasTakerGetsIssuer() ||
		entry.HasTakerPaysMPT() || entry.HasTakerGetsMPT() || entry.HasExchangeRate()

	if hasBookFields {
		if dir.TakerPaysMPT != nil {
			entry.ClearTakerPaysCurrency()
			entry.ClearTakerPaysIssuer()
			entry.SetTakerPaysMPTValue(*dir.TakerPaysMPT)
		} else {
			entry.ClearTakerPaysMPT()
			paysCurrencyUnchanged := false
			if entry.HasTakerPaysCurrency() {
				original, err := entry.GetTakerPaysCurrency()
				if err != nil {
					return nil, err
				}
				paysCurrencyUnchanged = original == dir.TakerPaysCurrency
			}
			if isBookDir || dir.TakerPaysCurrency != [20]byte{} || paysCurrencyUnchanged {
				entry.SetTakerPaysCurrencyValue(dir.TakerPaysCurrency)
			} else {
				entry.ClearTakerPaysCurrency()
			}
			paysIssuerUnchanged := false
			if entry.HasTakerPaysIssuer() {
				original, err := entry.GetTakerPaysIssuer()
				if err != nil {
					return nil, err
				}
				paysIssuerUnchanged = original == dir.TakerPaysIssuer
			}
			if isBookDir || dir.TakerPaysIssuer != [20]byte{} || paysIssuerUnchanged {
				entry.SetTakerPaysIssuerValue(dir.TakerPaysIssuer)
			} else {
				entry.ClearTakerPaysIssuer()
			}
		}
		if dir.TakerGetsMPT != nil {
			entry.ClearTakerGetsCurrency()
			entry.ClearTakerGetsIssuer()
			entry.SetTakerGetsMPTValue(*dir.TakerGetsMPT)
		} else {
			entry.ClearTakerGetsMPT()
			getsCurrencyUnchanged := false
			if entry.HasTakerGetsCurrency() {
				original, err := entry.GetTakerGetsCurrency()
				if err != nil {
					return nil, err
				}
				getsCurrencyUnchanged = original == dir.TakerGetsCurrency
			}
			if isBookDir || dir.TakerGetsCurrency != [20]byte{} || getsCurrencyUnchanged {
				entry.SetTakerGetsCurrencyValue(dir.TakerGetsCurrency)
			} else {
				entry.ClearTakerGetsCurrency()
			}
			getsIssuerUnchanged := false
			if entry.HasTakerGetsIssuer() {
				original, err := entry.GetTakerGetsIssuer()
				if err != nil {
					return nil, err
				}
				getsIssuerUnchanged = original == dir.TakerGetsIssuer
			}
			if isBookDir || dir.TakerGetsIssuer != [20]byte{} || getsIssuerUnchanged {
				entry.SetTakerGetsIssuerValue(dir.TakerGetsIssuer)
			} else {
				entry.ClearTakerGetsIssuer()
			}
		}
		exchangeRateUnchanged := false
		if entry.HasExchangeRate() {
			original, err := entry.GetExchangeRate()
			if err != nil {
				return nil, err
			}
			exchangeRateUnchanged = original == dir.ExchangeRate
		}
		if isBookDir || dir.ExchangeRate != 0 || exchangeRateUnchanged {
			entry.SetExchangeRateValue(dir.ExchangeRate)
		} else {
			entry.ClearExchangeRate()
		}
	}

	var zeroHash [32]byte
	nfTokenIDUnchanged := false
	if entry.HasNFTokenID() {
		original, err := entry.GetNFTokenID()
		if err != nil {
			return nil, err
		}
		nfTokenIDUnchanged = original == dir.NFTokenID
	}
	if dir.NFTokenID != zeroHash || nfTokenIDUnchanged {
		entry.SetNFTokenIDValue(dir.NFTokenID)
	} else {
		entry.ClearNFTokenID()
	}
	domainIDUnchanged := false
	if entry.HasDomainID() {
		original, err := entry.GetDomainID()
		if err != nil {
			return nil, err
		}
		domainIDUnchanged = original == dir.DomainID
	}
	if dir.DomainID != zeroHash || domainIDUnchanged {
		entry.SetDomainIDValue(dir.DomainID)
	} else {
		entry.ClearDomainID()
	}

	previousTxnIDUnchanged := false
	if entry.HasPreviousTxnID() {
		original, err := entry.GetPreviousTxnID()
		if err != nil {
			return nil, err
		}
		previousTxnIDUnchanged = original == dir.PreviousTxnID
	}
	if dir.PreviousTxnID != zeroHash || previousTxnIDUnchanged {
		entry.SetPreviousTxnIDValue(dir.PreviousTxnID)
	} else {
		entry.ClearPreviousTxnID()
	}
	previousTxnLgrSeqUnchanged := entry.HasPreviousTxnLgrSeq() && entry.PreviousTxnLgrSeq == dir.PreviousTxnLgrSeq
	if dir.PreviousTxnLgrSeq != 0 || previousTxnLgrSeqUnchanged {
		entry.SetPreviousTxnLgrSeqValue(dir.PreviousTxnLgrSeq)
	} else {
		entry.ClearPreviousTxnLgrSeq()
	}

	// sfIndexes is required on ltDIR_NODE, so EncodeWithIndexes emits it even
	// when an emptied root keeps an explicit empty Vector256 field.
	return entry.EncodeWithIndexes(dir.Indexes)
}

// ParseDirectoryNode parses a DirectoryNode from binary data
func ParseDirectoryNode(data []byte) (*DirectoryNode, error) {
	var decoded ledgerfields.DirectoryNode
	indexes, err := decoded.DecodeWithIndexes(data)
	if err != nil {
		return nil, fmt.Errorf("failed to decode DirectoryNode: %w", err)
	}
	return directoryNodeFromEntry(&decoded, indexes)
}

// DirectoryNodeFromEntry builds a parsed directory without modifying the shared entry.
func DirectoryNodeFromEntry(decoded *ledgerfields.DirectoryNode) (*DirectoryNode, error) {
	return directoryNodeFromEntry(decoded, nil)
}

func directoryNodeFromEntry(decoded *ledgerfields.DirectoryNode, indexes ledgerfields.Vector256Value) (*DirectoryNode, error) {
	dir := &DirectoryNode{
		Flags:             decoded.Flags,
		PreviousTxnLgrSeq: decoded.PreviousTxnLgrSeq,
		decoded:           *decoded,
	}
	var err error
	dir.RootIndex, err = decoded.GetRootIndex()
	if err != nil {
		return nil, err
	}
	if indexes == nil {
		indexes, err = decoded.GetIndexes()
		if err != nil {
			return nil, fmt.Errorf("failed to decode DirectoryNode.Indexes: %w", err)
		}
	}
	if len(indexes) != 0 {
		dir.Indexes = indexes
	}
	// Keep the required field present in the snapshot. Only dir.Indexes owns its values.
	dir.decoded.SetIndexes(nil)
	if decoded.HasIndexNext() {
		dir.IndexNext, err = decoded.GetIndexNext()
		if err != nil {
			return nil, err
		}
		dir.indexNextSet = true
	}
	if decoded.HasIndexPrevious() {
		dir.IndexPrevious, err = decoded.GetIndexPrevious()
		if err != nil {
			return nil, err
		}
		dir.indexPreviousSet = true
	}
	if decoded.HasOwner() {
		dir.Owner, err = decoded.GetOwner()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasTakerPaysCurrency() {
		dir.TakerPaysCurrency, err = decoded.GetTakerPaysCurrency()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasTakerPaysIssuer() {
		dir.TakerPaysIssuer, err = decoded.GetTakerPaysIssuer()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasTakerGetsCurrency() {
		dir.TakerGetsCurrency, err = decoded.GetTakerGetsCurrency()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasTakerGetsIssuer() {
		dir.TakerGetsIssuer, err = decoded.GetTakerGetsIssuer()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasTakerPaysMPT() {
		value, err := decoded.GetTakerPaysMPT()
		if err != nil {
			return nil, err
		}
		dir.TakerPaysMPT = &value
	}
	if decoded.HasTakerGetsMPT() {
		value, err := decoded.GetTakerGetsMPT()
		if err != nil {
			return nil, err
		}
		dir.TakerGetsMPT = &value
	}
	if decoded.HasExchangeRate() {
		dir.ExchangeRate, err = decoded.GetExchangeRate()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasNFTokenID() {
		dir.NFTokenID, err = decoded.GetNFTokenID()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasDomainID() {
		dir.DomainID, err = decoded.GetDomainID()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasPreviousTxnID() {
		dir.PreviousTxnID, err = decoded.GetPreviousTxnID()
		if err != nil {
			return nil, err
		}
	}
	if decoded.HasPreviousTxnLgrSeq() {
		dir.PreviousTxnLgrSeq = decoded.PreviousTxnLgrSeq
	}
	return dir, nil
}

// DirInsertResult contains the result of a directory insert operation
type DirInsertResult struct {
	Page          uint64   // Page where the item was inserted
	Created       bool     // True if the directory was created
	Modified      bool     // True if an existing directory was modified
	DirKey        [32]byte // Key of the directory node that was modified/created
	PreviousState *DirectoryNode
	NewState      *DirectoryNode
	// For multi-page support:
	RootModified      bool           // True if root was modified (for IndexPrevious update)
	RootPrevState     *DirectoryNode // Previous state of root (if root was modified)
	RootNewState      *DirectoryNode // New state of root
	NewPageCreated    bool           // True if a new page was created
	NewPageKey        [32]byte       // Key of the new page created
	NewPageState      *DirectoryNode // State of the new page
	PrevPageModified  bool           // True if previous page was modified (IndexNext update)
	PrevPageKey       [32]byte       // Key of the previous page
	PrevPagePrevState *DirectoryNode // Previous state of prev page
	PrevPageNewState  *DirectoryNode // New state of prev page
}

// dirNodeMaxEntries is the maximum number of entries per directory page (matches rippled)
const dirNodeMaxEntries = 32

// DirInsertOwner records the owner on every new page, including the zero account.
func DirInsertOwner(view LedgerView, owner [20]byte, itemKey [32]byte) (*DirInsertResult, error) {
	return DirInsert(view, keylet.OwnerDir(owner), itemKey, false, func(dir *DirectoryNode) {
		dir.Owner = owner
		dir.ownerSet = true
	})
}

// DirInsert adds an item to a directory, creating the directory if needed.
// Returns the page number where the item was inserted.
// Follows rippled's dirAdd algorithm for multi-page directory support.
//
// preserveOrder mirrors rippled's ApplyView::dirAppend (true, ApplyView.h:
// 280-296 — book directories: append at end to preserve insertion order
// across consume-oldest-first offer matching) vs ApplyView::dirInsert
// (false, ApplyView.h:317-333 — owner/NFT/credential/etc directories:
// keep sfIndexes sorted within a page). Callers must choose the value
// matching the directory's semantic role; the previous implementation
// inferred this from taker-field presence on the page, which would
// silently flip on any future directory variant that set taker fields
// without being a book.
func DirInsert(view LedgerView, dirKey keylet.Keylet, itemKey [32]byte, preserveOrder bool, setupFunc func(*DirectoryNode)) (*DirInsertResult, error) {
	result := &DirInsertResult{
		DirKey: dirKey.Key,
	}

	exists, err := view.Exists(keylet.Keylet{Key: dirKey.Key, Type: ledgerfields.TypeAny})
	if err != nil {
		return nil, err
	}
	// preserveOrder implies a book directory (sfTakerPays/sfTakerGets
	// fields). Use it as the SerializeDirectoryNode is-book hint so the
	// page serializes with taker fields even when the setupFunc happens
	// to set them all to zero (the same outcome as the previous taker-
	// field heuristic, just driven by the explicit caller signal).
	isBookDir := preserveOrder

	if !exists {
		// No root exists - create it with the item
		dir := &DirectoryNode{
			RootIndex: dirKey.Key,
			Indexes:   [][32]byte{itemKey},
		}
		if setupFunc != nil {
			setupFunc(dir)
		}
		result.Created = true
		result.Page = 0
		result.NewState = dir
		result.DirKey = dirKey.Key

		// Serialize and store
		data, err := SerializeDirectoryNode(dir, isBookDir)
		if err != nil {
			return nil, err
		}
		if err := view.Insert(dirKey, data); err != nil {
			return nil, err
		}
		return result, nil
	}

	// Root exists - read it
	rootData, err := view.Read(dirKey)
	if err != nil {
		return nil, err
	}
	if rootData == nil {
		return nil, ErrDirectoryRootOccupied
	}
	root, err := ParseDirectoryNode(rootData)
	if err != nil {
		return nil, fmt.Errorf("%w: parse root: %w", ErrMalformedDirectory, err)
	}

	// Get the last page number from root's IndexPrevious
	page := root.IndexPrevious
	node := root
	nodeKey := dirKey.Key

	// If page != 0, load that page as the node to insert into
	if page != 0 {
		pageKeylet := keylet.DirPage(dirKey.Key, page)
		nodeKey = pageKeylet.Key
		pageData, err := view.Read(pageKeylet)
		if err != nil {
			return nil, err
		}
		if pageData == nil {
			return nil, fmt.Errorf("%w: root back-pointer broken", ErrMalformedDirectory)
		}
		node, err = ParseDirectoryNode(pageData)
		if err != nil {
			return nil, fmt.Errorf("%w: parse last page: %w", ErrMalformedDirectory, err)
		}
	}

	// Check if current page has space
	if len(node.Indexes) < dirNodeMaxEntries {
		// Has space - add item to current page
		prevNode := *node
		// Reference: rippled ApplyView.cpp dirAdd() lines 68-91.
		// Book directories preserve insertion order — offer matching
		// consumes oldest-first within a quality level. All other
		// directories keep their sfIndexes vector sorted within a page:
		// sort the existing entries (in case a legacy page is unsorted),
		// then std::lower_bound + insert the new key. Without this,
		// goxrpl's directory page bytes diverge from rippled's after
		// multiple inserts into the same page, producing different SLE
		// serializations and consensus forks.
		if preserveOrder {
			// rippled's dirAdd checks for a duplicate key in the preserveOrder
			// (book) branch too, raising LogicError on a double insertion rather
			// than silently corrupting the book. Reference: ApplyView.cpp:71-74.
			if slices.Contains(node.Indexes, itemKey) {
				return nil, fmt.Errorf("%w: dirInsert: double insertion", ErrMalformedDirectory)
			}
			node.Indexes = append(node.Indexes, itemKey)
		} else {
			sortIndexes(node.Indexes)
			pos := sortedSearch(node.Indexes, itemKey)
			if pos < len(node.Indexes) && node.Indexes[pos] == itemKey {
				return nil, fmt.Errorf("%w: dirInsert: double insertion", ErrMalformedDirectory)
			}
			node.Indexes = append(node.Indexes, [32]byte{})
			copy(node.Indexes[pos+1:], node.Indexes[pos:])
			node.Indexes[pos] = itemKey
		}

		result.Modified = true
		result.Page = page
		result.DirKey = nodeKey
		result.PreviousState = &prevNode
		result.NewState = node

		// Serialize and update
		data, err := SerializeDirectoryNode(node, isBookDir)
		if err != nil {
			return nil, err
		}
		if err := view.Update(keylet.Keylet{Type: dirKey.Type, Key: nodeKey}, data); err != nil {
			return nil, err
		}
		return result, nil
	}

	// Current page is full - need to create a new page
	newPage := page + 1

	// Check for page overflow (uint64 wraps to 0).
	// Reference: rippled ApplyView.cpp dirAdd() lines 107-113
	if newPage == 0 {
		return nil, ErrDirFull
	}
	// Without fixDirectoryLimit, enforce old page limit.
	// When rules are nil (no amendment config), also enforce the old limit.
	if r := view.Rules(); (r == nil || !r.Enabled(amendment.FeatureFixDirectoryLimit)) && newPage >= DirNodeMaxPages {
		return nil, ErrDirFull
	}

	newPageKeylet := keylet.DirPage(dirKey.Key, newPage)

	// Save previous states
	prevNode := *node
	prevRoot := *root

	// Update current node's IndexNext to point to new page
	node.SetIndexNext(newPage)

	// Update root's IndexPrevious to point to new page
	root.SetIndexPrevious(newPage)

	// Create new page
	newPageNode := &DirectoryNode{
		RootIndex: dirKey.Key,
		Indexes:   [][32]byte{itemKey},
	}
	// Set IndexPrevious on new page (unless it's page 1, whose previous is the
	// root: rippled leaves that link absent to save space).
	if newPage != 1 {
		newPageNode.SetIndexPrevious(newPage - 1)
	}
	// Copy book directory fields if applicable
	if setupFunc != nil {
		setupFunc(newPageNode)
	}

	// Store results
	result.Page = newPage
	result.DirKey = newPageKeylet.Key
	result.NewPageCreated = true
	result.NewPageKey = newPageKeylet.Key
	result.NewPageState = newPageNode

	// Track root modification
	result.RootModified = true
	result.RootPrevState = &prevRoot
	result.RootNewState = root

	// Track previous page modification (if not root)
	if page != 0 {
		result.PrevPageModified = true
		result.PrevPageKey = nodeKey
		result.PrevPagePrevState = &prevNode
		result.PrevPageNewState = node
	} else {
		// Previous page was root, already tracked above
		result.PrevPageModified = false
	}

	// Serialize and store all changes

	// 1. Update current page (node) with new IndexNext
	nodeData, err := SerializeDirectoryNode(node, isBookDir)
	if err != nil {
		return nil, err
	}
	if err := view.Update(keylet.Keylet{Type: dirKey.Type, Key: nodeKey}, nodeData); err != nil {
		return nil, err
	}

	// 2. Update root with new IndexPrevious (only if root != node)
	if page != 0 {
		rootData, err := SerializeDirectoryNode(root, isBookDir)
		if err != nil {
			return nil, err
		}
		if err := view.Update(dirKey, rootData); err != nil {
			return nil, err
		}
	}

	// 3. Insert new page
	newPageData, err := SerializeDirectoryNode(newPageNode, isBookDir)
	if err != nil {
		return nil, err
	}
	if err := view.Insert(newPageKeylet, newPageData); err != nil {
		return nil, err
	}

	return result, nil
}

// GetIssuerBytes converts an issuer address to 20-byte account ID
func GetIssuerBytes(issuer string) [20]byte {
	if issuer == "" {
		return [20]byte{} // All zeros for XRP
	}
	accountID, _ := DecodeAccountID(issuer)
	return accountID
}

// DirRemoveResult contains the result of a directory remove operation
type DirRemoveResult struct {
	Success       bool                    // True if the item was found and removed
	PageModified  bool                    // True if the page was modified but not deleted
	PageDeleted   bool                    // True if the page was deleted (became empty)
	RootDeleted   bool                    // True if the entire directory was deleted
	ModifiedNodes []DirRemoveModifiedNode // Nodes that were modified
	DeletedNodes  []DirRemoveDeletedNode  // Nodes that were deleted
}

// DirRemoveModifiedNode tracks a modified directory node
type DirRemoveModifiedNode struct {
	Key       [32]byte
	PrevState *DirectoryNode
	NewState  *DirectoryNode
}

// DirRemoveDeletedNode tracks a deleted directory node
type DirRemoveDeletedNode struct {
	Key        [32]byte
	FinalState *DirectoryNode
}

// EmptyDirDelete removes an empty directory, including the legacy two-page
// form whose final page is also empty. It returns false when the root is not
// the requested directory or entries remain.
func EmptyDirDelete(view LedgerView, directory keylet.Keylet) (bool, error) {
	if directory.Type != ledgerfields.TypeDirectoryNode {
		return false, nil
	}
	rootData, err := view.Read(directory)
	if err != nil {
		return false, err
	}
	if rootData == nil {
		return false, nil
	}

	rootType, err := DecodeType(rootData)
	if err != nil {
		return false, fmt.Errorf("%w: decode root type: %w", ErrMalformedDirectory, err)
	}
	if rootType != ledgerfields.TypeDirectoryNode {
		return false, nil
	}
	root, err := ParseDirectoryNode(rootData)
	if err != nil {
		return false, fmt.Errorf("%w: parse root: %w", ErrMalformedDirectory, err)
	}
	if root.RootIndex != directory.Key {
		return false, nil
	}
	if len(root.Indexes) != 0 {
		return false, nil
	}

	const rootPage uint64 = 0
	prevPage := root.IndexPrevious
	nextPage := root.IndexNext
	if nextPage == rootPage && prevPage != rootPage {
		return false, fmt.Errorf("%w: forward link broken", ErrMalformedDirectory)
	}
	if prevPage == rootPage && nextPage != rootPage {
		return false, fmt.Errorf("%w: reverse link broken", ErrMalformedDirectory)
	}

	if nextPage == prevPage && nextPage != rootPage {
		lastKey := keylet.DirPage(directory.Key, nextPage)
		lastData, err := view.Read(lastKey)
		if err != nil {
			return false, err
		}
		if lastData == nil {
			return false, fmt.Errorf("%w: forward link broken", ErrMalformedDirectory)
		}
		last, err := ParseDirectoryNode(lastData)
		if err != nil {
			return false, fmt.Errorf("%w: parse last page: %w", ErrMalformedDirectory, err)
		}
		if len(last.Indexes) != 0 {
			return false, nil
		}

		root.SetIndexNext(rootPage)
		root.SetIndexPrevious(rootPage)
		data, err := SerializeDirectoryNode(root, false)
		if err != nil {
			return false, err
		}
		if err := view.Update(directory, data); err != nil {
			return false, err
		}
		if err := view.Erase(lastKey); err != nil {
			return false, err
		}
		nextPage = rootPage
		prevPage = rootPage
	}

	if nextPage == rootPage && prevPage == rootPage {
		if err := view.Erase(directory); err != nil {
			return false, err
		}
	}
	return true, nil
}

// dirRemove removes an item from a directory.
// Follows rippled's dirRemove algorithm for proper page cleanup.
// Parameters:
//   - directory: keylet for the directory (root)
//   - page: the page number where the item is located (from OwnerNode/BookNode field)
//   - key: the item key to remove
//   - keepRoot: if true, don't delete the root even if empty
func DirRemove(view LedgerView, directory keylet.Keylet, page uint64, itemKey [32]byte, keepRoot bool) (*DirRemoveResult, error) {
	result := &DirRemoveResult{
		ModifiedNodes: make([]DirRemoveModifiedNode, 0),
		DeletedNodes:  make([]DirRemoveDeletedNode, 0),
	}

	const rootPage uint64 = 0

	// Get the page where the item should be. Distinguish a real storage error
	// (propagate it) from a genuinely absent page (nil data → not found,
	// Success=false). *ledger.Ledger.Read returns (nil, nil) for a missing key,
	// so the nil-data check is required; without it ParseDirectoryNode(nil) would
	// surface a misleading codec error.
	pageKeylet := keylet.DirPage(directory.Key, page)
	pageData, err := view.Read(pageKeylet)
	if err != nil {
		return nil, err
	}
	if pageData == nil {
		return result, nil // Page not found, Success=false
	}
	node, err := ParseDirectoryNode(pageData)
	if err != nil {
		return nil, err
	}

	// Find and remove the item from Indexes
	found := false
	newIndexes := make([][32]byte, 0, len(node.Indexes))
	for _, idx := range node.Indexes {
		if idx == itemKey {
			found = true
		} else {
			newIndexes = append(newIndexes, idx)
		}
	}

	if !found {
		return result, nil // Item not found
	}

	result.Success = true
	prevNode := *node
	node.Indexes = newIndexes

	// If page still has entries, just update it
	if len(node.Indexes) > 0 {
		result.PageModified = true
		result.ModifiedNodes = append(result.ModifiedNodes, DirRemoveModifiedNode{
			Key:       pageKeylet.Key,
			PrevState: &prevNode,
			NewState:  node,
		})

		// Serialize and update
		isBookDir := node.TakerPaysCurrency != [20]byte{} || node.TakerGetsCurrency != [20]byte{}
		data, err := SerializeDirectoryNode(node, isBookDir)
		if err != nil {
			return nil, err
		}
		if err := view.Update(pageKeylet, data); err != nil {
			return nil, err
		}
		return result, nil
	}

	// Page is now empty - need to handle page deletion
	prevPage := node.IndexPrevious
	nextPage := node.IndexNext

	// Handle root page specially
	if page == rootPage {
		// Check for consistency
		if nextPage == page && prevPage != page {
			return nil, fmt.Errorf("directory chain: fwd link broken")
		}
		if prevPage == page && nextPage != page {
			return nil, fmt.Errorf("directory chain: rev link broken")
		}

		// Handle legacy empty trailing pages
		if nextPage == prevPage && nextPage != page {
			lastPageKeylet := keylet.DirPage(directory.Key, nextPage)
			lastPageData, err := view.Read(lastPageKeylet)
			if err != nil {
				return nil, fmt.Errorf("directory chain: fwd link broken")
			}
			lastPage, err := ParseDirectoryNode(lastPageData)
			if err != nil {
				return nil, err
			}

			if len(lastPage.Indexes) == 0 {
				// Update root's linked list
				node.SetIndexNext(rootPage)
				node.SetIndexPrevious(rootPage)

				// Track root modification
				result.ModifiedNodes = append(result.ModifiedNodes, DirRemoveModifiedNode{
					Key:       pageKeylet.Key,
					PrevState: &prevNode,
					NewState:  node,
				})

				// Track last page deletion
				result.DeletedNodes = append(result.DeletedNodes, DirRemoveDeletedNode{
					Key:        lastPageKeylet.Key,
					FinalState: lastPage,
				})

				// Serialize root update
				isBookDir := node.TakerPaysCurrency != [20]byte{} || node.TakerGetsCurrency != [20]byte{}
				data, err := SerializeDirectoryNode(node, isBookDir)
				if err != nil {
					return nil, err
				}
				if err := view.Update(pageKeylet, data); err != nil {
					return nil, err
				}

				// Erase last page
				if err := view.Erase(lastPageKeylet); err != nil {
					return nil, err
				}

				nextPage = rootPage
				prevPage = rootPage
			}
		}

		if keepRoot {
			// Just mark as modified if we changed it
			if prevNode.IndexNext != node.IndexNext || prevNode.IndexPrevious != node.IndexPrevious {
				// Already tracked above
			} else {
				// Track modification for removing the item
				result.PageModified = true
				result.ModifiedNodes = append(result.ModifiedNodes, DirRemoveModifiedNode{
					Key:       pageKeylet.Key,
					PrevState: &prevNode,
					NewState:  node,
				})

				isBookDir := node.TakerPaysCurrency != [20]byte{} || node.TakerGetsCurrency != [20]byte{}
				data, err := SerializeDirectoryNode(node, isBookDir)
				if err != nil {
					return nil, err
				}
				if err := view.Update(pageKeylet, data); err != nil {
					return nil, err
				}
			}
			return result, nil
		}

		// If no other pages, erase the root
		if nextPage == rootPage && prevPage == rootPage {
			result.PageDeleted = true
			result.RootDeleted = true
			result.DeletedNodes = append(result.DeletedNodes, DirRemoveDeletedNode{
				Key:        pageKeylet.Key,
				FinalState: &prevNode, // Use state before item removal
			})

			if err := view.Erase(pageKeylet); err != nil {
				return nil, err
			}
		} else {
			// Root not empty but we removed an item - just update
			result.PageModified = true
			result.ModifiedNodes = append(result.ModifiedNodes, DirRemoveModifiedNode{
				Key:       pageKeylet.Key,
				PrevState: &prevNode,
				NewState:  node,
			})

			isBookDir := node.TakerPaysCurrency != [20]byte{} || node.TakerGetsCurrency != [20]byte{}
			data, err := SerializeDirectoryNode(node, isBookDir)
			if err != nil {
				return nil, err
			}
			if err := view.Update(pageKeylet, data); err != nil {
				return nil, err
			}
		}

		return result, nil
	}

	// Non-root page - need to unlink from chain and delete

	// Consistency checks
	if nextPage == page {
		return nil, fmt.Errorf("directory chain: fwd link broken")
	}
	if prevPage == page {
		return nil, fmt.Errorf("directory chain: rev link broken")
	}

	// Get prev and next pages
	prevPageKeylet := keylet.DirPage(directory.Key, prevPage)
	prevPageData, err := view.Read(prevPageKeylet)
	if err != nil {
		return nil, fmt.Errorf("directory chain: fwd link broken")
	}
	prev, err := ParseDirectoryNode(prevPageData)
	if err != nil {
		return nil, err
	}
	prevPrev := *prev

	// When prevPage == nextPage the two neighbours are the same page (the
	// removed page is the only non-root page, so both links point at the
	// root). rippled's dirRemove peeks a single shared SLE here
	// (ApplyView.cpp dirRemove), so its IndexNext and IndexPrevious updates
	// both land on one object. Alias next to prev to match: reading the page
	// twice into separate structs and then skipping the duplicate write (as
	// the per-key guards below do) would drop the IndexPrevious update and
	// leave the root back-link pointing at the just-erased page.
	nextPageKeylet := keylet.DirPage(directory.Key, nextPage)
	var next *DirectoryNode
	var nextPrev DirectoryNode
	if nextPageKeylet.Key == prevPageKeylet.Key {
		next = prev
		nextPrev = prevPrev
	} else {
		nextPageData, err := view.Read(nextPageKeylet)
		if err != nil {
			return nil, fmt.Errorf("directory chain: rev link broken")
		}
		next, err = ParseDirectoryNode(nextPageData)
		if err != nil {
			return nil, err
		}
		nextPrev = *next
	}

	// Unlink: prev.IndexNext = nextPage
	prev.SetIndexNext(nextPage)
	// Unlink: next.IndexPrevious = prevPage
	next.SetIndexPrevious(prevPage)

	// Track prev modification
	result.ModifiedNodes = append(result.ModifiedNodes, DirRemoveModifiedNode{
		Key:       prevPageKeylet.Key,
		PrevState: &prevPrev,
		NewState:  prev,
	})

	// Track next modification (only if different from prev)
	if nextPageKeylet.Key != prevPageKeylet.Key {
		result.ModifiedNodes = append(result.ModifiedNodes, DirRemoveModifiedNode{
			Key:       nextPageKeylet.Key,
			PrevState: &nextPrev,
			NewState:  next,
		})
	}

	// Serialize prev update
	prevIsBookDir := prev.TakerPaysCurrency != [20]byte{} || prev.TakerGetsCurrency != [20]byte{}
	prevData, err := SerializeDirectoryNode(prev, prevIsBookDir)
	if err != nil {
		return nil, err
	}
	if err := view.Update(prevPageKeylet, prevData); err != nil {
		return nil, err
	}

	// Serialize next update (only if different from prev)
	if nextPageKeylet.Key != prevPageKeylet.Key {
		nextIsBookDir := next.TakerPaysCurrency != [20]byte{} || next.TakerGetsCurrency != [20]byte{}
		nextData, err := SerializeDirectoryNode(next, nextIsBookDir)
		if err != nil {
			return nil, err
		}
		if err := view.Update(nextPageKeylet, nextData); err != nil {
			return nil, err
		}
	}

	// Delete the now-empty page
	result.PageDeleted = true
	result.DeletedNodes = append(result.DeletedNodes, DirRemoveDeletedNode{
		Key:        pageKeylet.Key,
		FinalState: &prevNode,
	})
	if err := view.Erase(pageKeylet); err != nil {
		return nil, err
	}

	// Check if next page is now the last page and empty - clean it up
	if nextPage != rootPage && next.IndexNext == rootPage && len(next.Indexes) == 0 {
		// Delete next as well
		result.DeletedNodes = append(result.DeletedNodes, DirRemoveDeletedNode{
			Key:        nextPageKeylet.Key,
			FinalState: &nextPrev,
		})
		if err := view.Erase(nextPageKeylet); err != nil {
			return nil, err
		}

		// Update prev to point to root
		prev.SetIndexNext(rootPage)
		// Re-serialize prev
		prevData, err := SerializeDirectoryNode(prev, prevIsBookDir)
		if err != nil {
			return nil, err
		}
		if err := view.Update(prevPageKeylet, prevData); err != nil {
			return nil, err
		}

		// Update root's IndexPrevious
		rootKeylet := keylet.DirPage(directory.Key, rootPage)
		rootData, err := view.Read(rootKeylet)
		if err != nil {
			return nil, err
		}
		root, err := ParseDirectoryNode(rootData)
		if err != nil {
			return nil, err
		}
		rootPrev := *root
		root.SetIndexPrevious(prevPage)

		result.ModifiedNodes = append(result.ModifiedNodes, DirRemoveModifiedNode{
			Key:       rootKeylet.Key,
			PrevState: &rootPrev,
			NewState:  root,
		})

		rootIsBookDir := root.TakerPaysCurrency != [20]byte{} || root.TakerGetsCurrency != [20]byte{}
		rootData, err = SerializeDirectoryNode(root, rootIsBookDir)
		if err != nil {
			return nil, err
		}
		if err := view.Update(rootKeylet, rootData); err != nil {
			return nil, err
		}

		nextPage = rootPage
	}

	// If not keeping root, check if prev is root and now empty
	if !keepRoot && nextPage == rootPage && prevPage == rootPage {
		if len(prev.Indexes) == 0 {
			// Delete root as well
			result.RootDeleted = true
			result.DeletedNodes = append(result.DeletedNodes, DirRemoveDeletedNode{
				Key:        prevPageKeylet.Key,
				FinalState: &prevPrev,
			})
			if err := view.Erase(prevPageKeylet); err != nil {
				return nil, err
			}
		}
	}

	return result, nil
}

// DirForEach iterates all entries in a directory (across all pages), calling fn
// for each item key. If fn returns a non-nil error, iteration stops and the error
// is returned. Returns nil if the directory does not exist.
// Reference: rippled cdirFirst/cdirNext pattern.
func DirForEach(view ReadOnlyLedgerView, dirKey keylet.Keylet, fn func(itemKey [32]byte) error) error {
	// Read root page. A real storage error must propagate; only a genuinely
	// absent root means "directory doesn't exist — nothing to iterate".
	rootData, err := view.Read(dirKey)
	if err != nil {
		return err
	}
	return DirForEachFrom(view, dirKey, rootData, fn)
}

// DirForEachFrom walks a directory whose root page was already read.
func DirForEachFrom(view ReadOnlyLedgerView, dirKey keylet.Keylet, rootData []byte, fn func(itemKey [32]byte) error) error {
	if rootData == nil {
		return nil
	}

	root, err := ParseDirectoryNode(rootData)
	if err != nil {
		return fmt.Errorf("failed to parse directory root: %w", err)
	}

	// Iterate root page entries
	for _, idx := range root.Indexes {
		if err := fn(idx); err != nil {
			return err
		}
	}

	// Follow IndexNext chain through subsequent pages
	nextPage := root.IndexNext
	for nextPage != 0 {
		pageKeylet := keylet.DirPage(dirKey.Key, nextPage)
		pageData, err := view.Read(pageKeylet)
		if err != nil {
			return err
		}
		if pageData == nil {
			break
		}

		page, err := ParseDirectoryNode(pageData)
		if err != nil {
			return fmt.Errorf("failed to parse directory page %d: %w", nextPage, err)
		}

		for _, idx := range page.Indexes {
			if err := fn(idx); err != nil {
				return err
			}
		}

		nextPage = page.IndexNext
	}

	return nil
}

// sortIndexes sorts a slice of directory index keys in ascending byte order.
// Mirrors rippled's std::sort over STVector256 used inside dirAdd's
// preserveOrder=false path. The dirNodeMaxEntries=32 cap keeps the
// sort cost negligible.
func sortIndexes(indexes [][32]byte) {
	sort.Slice(indexes, func(i, j int) bool {
		return bytes.Compare(indexes[i][:], indexes[j][:]) < 0
	})
}

// sortedSearch returns the first position i in indexes where indexes[i] >= key.
// Mirrors std::lower_bound over a sorted vector.
func sortedSearch(indexes [][32]byte, key [32]byte) int {
	return sort.Search(len(indexes), func(i int) bool {
		return bytes.Compare(indexes[i][:], key[:]) >= 0
	})
}
