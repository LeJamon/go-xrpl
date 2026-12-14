package entry

import (
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/ledger/entry/schema"
)

var metaSections = []MetaSection{MetaNewFields, MetaFinalFields, MetaDeletedFinalFields, MetaPreviousFields}

// requireMetaRules checks every section AppendMetaFields writes for the
// (orig, cur) pair, decoded by the codec, against rippled's metadata rules
// applied to the codec's decoding of the entries with each field's SField
// metadata flags.
func requireMetaRules(t testing.TB, orig, cur Entry) {
	t.Helper()
	origFields, curFields := decodedEntry(orig), decodedEntry(cur)
	if origFields == nil || curFields == nil {
		return
	}
	for _, section := range metaSections {
		for _, e := range []Entry{orig, cur} {
			fields := curFields
			if e == orig {
				fields = origFields
			}
			want := map[string]any{}
			for name, v := range fields {
				meta := fieldMeta(t, name)
				switch {
				case section == MetaPreviousFields:
					if e != orig {
						continue
					}
					if curV, ok := curFields[name]; meta&definitions.MetaChangeOrig != 0 && (!ok || !reflect.DeepEqual(v, curV)) {
						want[name] = v
					}
				case section == MetaNewFields:
					if MetaSection(meta)&section != 0 && !decodedIsDefault(t, name, v) {
						want[name] = v
					}
				case MetaSection(meta)&section != 0:
					want[name] = v
				}
			}
			if section == MetaPreviousFields && e != orig {
				continue
			}
			if got := metaFields(t, e, section, cur); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s section %#x:\n got  %v\n want %v", e.Type(), section, got, want)
			}
		}
	}
	adds := false
	for name := range curFields {
		if _, ok := origFields[name]; !ok && fieldMeta(t, name)&definitions.MetaChangeOrig != 0 {
			adds = true
		}
	}
	if got := AddsChangeOrigField(orig, cur); got != adds {
		t.Fatalf("%s: AddsChangeOrigField = %v, want %v", orig.Type(), got, adds)
	}
}

// metaFields returns the codec's decoding of the fields AppendMetaFields
// writes for section, inside a node of e's type.
func metaFields(t testing.TB, e Entry, section MetaSection, cur Entry) map[string]any {
	t.Helper()
	data, err := e.AppendMetaFields([]byte{0xE5, 0x11, byte(e.Type() >> 8), byte(e.Type()), 0xE7}, section, cur)
	if err != nil {
		t.Fatalf("%s section %#x: %v", e.Type(), section, err)
	}
	decoded, err := binarycodec.DecodeLedgerFields(append(data, 0xE1, 0xE1))
	if err != nil {
		t.Fatalf("%s section %#x: decode %X: %v", e.Type(), section, data, err)
	}
	return decoded["ModifiedNode"].(map[string]any)["FinalFields"].(map[string]any)
}

// decodedEntry returns the codec's canonical decoding of e's present fields,
// or nil when they do not round-trip.
func decodedEntry(e Entry) map[string]any {
	data, err := binarycodec.EncodeDecodedFields(e.(interface{ ToMap() map[string]any }).ToMap())
	if err != nil {
		return nil
	}
	fields, err := binarycodec.DecodeLedgerFields(data)
	if err != nil {
		return nil
	}
	return fields
}

func fieldMeta(t testing.TB, name string) definitions.MetaFlags {
	t.Helper()
	field, err := definitions.Get().FieldInstanceByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return field.Meta
}

// decodedIsDefault reports whether a decoded field value is its type's
// default, rippled's STBase::isDefault.
func decodedIsDefault(t testing.TB, name string, v any) bool {
	t.Helper()
	field, err := definitions.Get().FieldInstanceByName(name)
	if err != nil {
		t.Fatal(err)
	}
	switch field.Type {
	case "Amount":
		return amountIsDefault(v)
	case "Issue":
		return issueIsDefault(v)
	case "Number":
		return numberIsDefault(v)
	case "XChainBridge":
		return xchainBridgeIsDefault(v)
	case "UInt8", "UInt16", "UInt32", "Int32":
		return reflect.ValueOf(v).IsZero()
	case "UInt64", "Hash128", "Hash160", "Hash192", "Hash256":
		s, _ := v.(string)
		return isZeroHexString(s)
	case "Blob", "AccountID":
		return v == ""
	case "Vector256", "STArray", "STObject":
		return reflect.ValueOf(v).Len() == 0
	}
	t.Fatalf("no default rule for %s field %s", field.Type, name)
	return false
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

func TestMetaFieldsRules(t *testing.T) {
	total := 0
	for _, spec := range schema.Specs {
		t.Run(spec.Name, func(t *testing.T) {
			variants := metaVariants(t, spec)
			for _, e := range variants {
				requireMetaRules(t, variants[0], e)
				requireMetaRules(t, e, variants[0])
			}
			rng := rand.New(rand.NewPCG(uint64(len(spec.Name)), 2193))
			for range 500 {
				requireMetaRules(t, variants[rng.IntN(len(variants))], variants[rng.IntN(len(variants))])
			}
			total += len(variants)
		})
	}
	t.Logf("%d decoded variants", total)
}

func FuzzMetaFieldsRules(f *testing.F) {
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
		requireMetaRules(t, orig, cur)
	})
}
