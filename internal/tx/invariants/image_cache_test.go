package invariants

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

func TestImageCacheDecodesEachImageOnce(t *testing.T) {
	before := mustSerializeAccount(t, &state.AccountRoot{Account: addrHolderA, Balance: 10, Sequence: 1})
	after := mustSerializeAccount(t, &state.AccountRoot{Account: addrHolderA, Balance: 9, Sequence: 2})
	entries := []InvariantEntry{{EntryType: entry.TypeAccountRoot, Before: before, After: after}}

	e := withImageCaches(entries)[0]
	if entries[0].images != nil {
		t.Fatal("withImageCaches modified the caller's entries")
	}

	first, err := e.accountRoot(e.Before)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := e.accountRoot(e.Before)
	if again != first || first.Balance != 10 {
		t.Fatalf("Before image not shared: %p vs %p, balance %d", first, again, first.Balance)
	}
	if afterAcct, _ := e.accountRoot(e.After); afterAcct == first || afterAcct.Balance != 9 {
		t.Fatalf("After image resolved to the wrong slot: balance %d", afterAcct.Balance)
	}
	if foreign, _ := e.accountRoot(bytes.Clone(e.Before)); foreign == first {
		t.Fatal("a slice that is not one of the entry's images was served from the cache")
	}
	if uncached, _ := entries[0].accountRoot(before); uncached == nil || uncached.Balance != 10 {
		t.Fatal("an entry without a cache must decode directly")
	}
}

func TestImageCacheMemoisesDecodeErrors(t *testing.T) {
	bad := []byte{0x11, 0x00, 0x61, 0xFF}
	_, wantErr := state.ParseAccountRoot(bad)
	if wantErr == nil {
		t.Fatal("expected the malformed image to fail to decode")
	}
	e := withImageCaches([]InvariantEntry{{EntryType: entry.TypeAccountRoot, After: bad}})[0]
	for range 2 {
		if _, err := e.accountRoot(e.After); err == nil || err.Error() != wantErr.Error() {
			t.Fatalf("error = %v, want %v", err, wantErr)
		}
	}
}

func TestImageCacheDerivesParsedFormsFromOneModelDecode(t *testing.T) {
	issuer, holder := [20]byte{1}, [20]byte{2}
	balance, _ := state.NewIssuedAmountFromDecimalString("-5", "USD", state.AccountOneAddress)
	lowLimit, _ := state.NewIssuedAmountFromDecimalString("1000", "USD", addrHolderA)
	highLimit, _ := state.NewIssuedAmountFromDecimalString("0", "USD", addrIssuer)
	line, err := state.SerializeRippleState(&state.RippleState{Balance: balance, LowLimit: lowLimit, HighLimit: highLimit, LowSponsor: addrHolderB})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := state.SerializeDirectoryNode(&state.DirectoryNode{RootIndex: [32]byte{7}, Indexes: [][32]byte{{8}, {9}}, Owner: holder}, false)
	if err != nil {
		t.Fatal(err)
	}
	account := mustSerializeAccount(t, &state.AccountRoot{Account: addrHolderA, Balance: 10, Sequence: 1})
	token := mustSerializeMPT(t, &state.MPTokenData{Account: holder, MPTokenIssuanceID: keylet.MakeMPTID(1, issuer), MPTAmount: 5})
	issuance := mustSerializeMPTIssuance(t, &state.MPTokenIssuanceData{Issuer: issuer, Sequence: 1, OutstandingAmount: 5})
	cases := []struct {
		name  string
		typ   entry.Type
		image []byte
		got   func(InvariantEntry, []byte) (any, error)
		want  func([]byte) (any, error)
	}{
		{"AccountRoot", entry.TypeAccountRoot, account,
			func(e InvariantEntry, d []byte) (any, error) { return e.accountRoot(d) },
			func(d []byte) (any, error) { return state.ParseAccountRoot(d) }},
		{"RippleState", entry.TypeRippleState, line,
			func(e InvariantEntry, d []byte) (any, error) { return e.rippleState(d) },
			func(d []byte) (any, error) { return state.ParseRippleState(d) }},
		{"MPToken", entry.TypeMPToken, token,
			func(e InvariantEntry, d []byte) (any, error) { return e.mpToken(d) },
			func(d []byte) (any, error) { return state.ParseMPToken(d) }},
		{"MPTokenIssuance", entry.TypeMPTokenIssuance, issuance,
			func(e InvariantEntry, d []byte) (any, error) { return e.mpTokenIssuance(d) },
			func(d []byte) (any, error) { return state.ParseMPTokenIssuance(d) }},
		{"DirectoryNode", entry.TypeDirectoryNode, dir,
			func(e InvariantEntry, d []byte) (any, error) { return e.directoryNode(d) },
			func(d []byte) (any, error) { return state.ParseDirectoryNode(d) }},
		{"Offer", entry.TypeOffer, makeHybridOfferBlob(t, true, true),
			func(e InvariantEntry, d []byte) (any, error) { return e.ledgerOffer(d) },
			func(d []byte) (any, error) { return state.ParseLedgerOffer(d) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := withImageCaches([]InvariantEntry{{EntryType: tc.typ, After: tc.image}})[0]
			got, err := tc.got(e, e.After)
			if err != nil {
				t.Fatal(err)
			}
			want, err := tc.want(tc.image)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("derived form differs from a direct parse:\n got %+v\nwant %+v", got, want)
			}
			if model := e.images[1].model; !model.done || model.value.typ != tc.typ {
				t.Fatal("the parsed form was not built from the image's shared model decode")
			}
		})
	}

	t.Run("type mismatch reports the direct parse error", func(t *testing.T) {
		e := withImageCaches([]InvariantEntry{{EntryType: entry.TypeAccountRoot, After: account}})[0]
		_, wantErr := state.ParseRippleState(account)
		if wantErr == nil {
			t.Fatal("expected an AccountRoot image not to parse as a RippleState")
		}
		if _, err := e.rippleState(e.After); err == nil || err.Error() != wantErr.Error() {
			t.Fatalf("error = %v, want %v", err, wantErr)
		}
		if got, err := e.accountRoot(e.After); err != nil || got.Balance != 10 {
			t.Fatalf("AccountRoot form after a mismatched request: %+v, %v", got, err)
		}
	})
}
