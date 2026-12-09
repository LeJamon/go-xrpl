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

// decodedImage holds an image's generated model and the parsed forms built
// from it, so each image is decoded once whichever forms the checkers need.
type decodedImage struct {
	model    decodeResult[decodedLendingEntry]
	account  decodeResult[*state.AccountRoot]
	line     decodeResult[*state.RippleState]
	token    decodeResult[*state.MPTokenData]
	issuance decodeResult[*state.MPTokenIssuanceData]
	dir      decodeResult[*state.DirectoryNode]
	offer    decodeResult[*state.LedgerOffer]
}

type decodeResult[T any] struct {
	value T
	err   error
	done  bool
}

func (r *decodeResult[T]) get(data []byte, decode func([]byte) (T, error)) (T, error) {
	if !r.done {
		r.value, r.err = decode(data)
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

// parsed returns the parsed form of data kept in slot. On e's own images it is
// built from the shared model; when the model does not decode as M, parse
// decodes the image itself so the error is the one parse reports.
func parsed[M entry.Entry, T any](e InvariantEntry, data []byte, slot func(*decodedImage) *decodeResult[T], fromModel func(M) (T, error), parse func([]byte) (T, error)) (T, error) {
	img := e.image(data)
	if img == nil {
		return parse(data)
	}
	return slot(img).get(data, func(data []byte) (T, error) {
		if m, err := img.model.get(data, decodeEntry); err == nil {
			if model, ok := m.model.(M); ok {
				return fromModel(model)
			}
		}
		return parse(data)
	})
}

func (e InvariantEntry) accountRoot(data []byte) (*state.AccountRoot, error) {
	return parsed(e, data, func(img *decodedImage) *decodeResult[*state.AccountRoot] { return &img.account },
		state.AccountRootFromEntry, state.ParseAccountRoot)
}

func (e InvariantEntry) rippleState(data []byte) (*state.RippleState, error) {
	return parsed(e, data, func(img *decodedImage) *decodeResult[*state.RippleState] { return &img.line },
		state.RippleStateFromEntry, state.ParseRippleState)
}

func (e InvariantEntry) mpToken(data []byte) (*state.MPTokenData, error) {
	return parsed(e, data, func(img *decodedImage) *decodeResult[*state.MPTokenData] { return &img.token },
		state.MPTokenFromEntry, state.ParseMPToken)
}

func (e InvariantEntry) mpTokenIssuance(data []byte) (*state.MPTokenIssuanceData, error) {
	return parsed(e, data, func(img *decodedImage) *decodeResult[*state.MPTokenIssuanceData] { return &img.issuance },
		state.MPTokenIssuanceFromEntry, state.ParseMPTokenIssuance)
}

func (e InvariantEntry) directoryNode(data []byte) (*state.DirectoryNode, error) {
	return parsed(e, data, func(img *decodedImage) *decodeResult[*state.DirectoryNode] { return &img.dir },
		state.DirectoryNodeFromEntry, state.ParseDirectoryNode)
}

func (e InvariantEntry) ledgerOffer(data []byte) (*state.LedgerOffer, error) {
	return parsed(e, data, func(img *decodedImage) *decodeResult[*state.LedgerOffer] { return &img.offer },
		state.LedgerOfferFromEntry, state.ParseLedgerOffer)
}

func (e InvariantEntry) model(data []byte) (decodedLendingEntry, error) {
	if img := e.image(data); img != nil {
		return img.model.get(data, decodeEntry)
	}
	return decodeEntry(data)
}
