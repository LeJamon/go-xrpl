package entry

import binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"

// equalAmount compares two Amount values. XRP amounts decode to strings,
// IOU amounts to map[string]any{value, currency, issuer}, MPT amounts to
// map[string]any{value, mpt_issuance_id}. Returns true iff equivalent.
func equalAmount(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	switch av := a.(type) {
	case binarytypes.RawXRPAmount:
		bv, ok := b.(binarytypes.RawXRPAmount)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, va := range av {
			vb, ok := bv[k]
			if !ok {
				return false
			}
			switch raw := va.(type) {
			case string:
				sb, ok := vb.(string)
				if !ok || raw != sb {
					return false
				}
			case binarytypes.RawMPTValue:
				sb, ok := vb.(binarytypes.RawMPTValue)
				if !ok || raw != sb {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return false
}

func equalStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
