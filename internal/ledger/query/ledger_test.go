package query

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
)

func TestDecodeAccountID(t *testing.T) {
	if _, err := decodeAccountID(""); err == nil {
		t.Errorf("empty address must error")
	}
	if _, err := decodeAccountID("not-valid"); err == nil {
		t.Errorf("invalid address must error")
	}
	addr, want := addressFromBytes(t, 0x33)
	got, err := decodeAccountID(addr)
	if err != nil || got != want {
		t.Fatalf("decodeAccountID(%s) = %x err=%v, want %x", addr, got, err, want)
	}
}

func TestGetLedgerEntry(t *testing.T) {
	l := newTestLedger(t)
	addr, idBytes := addressFromBytes(t, 0x10)
	insertAccountRoot(t, l, addr, 500_000_000, 0)

	accKey := keylet.Account(idBytes)
	res, err := LedgerEntry(context.Background(), l, false, accKey.Key)
	if err != nil {
		t.Fatalf("GetLedgerEntry: %v", err)
	}
	if len(res.Node) == 0 {
		t.Errorf("Node data must be populated")
	}
	if res.Index != protocol.Hash256Hex(accKey.Key) {
		t.Errorf("index = %s, want %s", res.Index, protocol.Hash256Hex(accKey.Key))
	}

	t.Run("not found", func(t *testing.T) {
		var missing [32]byte
		missing[0] = 0xFE
		_, err := LedgerEntry(context.Background(), l, false, missing)
		if !errors.Is(err, svcerr.ErrLedgerEntryNotFound) {
			t.Fatalf("want ErrLedgerEntryNotFound, got %v", err)
		}
	})
}

func TestGetLedgerData_HeaderAndPagination(t *testing.T) {
	l := newTestLedger(t)
	for i := byte(0x10); i <= 0x14; i++ {
		addr, _ := addressFromBytes(t, i)
		insertAccountRoot(t, l, addr, 1_000_000_000, 0)
	}

	first, err := LedgerData(context.Background(), l, false, 1, "")
	if err != nil {
		t.Fatalf("GetLedgerData: %v", err)
	}
	if first.LedgerHeader == nil {
		t.Errorf("first page (no marker) must include the ledger header")
	}
	if len(first.State) != 1 {
		t.Fatalf("limit=1 must return 1 entry, got %d", len(first.State))
	}
	if first.Marker == "" {
		t.Fatalf("more entries remain → marker must be set")
	}

	second, err := LedgerData(context.Background(), l, false, 1, first.Marker)
	if err != nil {
		t.Fatalf("GetLedgerData page2: %v", err)
	}
	if second.LedgerHeader != nil {
		t.Errorf("marker page must omit the ledger header")
	}
	if len(second.State) == 0 {
		t.Errorf("second page must return entries")
	}
	if second.State[0].Index == first.State[0].Index {
		t.Errorf("pagination returned the marker entry again")
	}
}

// TestGetLedgerData_PageFullMarkerIsFirstUnemittedMinusOne pins the JSON
// ledger_data resume marker to rippled's value (`--k` in doLedgerData): the
// first un-emitted key minus one, NOT the last emitted key. Resume is
// strictly-greater than the marker, so both land on the same next page, but
// the wire bytes must match rippled for cross-client diffing.
func TestGetLedgerData_PageFullMarkerIsFirstUnemittedMinusOne(t *testing.T) {
	l := newTestLedger(t)
	for i := byte(0x10); i <= 0x16; i++ {
		addr, _ := addressFromBytes(t, i)
		insertAccountRoot(t, l, addr, 1_000_000_000, 0)
	}

	// Establish the iteration order with a single full page.
	all, err := LedgerData(context.Background(), l, false, 256, "")
	if err != nil {
		t.Fatalf("GetLedgerData (all): %v", err)
	}
	if len(all.State) < 3 {
		t.Fatalf("need >=3 state entries, got %d", len(all.State))
	}

	page, err := LedgerData(context.Background(), l, false, 2, "")
	if err != nil {
		t.Fatalf("GetLedgerData (page): %v", err)
	}
	if len(page.State) != 2 {
		t.Fatalf("limit=2 must return 2 entries, got %d", len(page.State))
	}
	if page.Marker == "" {
		t.Fatalf("more entries remain → marker must be set")
	}

	firstUnemitted := parseHashHex(t, all.State[2].Index)
	want := protocol.Hash256Hex(ledger.DecrementKey(firstUnemitted))
	if page.Marker != want {
		t.Errorf("marker = %s, want first-un-emitted-minus-one %s", page.Marker, want)
	}
	if page.Marker == page.State[len(page.State)-1].Index {
		t.Errorf("marker must not equal the last emitted key %s (rippled off-by-one)", page.State[len(page.State)-1].Index)
	}
}

func parseHashHex(t *testing.T, s string) [32]byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 32 {
		t.Fatalf("bad hash hex %q: %v", s, err)
	}
	var k [32]byte
	copy(k[:], raw)
	return k
}

// TestGetLedgerData_FollowMarkerCoversEveryEntryExactlyOnce mirrors rippled's
// testMarkerFollow (LedgerData_test.cpp): paging with a small limit and
// following the resume marker to exhaustion must visit every state entry
// exactly once, in ascending key order, with no gaps or repeats across page
// boundaries — the invariant the first-un-emitted-minus-one marker preserves.
func TestGetLedgerData_FollowMarkerCoversEveryEntryExactlyOnce(t *testing.T) {
	l := newTestLedger(t)
	for i := byte(0x10); i <= 0x1a; i++ {
		addr, _ := addressFromBytes(t, i)
		insertAccountRoot(t, l, addr, 1_000_000_000, 0)
	}

	all, err := LedgerData(context.Background(), l, false, 256, "")
	if err != nil {
		t.Fatalf("GetLedgerData (all): %v", err)
	}
	want := make([]string, len(all.State))
	for i, it := range all.State {
		want[i] = it.Index
	}
	if len(want) < 4 {
		t.Fatalf("need >=4 state entries to exercise multi-page follow, got %d", len(want))
	}

	const pageSize = 2
	var got []string
	marker := ""
	for pages := 0; ; pages++ {
		page, err := LedgerData(context.Background(), l, false, pageSize, marker)
		if err != nil {
			t.Fatalf("GetLedgerData (page %d): %v", pages, err)
		}
		if len(page.State) > pageSize {
			t.Fatalf("page %d returned %d entries, exceeds limit %d", pages, len(page.State), pageSize)
		}
		for _, it := range page.State {
			got = append(got, it.Index)
		}
		if page.Marker == "" {
			break
		}
		marker = page.Marker
		if pages > len(want)+2 {
			t.Fatalf("marker follow did not terminate after %d pages", pages)
		}
	}

	if len(got) != len(want) {
		t.Fatalf("followed %d entries, want %d (gaps or repeats across pages)", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d: followed %s, want %s (order/coverage diverged)", i, got[i], want[i])
		}
	}
}

// TestGetLedgerData_MalformedMarkerRejected pins rippled's doLedgerData
// behaviour: a present but unparseable marker is rejected (the handler maps
// svcerr.ErrInvalidMarker to "Invalid field 'marker', not valid."), not
// silently treated as a fresh first-page query.
func TestGetLedgerData_MalformedMarkerRejected(t *testing.T) {
	l := newTestLedger(t)
	addr, _ := addressFromBytes(t, 0x10)
	insertAccountRoot(t, l, addr, 1_000_000_000, 0)

	for _, bad := range []string{"xyz", "ABCD", strings.Repeat("0", 63), strings.Repeat("0", 65), strings.Repeat("G", 64)} {
		if _, err := LedgerData(context.Background(), l, false, 256, bad); !errors.Is(err, svcerr.ErrInvalidMarker) {
			t.Errorf("marker %q: got err %v, want ErrInvalidMarker", bad, err)
		}
	}
}
