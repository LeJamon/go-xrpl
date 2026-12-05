package shamap

import "testing"

func TestItemSizeBoundary(t *testing.T) {
	data := make([]byte, MaxItemBytes+1)
	key := [32]byte{1}
	if item := NewItem(key, data[:MaxItemBytes]); item == nil || item.DataSize() != MaxItemBytes {
		t.Fatal("maximum size item rejected")
	}
	if NewItem(key, data) != nil {
		t.Fatal("accepted oversized item")
	}
	tree := New(TypeState)
	if err := tree.Put(key, data); err != errItemTooLarge {
		t.Fatalf("Put = %v", err)
	}
}
