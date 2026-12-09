package applystate

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/keylet"
)

func previewWithImages(t *testing.T, table *ApplyStateTable, images decodedImages) (*tx.Metadata, *ApplyStateTable) {
	t.Helper()
	staged := table.clone()
	staged.images = images
	staged.applyThreading()
	meta, err := staged.applyOrdered(nil, sortedLedgerKeys(staged.items), sortedLedgerKeys(staged.threadOnlyOwners))
	if err != nil {
		t.Fatal(err)
	}
	return meta, staged
}

// The memoised pass must produce exactly what decoding every image afresh
// produces: the same metadata, threaded images and thread-only owners.
func TestDecodedImagesMatchFreshDecodes(t *testing.T) {
	alice, bob, carol := [20]byte{1}, [20]byte{2}, [20]byte{3}
	addr := state.EncodeAccountIDSafe
	base := newMockBaseView()
	must := mustBytes(t)
	put := func(key [32]byte, data []byte) []byte {
		base.data[key] = data
		return data
	}
	account := func(id [20]byte, balance uint64) (*state.AccountRoot, [32]byte) {
		root := &state.AccountRoot{Account: addr(id), Balance: balance, Sequence: 5, OwnerCount: 1, PreviousTxnLgrSeq: 9}
		root.PreviousTxnID[0] = id[0]
		return root, keylet.Account(id).Key
	}
	aliceRoot, aliceKey := account(alice, 1_000_000_000)
	put(aliceKey, must(state.SerializeAccountRoot(aliceRoot)))
	bobRoot, bobKey := account(bob, 2_000_000_000)
	bobData := put(bobKey, must(state.SerializeAccountRoot(bobRoot)))
	carolRoot, carolKey := account(carol, 3_000_000_000)
	put(carolKey, must(state.SerializeAccountRoot(carolRoot)))

	offer := func(owner [20]byte, seq uint32, prev byte) (*state.LedgerOffer, [32]byte) {
		o := &state.LedgerOffer{
			Account:           addr(owner),
			Sequence:          seq,
			TakerPays:         state.NewXRPAmountFromInt(1_000_000),
			TakerGets:         state.NewXRPAmountFromInt(2_000_000),
			PreviousTxnLgrSeq: 8,
		}
		o.BookDirectory[0] = 0xB0
		o.PreviousTxnID[0] = prev
		return o, keylet.Offer(owner, seq).Key
	}
	consumed, consumedKey := offer(carol, 3, 0x33)
	put(consumedKey, must(state.SerializeLedgerOffer(consumed)))

	table := NewApplyStateTable(base, [32]byte{0xAA}, 100, amendment.AllSupportedRules())
	aliceRoot.Balance -= 10
	aliceRoot.Sequence++
	aliceRoot.OwnerCount++
	mustNoErr(t, table.Update(keylet.Account(alice), must(state.SerializeAccountRoot(aliceRoot))))
	if _, err := table.Read(keylet.Account(bob)); err != nil {
		t.Fatal(err)
	}
	mustNoErr(t, table.Update(keylet.Account(bob), bobData))
	created, createdKey := offer(alice, 5, 0)
	mustNoErr(t, table.Insert(keylet.Keylet{Key: createdKey}, must(state.SerializeLedgerOffer(created))))
	balance := state.NewIssuedAmountFromValue(0, state.MinExponent, "USD", state.AccountOneAddress)
	line := &state.RippleState{
		Balance:   balance,
		LowLimit:  state.NewIssuedAmountFromValue(1, 0, "USD", addr(alice)),
		HighLimit: state.NewIssuedAmountFromValue(0, state.MinExponent, "USD", addr(bob)),
	}
	mustNoErr(t, table.Insert(keylet.Line(alice, bob, "USD"), must(state.SerializeRippleState(line))))
	mustNoErr(t, table.Erase(keylet.Keylet{Key: consumedKey}))

	fresh, freshStaged := previewWithImages(t, table, nil)
	memo, memoStaged := previewWithImages(t, table, decodedImages{})
	if !reflect.DeepEqual(fresh, memo) {
		t.Fatalf("metadata differs:\nfresh %+v\nmemo  %+v", fresh, memo)
	}
	if len(fresh.AffectedNodes) < 5 {
		t.Fatalf("expected the created, modified and deleted nodes, got %+v", fresh.AffectedNodes)
	}
	for key, want := range freshStaged.items {
		if got := memoStaged.items[key]; !bytes.Equal(got.Current, want.Current) || got.threadPrevTxnID != want.threadPrevTxnID {
			t.Fatalf("staged item %x differs", key)
		}
	}
	if !reflect.DeepEqual(freshStaged.threadOnlyOwners, memoStaged.threadOnlyOwners) || len(freshStaged.threadOnlyOwners) == 0 {
		t.Fatalf("thread-only owners differ or are missing:\nfresh %+v\nmemo  %+v", freshStaged.threadOnlyOwners, memoStaged.threadOnlyOwners)
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustBytes(t *testing.T) func([]byte, error) []byte {
	return func(data []byte, err error) []byte {
		t.Helper()
		mustNoErr(t, err)
		return data
	}
}
