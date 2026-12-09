package invariants

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func TestPermissionedDEXCleanup340ConsumedOffer(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, deleted := range []bool{false, true} {
			t.Run(fmt.Sprintf("cleanup=%t/deleted=%t", enabled, deleted), func(t *testing.T) {
				blob := makeHybridOfferBlob(t, true, true)
				offer, err := state.ParseLedgerOffer(blob)
				require.NoError(t, err)
				offer.TakerPays = state.NewXRPAmountFromInt(0)
				offer.TakerGets = state.NewIssuedAmountFromFloat64(0, "USD", offer.Account)
				final, err := state.SerializeLedgerOffer(offer)
				require.NoError(t, err)
				change := InvariantEntry{EntryType: entry.TypeOffer, Before: blob, After: final}
				if deleted {
					change.IsDelete = true
					change.After = nil
					change.DeleteFinal = final
				}
				domain := [32]byte{9}
				transaction := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}, domain: &domain}
				rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
				if enabled {
					rules.Enable(amendment.FeatureFixCleanup3_4_0)
				} else {
					rules.Disable(amendment.FeatureFixCleanup3_4_0)
				}
				violation := checkValidPermissionedDEX(transaction, TesSUCCESS, []InvariantEntry{change}, existsView{exists: true}, rules.Build())
				if enabled && deleted {
					require.Nil(t, violation)
				} else {
					require.NotNil(t, violation)
				}
			})
		}
	}
}

func offerBlobWithDomain(t *testing.T, domain [32]byte) []byte {
	t.Helper()
	offer, err := state.ParseLedgerOffer(makeHybridOfferBlob(t, true, true))
	require.NoError(t, err)
	offer.DomainID = domain
	data, err := state.SerializeLedgerOffer(offer)
	require.NoError(t, err)
	return data
}

func TestPermissionedDEXUsesFinalImageByAmendment(t *testing.T) {
	beforeDomain := domainHash(0x01)
	finalDomain := domainHash(0x02)
	before := offerBlobWithDomain(t, beforeDomain)
	final := offerBlobWithDomain(t, finalDomain)
	tx := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}, domain: &beforeDomain}
	view := existsView{exists: true}

	for _, tc := range []struct {
		name       string
		cleanup340 bool
		entry      InvariantEntry
		wantError  bool
	}{
		{
			name:      "pre cleanup deleted uses DeleteFinal",
			entry:     InvariantEntry{EntryType: entry.TypeOffer, Before: before, DeleteFinal: final, IsDelete: true},
			wantError: true,
		},
		{
			name:       "post cleanup deleted ignores DeleteFinal domain",
			cleanup340: true,
			entry:      InvariantEntry{EntryType: entry.TypeOffer, Before: before, DeleteFinal: final, IsDelete: true},
		},
		{
			name:  "missing DeleteFinal is ignored",
			entry: InvariantEntry{EntryType: entry.TypeOffer, Before: final, IsDelete: true},
		},
		{
			name:      "modified entry uses After",
			entry:     InvariantEntry{EntryType: entry.TypeOffer, Before: before, After: final},
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
			if !tc.cleanup340 {
				rules.Disable(amendment.FeatureFixCleanup3_4_0)
			}
			violation := checkValidPermissionedDEX(tx, TesSUCCESS, []InvariantEntry{tc.entry}, view, rules.Build())
			if (violation != nil) != tc.wantError {
				t.Fatalf("violation = %v, want error %t", violation, tc.wantError)
			}
		})
	}
}

func TestPermissionedDEXPresentZeroDomainID(t *testing.T) {
	var zero [32]byte
	var book [32]byte
	book[0] = 0x22
	books := []([32]byte){book}
	blob := makeRawHybridOfferBlob(t, &zero, &books)
	tx := domainTx{stubTx: stubTx{txType: protocol.TxTypeOfferCreate}, domain: &zero}

	for _, cleanup340 := range []bool{false, true} {
		rules := amendment.NewRulesBuilder().FromPreset(amendment.PresetAllSupported)
		if !cleanup340 {
			rules.Disable(amendment.FeatureFixCleanup3_4_0)
		}
		violation := checkValidPermissionedDEX(tx, TesSUCCESS, []InvariantEntry{{EntryType: entry.TypeOffer, After: blob}}, existsView{exists: true}, rules.Build())
		if violation != nil {
			t.Fatalf("cleanup340=%t: present zero DomainID was treated as absent: %v", cleanup340, violation)
		}
	}
}
