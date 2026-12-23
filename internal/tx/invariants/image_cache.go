package invariants

import (
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

// imageCache memoises the decoded forms of one entry's images (Before, After,
// DeleteFinal) for a single CheckInvariants call, so the checkers inspecting an
// image share one decode. The images are not modified while invariants run, and
// checkers only read what they decode: a value obtained here must never be
// mutated, because every other checker sees the same value.
type imageCache [3]decodedImage

type decodedImage struct {
	model    cachedModel
	parsed   any
	parseErr error
}

type cachedModel struct {
	value decodedLendingEntry
	err   error
	done  bool
}

func (r *cachedModel) get(data []byte) (decodedLendingEntry, error) {
	if !r.done {
		r.value, r.err = decodeEntry(data)
		r.done = true
	}
	return r.value, r.err
}

// withImageCaches returns a copy of entries in which each entry carries its own
// empty image cache.
func withImageCaches(entries []InvariantEntry) []InvariantEntry {
	cached := make([]InvariantEntry, len(entries))
	caches := make([]imageCache, len(entries))
	for i, e := range entries {
		e.images = &caches[i]
		cached[i] = e
	}
	return cached
}

// image returns the cache slot of data when data is one of e's own images,
// identified by its backing array and length, and nil otherwise.
func (e InvariantEntry) image(data []byte) *decodedImage {
	if e.images == nil || len(data) == 0 {
		return nil
	}
	for i, img := range [...][]byte{e.Before, e.After, e.DeleteFinal} {
		if len(img) == len(data) && &img[0] == &data[0] {
			return &e.images[i]
		}
	}
	return nil
}

// A failed parse stores a typed nil, so only requests for the same type
// reuse its error. Other types must see their own parser's result.
func parsed[M entry.Entry, T any](e InvariantEntry, data []byte, fromModel func(M) (T, error), parse func([]byte) (T, error)) (T, error) {
	img := e.image(data)
	if img == nil {
		return parse(data)
	}
	if value, ok := img.parsed.(T); ok {
		return value, img.parseErr
	}
	var value T
	var parseErr error
	m, err := img.model.get(data)
	if model, ok := m.model.(M); err == nil && ok {
		value, parseErr = fromModel(model)
	} else {
		value, parseErr = parse(data)
	}
	img.parsed, img.parseErr = value, parseErr
	return value, parseErr
}

func (e InvariantEntry) accountRoot(data []byte) (*state.AccountRoot, error) {
	return parsed(e, data, state.AccountRootFromEntry, state.ParseAccountRoot)
}

func (e InvariantEntry) rippleState(data []byte) (*state.RippleState, error) {
	return parsed(e, data, state.RippleStateFromEntry, state.ParseRippleState)
}

func (e InvariantEntry) mpToken(data []byte) (*state.MPTokenData, error) {
	return parsed(e, data, state.MPTokenFromEntry, state.ParseMPToken)
}

func (e InvariantEntry) mpTokenIssuance(data []byte) (*state.MPTokenIssuanceData, error) {
	return parsed(e, data, state.MPTokenIssuanceFromEntry, state.ParseMPTokenIssuance)
}

func (e InvariantEntry) directoryNode(data []byte) (*state.DirectoryNode, error) {
	return parsed(e, data, state.DirectoryNodeFromEntry, state.ParseDirectoryNode)
}

func (e InvariantEntry) ledgerOffer(data []byte) (*state.LedgerOffer, error) {
	return parsed(e, data, state.LedgerOfferFromEntry, state.ParseLedgerOffer)
}

func (e InvariantEntry) model(data []byte) (decodedLendingEntry, error) {
	if img := e.image(data); img != nil {
		return img.model.get(data)
	}
	return decodeEntry(data)
}
