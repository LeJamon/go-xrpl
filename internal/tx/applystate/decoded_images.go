package applystate

import "github.com/LeJamon/go-xrpl/ledger/entry"

type imageKey struct {
	first *byte
	size  int
}

// decodedImages memoises the decoded model of each entry image seen during
// one threading and metadata pass over a staged table. The pass replaces
// images rather than mutating them, so an image's address identifies its
// contents. Memoised models are shared and must not be modified. A nil
// decodedImages decodes every request afresh.
type decodedImages map[imageKey]entry.Entry

func (m decodedImages) lookup(data []byte, entryType entry.Type) entry.Entry {
	if len(data) == 0 {
		return nil
	}
	if model := m[imageKey{&data[0], len(data)}]; model != nil && model.Type() == entryType {
		return model
	}
	return nil
}

// remember records model as the decoded form of data.
func (m decodedImages) remember(data []byte, model entry.Entry) {
	if m != nil && len(data) != 0 {
		m[imageKey{&data[0], len(data)}] = model
	}
}

// decode returns data decoded as entryType, decoding it at most once.
func (m decodedImages) decode(data []byte, entryType entry.Type) (entry.Entry, error) {
	if model := m.lookup(data, entryType); model != nil {
		return model, nil
	}
	model, err := metadataEntry(entryType)
	if err != nil {
		return nil, err
	}
	if err := model.Decode(data); err != nil {
		return nil, err
	}
	m.remember(data, model)
	return model, nil
}
