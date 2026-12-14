package entry

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/ledger/entry/schema"
)

var metaSections = []MetaSection{MetaNewFields, MetaFinalFields, MetaDeletedFinalFields, MetaPreviousFields}

// requireMetaParity compares AppendMetaFields with the map emitters encoded
// by the codec, for every section of the (orig, cur) pair.
func requireMetaParity(t testing.TB, orig, cur Entry) {
	t.Helper()
	for _, section := range metaSections {
		for _, e := range []Entry{orig, cur} {
			fields := map[string]any{}
			switch section {
			case MetaNewFields:
				e.EmitNewFields(fields)
			case MetaFinalFields:
				e.EmitFinalFields(fields)
			case MetaDeletedFinalFields:
				e.EmitDeleteFinalFields(fields)
			case MetaPreviousFields:
				if e != orig {
					continue
				}
				cur.EmitPreviousFields(orig, fields)
			}
			want, wantErr := binarycodec.EncodeBytesTrusted(map[string]any{"FinalFields": fields})
			got, gotErr := e.AppendMetaFields([]byte{0xE7}, section, cur)
			got = append(got, 0xE1)
			if (gotErr == nil) != (wantErr == nil) || (gotErr == nil && !bytes.Equal(got, want)) {
				t.Fatalf("%s section %#x: direct %X (err %v), map %X (err %v)", e.Type(), section, got, gotErr, want, wantErr)
			}
		}
	}
	origFields, curFields := map[string]any{}, map[string]any{}
	orig.EmitChangeOrigFields(origFields)
	cur.EmitChangeOrigFields(curFields)
	adds := false
	for name := range curFields {
		if _, ok := origFields[name]; !ok {
			adds = true
		}
	}
	if got := AddsChangeOrigField(orig, cur); got != adds {
		t.Fatalf("%s: AddsChangeOrigField = %v, map emitters say %v", orig.Type(), got, adds)
	}
}

// metaVariants returns decoded images of one entry type: the fixture, every
// field set to each candidate value or cleared, and seeded random mixtures.
func metaVariants(t testing.TB, spec schema.Entry) []Entry {
	t.Helper()
	blob := fixtureBlob(t, spec.Name)
	fresh := func() Entry {
		e := NewByName(spec.Name)
		if err := e.Decode(blob); err != nil {
			t.Fatal(err)
		}
		return e
	}
	var variants []Entry
	keep := func(e Entry) {
		data, err := e.(encodeIface).Encode()
		if err != nil {
			return
		}
		decoded := NewByName(spec.Name)
		if DecodeLegacy(decoded, data) == nil {
			variants = append(variants, decoded)
		}
	}
	keep(fresh())
	fields := parityFields(t, spec, fresh())
	for _, f := range fields {
		for _, v := range f.values {
			e := fresh()
			setRawField(e, f.name, v)
			keep(e)
		}
		if f.clearable {
			e := fresh()
			clearField(e, f.name)
			keep(e)
		}
	}
	rng := rand.New(rand.NewPCG(uint64(len(spec.Name)), 2192))
	for range 100 {
		e := fresh()
		for _, f := range fields {
			switch r := rng.IntN(4); {
			case r == 0 && f.clearable:
				clearField(e, f.name)
			case r == 1 && len(f.values) > 0:
				setRawField(e, f.name, f.values[rng.IntN(len(f.values))])
			}
		}
		keep(e)
	}
	for _, data := range sparseLegacyBlobs(t, spec) {
		e := NewByName(spec.Name)
		if DecodeLegacy(e, data) == nil {
			variants = append(variants, e)
		}
	}
	return variants
}

func TestMetaFieldsParity(t *testing.T) {
	total := 0
	for _, spec := range schema.Specs {
		t.Run(spec.Name, func(t *testing.T) {
			variants := metaVariants(t, spec)
			for _, e := range variants {
				requireMetaParity(t, variants[0], e)
				requireMetaParity(t, e, variants[0])
			}
			rng := rand.New(rand.NewPCG(uint64(len(spec.Name)), 2193))
			for range 500 {
				requireMetaParity(t, variants[rng.IntN(len(variants))], variants[rng.IntN(len(variants))])
			}
			total += len(variants)
		})
	}
	t.Logf("%d decoded variants", total)
}

func FuzzMetaFieldsParity(f *testing.F) {
	for i, spec := range schema.Specs {
		blob := fixtureBlob(f, spec.Name)
		f.Add(uint8(i), blob, blob)
		for _, sparse := range sparseLegacyBlobs(f, spec) {
			f.Add(uint8(i), blob, sparse)
		}
	}
	f.Fuzz(func(t *testing.T, typeIndex uint8, origData, curData []byte) {
		if len(origData)+len(curData) > 1<<16 {
			t.Skip()
		}
		name := schema.Specs[int(typeIndex)%len(schema.Specs)].Name
		orig, cur := NewByName(name), NewByName(name)
		if DecodeLegacy(orig, origData) != nil || DecodeLegacy(cur, curData) != nil {
			t.Skip()
		}
		requireMetaParity(t, orig, cur)
	})
}
