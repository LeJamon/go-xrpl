package entry

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"slices"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
)

// MetaSection is a field section of an affected node in transaction
// metadata. Its value is the set of SField metadata flags that admit a field
// to the section.
type MetaSection uint8

// Affected-node field sections.
const (
	MetaNewFields          = MetaSection(definitions.MetaCreate | definitions.MetaAlways)
	MetaFinalFields        = MetaSection(definitions.MetaAlways | definitions.MetaChangeNew)
	MetaDeletedFinalFields = MetaSection(definitions.MetaAlways | definitions.MetaDeleteFinal)
	MetaPreviousFields     = MetaSection(definitions.MetaChangeOrig)
)

// AddsChangeOrigField reports whether cur holds a PreviousFields-eligible
// field that orig, an image of the same entry, lacks.
func AddsChangeOrigField(orig, cur Entry) bool {
	return orig.Type() == cur.Type() && cur.changeOrigPresent()&^orig.changeOrigPresent() != 0
}

func appendUInt64Decimal(dst []byte, field, s string) ([]byte, error) {
	n, err := parseUInt64Decimal(field, s)
	if err != nil {
		return nil, err
	}
	return binary.BigEndian.AppendUint64(dst, n), nil
}

func equalDeep(a, b any) bool {
	return reflect.DeepEqual(a, b)
}

func equalNFTokens(a, b []NFTokenValue) bool {
	return slices.EqualFunc(a, b, func(a, b NFTokenValue) bool {
		return a.present == b.present && a.NFTokenID == b.NFTokenID &&
			(!a.HasURI() || bytes.Equal(a.URI, b.URI))
	})
}
