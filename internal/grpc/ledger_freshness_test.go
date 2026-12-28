package grpc

import (
	"bytes"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rpcv1 "github.com/LeJamon/go-xrpl/internal/grpc/pb/org/xrpl/rpc/v1"
	"github.com/LeJamon/go-xrpl/internal/ledger"
)

func TestGRPC_V1LedgerFreshness(t *testing.T) {
	key := [32]byte{0x42}
	value := []byte("ledger object")
	state := map[[32]byte][]byte{key: value}
	retained := newTestLedger(t, 80, state, nil)
	near := newTestLedger(t, 81, state, nil)
	validated := newTestLedger(t, 91, state, nil)
	open, err := ledger.NewOpen(validated, validated.CloseTime().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	hash := retained.Hash()
	for _, tc := range []struct {
		name          string
		age           time.Duration
		standalone    bool
		closed        *ledger.Ledger
		stale, lagged bool
	}{
		{name: "120 seconds", age: 120 * time.Second, closed: validated},
		{name: "121 seconds", age: 121 * time.Second, closed: validated, stale: true},
		{name: "standalone 121 seconds", age: 121 * time.Second, standalone: true, closed: validated},
		{name: "10 ledgers behind", closed: near},
		{name: "11 ledgers behind", closed: retained, lagged: true},
		{name: "standalone 10 ledgers behind", standalone: true, closed: near},
		{name: "standalone 11 ledgers behind", standalone: true, closed: retained, lagged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(&networkLookup{
				fakeLookup: &fakeLookup{
					bySeq: map[uint32]*ledger.Ledger{
						retained.Sequence():  retained,
						validated.Sequence(): validated,
						open.Sequence():      open,
					},
					validated:  validated,
					closed:     tc.closed,
					openLedger: open,
				},
				standalone:   tc.standalone,
				validatedAge: tc.age,
			})
			for _, selector := range []struct {
				name   string
				spec   *rpcv1.LedgerSpecifier
				reject bool
			}{
				{"default", nil, tc.stale},
				{"current", ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_CURRENT), tc.stale},
				{"closed", ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_CLOSED), tc.stale || tc.lagged},
				{"validated", ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_VALIDATED), tc.stale},
				{"newer sequence", ledgerSequenceSpec(open.Sequence()), tc.stale},
				{"validated sequence", ledgerSequenceSpec(validated.Sequence()), false},
				{"retained sequence", ledgerSequenceSpec(retained.Sequence()), false},
				{"retained hash", ledgerHashSpec(hash[:]), false},
			} {
				t.Run(selector.name, func(t *testing.T) {
					spec := selector.spec
					header, headerErr := srv.GetLedger(t.Context(), &rpcv1.GetLedgerRequest{Ledger: spec})
					entry, entryErr := srv.GetLedgerEntry(t.Context(), &rpcv1.GetLedgerEntryRequest{Ledger: spec, Key: key[:]})
					page, pageErr := srv.GetLedgerData(t.Context(), &rpcv1.GetLedgerDataRequest{Ledger: spec})
					if selector.reject {
						checkLedgerFreshnessError(t, "GetLedger", header == nil, headerErr)
						checkLedgerFreshnessError(t, "GetLedgerEntry", entry == nil, entryErr)
						checkLedgerFreshnessError(t, "GetLedgerData", page == nil, pageErr)
						return
					}
					if headerErr != nil || len(header.GetLedgerHeader()) == 0 {
						t.Errorf("GetLedger() = (%v, %v), want header", header, headerErr)
					}
					if entryErr != nil || !bytes.Equal(entry.GetLedgerObject().GetData(), value) {
						t.Errorf("GetLedgerEntry() = (%v, %v), want object", entry, entryErr)
					}
					objects := page.GetLedgerObjects().GetObjects()
					if pageErr != nil || len(objects) != 1 || !bytes.Equal(objects[0].GetData(), value) {
						t.Errorf("GetLedgerData() = (%v, %v), want one object", page, pageErr)
					}
				})
			}
		})
	}
}

func checkLedgerFreshnessError(t *testing.T, method string, noPayload bool, err error) {
	t.Helper()
	if !noPayload || status.Code(err) != codes.NotFound || status.Convert(err).Message() != "InsufficientNetworkMode" {
		t.Errorf("%s() no payload = %t, error = %v, want no payload and NotFound InsufficientNetworkMode", method, noPayload, err)
	}
}
