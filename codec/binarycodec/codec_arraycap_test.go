package binarycodec

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/types"
)

// TestEncode_JSONArraySizeCap verifies rippled's per-array-field cap of 512
// elements (maxSTParsedJSONArraySize) is enforced when encoding JSON to binary,
// across the three JSON-array field kinds. Reference: rippled commit 377b155ddc.
func TestEncode_JSONArraySizeCap(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	hashes := func(n int) []any {
		h := make([]any, n)
		for i := range h {
			h[i] = strings.Repeat("A", 64)
		}
		return h
	}

	t.Run("Vector256 over cap rejected with exact message", func(t *testing.T) {
		_, err := Encode(map[string]any{"Amendments": hashes(513)})
		msg, ok := arrayTooLarge(err)
		if !ok {
			t.Fatalf("expected JSONArrayTooLargeError, got %v", err)
		}
		want := "Field 'Amendments' exceeds allowed JSON array size of 512 elements per field."
		if msg != want {
			t.Fatalf("message mismatch:\n got %q\nwant %q", msg, want)
		}
	})

	t.Run("Vector256 at cap accepted", func(t *testing.T) {
		if _, err := Encode(map[string]any{"Amendments": hashes(512)}); err != nil {
			t.Fatalf("512-element Amendments array must encode: %v", err)
		}
	})

	t.Run("STArray over cap rejected", func(t *testing.T) {
		memos := make([]any, 513)
		for i := range memos {
			memos[i] = map[string]any{"Memo": map[string]any{"MemoData": "AB"}}
		}
		_, err := Encode(map[string]any{"Memos": memos})
		msg, ok := arrayTooLarge(err)
		if !ok {
			t.Fatalf("expected JSONArrayTooLargeError, got %v", err)
		}
		if !strings.Contains(msg, "Field 'Memos'") {
			t.Fatalf("expected Memos in message, got %q", msg)
		}
	})

	t.Run("PathSet outer over cap rejected", func(t *testing.T) {
		paths := make([]any, 513)
		for i := range paths {
			paths[i] = []any{map[string]any{"currency": "USD", "issuer": issuer}}
		}
		_, err := Encode(map[string]any{"Paths": paths})
		if _, ok := arrayTooLarge(err); !ok {
			t.Fatalf("expected JSONArrayTooLargeError for outer Paths, got %v", err)
		}
	})

	t.Run("PathSet inner path over cap rejected with index", func(t *testing.T) {
		inner := make([]any, 513)
		for i := range inner {
			inner[i] = map[string]any{"account": issuer}
		}
		_, err := Encode(map[string]any{"Paths": []any{inner}})
		msg, ok := arrayTooLarge(err)
		if !ok {
			t.Fatalf("expected JSONArrayTooLargeError for inner path, got %v", err)
		}
		if !strings.Contains(msg, "Paths[0]") {
			t.Fatalf("expected inner path index in message, got %q", msg)
		}
	})
}

func arrayTooLarge(err error) (string, bool) {
	var e *types.JSONArrayTooLargeError
	if errors.As(err, &e) {
		return e.Error(), true
	}
	return "", false
}

// The 512-element cap applies to JSON input only. Fields decoded from binary
// (ledger transactions, metadata, state) may legitimately exceed it and must
// re-encode byte-for-byte.
func TestEncodeDecodedFields_BypassesJSONInputArrayCap(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	paths := make([]any, 5000)
	for i := range paths {
		paths[i] = []any{map[string]any{"currency": "USD", "issuer": issuer}}
	}
	inner := make([]any, 513)
	for i := range inner {
		inner[i] = map[string]any{"account": issuer}
	}
	hashes := make([]any, 513)
	for i := range hashes {
		hashes[i] = strings.Repeat("A", 64)
	}

	for name, value := range map[string]map[string]any{
		"Vector256":     {"Amendments": hashes},
		"outer PathSet": {"Paths": paths},
		"inner PathSet": {"Paths": []any{inner}},
	} {
		t.Run(name, func(t *testing.T) {
			wire, err := EncodeBytesTrusted(value)
			if err != nil {
				t.Fatalf("EncodeBytesTrusted: %v", err)
			}
			decoded, err := DecodeBytesAllowOverCap(wire)
			if err != nil {
				t.Fatalf("DecodeBytesAllowOverCap: %v", err)
			}
			got, err := EncodeDecodedFields(decoded)
			if err != nil {
				t.Fatalf("EncodeDecodedFields: %v", err)
			}
			if !bytes.Equal(got, wire) {
				t.Fatal("decoded fields did not re-encode to the original wire bytes")
			}
		})
	}
}

func TestEncodeBytesTrusted_BypassesJSONInputArrayCap(t *testing.T) {
	const issuer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	hashes := make([]any, 513)
	for i := range hashes {
		hashes[i] = strings.Repeat("A", 64)
	}
	memos := make([]any, 513)
	for i := range memos {
		memos[i] = map[string]any{"Memo": map[string]any{"MemoData": "AB"}}
	}
	path := make([]any, 513)
	for i := range path {
		path[i] = map[string]any{"account": issuer}
	}

	tests := []struct {
		name  string
		value map[string]any
	}{
		{name: "Vector256", value: map[string]any{"Amendments": hashes}},
		{name: "STArray", value: map[string]any{"Memos": memos}},
		{name: "nested Vector256", value: map[string]any{
			"ModifiedNode": map[string]any{
				"FinalFields": map[string]any{"Amendments": hashes},
			},
		}},
		{name: "inner PathSet", value: map[string]any{"Paths": []any{path}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := EncodeBytesTrusted(tc.value); err != nil {
				t.Fatalf("trusted encode rejected protocol object: %v", err)
			}
		})
	}
}
