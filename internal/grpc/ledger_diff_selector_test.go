package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rpcv1 "github.com/LeJamon/go-xrpl/internal/grpc/pb/org/xrpl/rpc/v1"
	"github.com/LeJamon/go-xrpl/internal/ledger"
)

func TestGRPC_GetLedgerDiff_SelectorErrors(t *testing.T) {
	immutable := newTestLedger(t, 4, nil, nil)
	open, err := ledger.NewOpen(immutable, immutable.CloseTime().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	lookup := &fakeLookup{
		bySeq:      map[uint32]*ledger.Ledger{4: immutable},
		validated:  immutable,
		closed:     immutable,
		openLedger: open,
	}
	normal := NewServer(lookup)
	stale := NewServer(&networkLookup{fakeLookup: lookup, validatedAge: 121 * time.Second})
	lagging := &fakeLookup{
		bySeq:     lookup.bySeq,
		closed:    immutable,
		validated: newTestLedger(t, 15, nil, nil),
	}
	exact := ledgerSequenceSpec(4)
	current := ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_CURRENT)
	closed := ledgerShortcutSpec(rpcv1.LedgerSpecifier_SHORTCUT_CLOSED)
	missing := ledgerSequenceSpec(999)

	check := func(t *testing.T, srv *Server, base, desired *rpcv1.LedgerSpecifier, message string) {
		t.Helper()
		for _, blobs := range []bool{false, true} {
			resp, err := srv.GetLedgerDiff(context.Background(), &rpcv1.GetLedgerDiffRequest{
				BaseLedger: base, DesiredLedger: desired, IncludeBlobs: blobs,
			})
			if resp != nil || status.Code(err) != codes.NotFound || status.Convert(err).Message() != message {
				t.Errorf("GetLedgerDiff(%v, %v, blobs=%t) = (%v, %v), want NotFound %q", base, desired, blobs, resp, err, message)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		server *Server
		spec   *rpcv1.LedgerSpecifier
	}{
		{"short hash", normal, ledgerHashSpec([]byte("short"))},
		{"long hash", normal, ledgerHashSpec(make([]byte, 33))},
		{"missing sequence", normal, missing},
		{"missing hash", normal, ledgerHashSpec(make([]byte, 32))},
		{"stale shortcut", stale, closed},
		{"lagging shortcut", NewServer(&networkLookup{fakeLookup: lagging}), closed},
		{"lagging standalone", NewServer(lagging), closed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, tc.server, tc.spec, exact, "base ledger not found")
			check(t, tc.server, exact, tc.spec, "desired ledger not found")
		})
	}
	check(t, normal, missing, ledgerSequenceSpec(998), "base ledger not found")
	check(t, normal, current, missing, "desired ledger not found")
	check(t, normal, current, exact, "base ledger not validated")
	check(t, normal, exact, current, "desired ledger not validated")
	check(t, normal, nil, nil, "base ledger not validated")
}

type diffHashLookup struct {
	*fakeLookup
	err   error
	calls int
}

func (l *diffHashLookup) GetLedgerByHashContext(context.Context, [32]byte) (*ledger.Ledger, error) {
	l.calls++
	return nil, l.err
}

func TestGRPC_GetLedgerDiff_SelectorOrder(t *testing.T) {
	lookup := &diffHashLookup{fakeLookup: &fakeLookup{
		bySeq: map[uint32]*ledger.Ledger{4: newTestLedger(t, 4, nil, nil)},
	}}
	srv := NewServer(lookup)
	exact, hash := ledgerSequenceSpec(4), ledgerHashSpec(make([]byte, 32))
	req := &rpcv1.GetLedgerDiffRequest{BaseLedger: ledgerSequenceSpec(700), DesiredLedger: hash}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := srv.GetLedgerDiff(ctx, req); status.Code(err) != codes.Canceled {
		t.Fatalf("canceled request: error %v, want Canceled", err)
	}
	if _, err := srv.GetLedgerDiff(context.Background(), req); status.Code(err) != codes.NotFound || lookup.calls != 0 {
		t.Fatalf("failed base lookup: error %v, desired lookups %d", err, lookup.calls)
	}
	for _, tc := range []struct {
		err  error
		code codes.Code
	}{
		{context.Canceled, codes.Canceled},
		{context.DeadlineExceeded, codes.DeadlineExceeded},
		{errors.New("storage unavailable"), codes.Internal},
	} {
		lookup.err = tc.err
		for _, req := range []*rpcv1.GetLedgerDiffRequest{
			{BaseLedger: hash, DesiredLedger: exact},
			{BaseLedger: exact, DesiredLedger: hash},
		} {
			if _, err := srv.GetLedgerDiff(context.Background(), req); status.Code(err) != tc.code {
				t.Errorf("GetLedgerDiff(%v) error = %v, want %s", req, err, tc.code)
			}
		}
	}
}

func TestGRPC_GetLedgerDiff_OnlyDiffTranslatesMalformedHash(t *testing.T) {
	srv := NewServer(&fakeLookup{})
	ctx := context.Background()
	spec := ledgerHashSpec([]byte("short"))
	_, ledgerErr := srv.GetLedger(ctx, &rpcv1.GetLedgerRequest{Ledger: spec})
	_, dataErr := srv.GetLedgerData(ctx, &rpcv1.GetLedgerDataRequest{Ledger: spec})
	_, entryErr := srv.GetLedgerEntry(ctx, &rpcv1.GetLedgerEntryRequest{Ledger: spec})
	for method, err := range map[string]error{"GetLedger": ledgerErr, "GetLedgerData": dataErr, "GetLedgerEntry": entryErr} {
		if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != "ledgerHashMalformed" {
			t.Errorf("%s error = %v, want InvalidArgument ledgerHashMalformed", method, err)
		}
	}
}
