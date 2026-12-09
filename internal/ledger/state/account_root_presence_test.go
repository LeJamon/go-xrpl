package state

import (
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
)

func TestAccountRootPresencePreservesZeroPseudoFieldsAndEmptyRegularKey(t *testing.T) {
	zero := zeroHash256
	for _, field := range []string{"AMMID", "VaultID", "LoanBrokerID"} {
		t.Run(field, func(t *testing.T) {
			fields := map[string]any{
				"LedgerEntryType":   "AccountRoot",
				"Account":           walkerTestAccount,
				"Balance":           "0",
				"Sequence":          uint32(0),
				"OwnerCount":        uint32(0),
				"Flags":             uint32(0),
				"PreviousTxnID":     zero,
				"PreviousTxnLgrSeq": uint32(0),
				field:               zero,
			}
			raw, err := binarycodec.EncodeBytes(fields)
			if err != nil {
				t.Fatalf("encode AccountRoot: %v", err)
			}
			account, err := ParseAccountRoot(raw)
			if err != nil {
				t.Fatalf("parse AccountRoot: %v", err)
			}
			if account.PseudoAccountFieldCount() != 1 {
				t.Fatalf("pseudo field count = %d, want 1", account.PseudoAccountFieldCount())
			}
		})
	}

	raw, err := binarycodec.EncodeBytes(map[string]any{
		"LedgerEntryType":   "AccountRoot",
		"Account":           walkerTestAccount,
		"Balance":           "0",
		"Sequence":          uint32(0),
		"OwnerCount":        uint32(0),
		"Flags":             uint32(0),
		"RegularKey":        "",
		"PreviousTxnID":     zero,
		"PreviousTxnLgrSeq": uint32(0),
	})
	if err != nil {
		t.Fatalf("encode AccountRoot with empty RegularKey: %v", err)
	}
	account, err := ParseAccountRoot(raw)
	if err != nil {
		t.Fatalf("parse AccountRoot with empty RegularKey: %v", err)
	}
	if !account.HasRegularKey() {
		t.Fatal("present empty RegularKey was treated as absent")
	}
}

func TestAccountRootPresenceRetainsMutableClearing(t *testing.T) {
	account := &AccountRoot{Account: walkerTestAccount, AMMID: [32]byte{1}}
	raw, err := SerializeAccountRoot(account)
	if err != nil {
		t.Fatalf("serialize AccountRoot: %v", err)
	}
	parsed, err := ParseAccountRoot(raw)
	if err != nil {
		t.Fatalf("parse AccountRoot: %v", err)
	}
	parsed.AMMID = [32]byte{}
	if parsed.HasAMMID() {
		t.Fatal("cleared AMMID remained present")
	}
	raw, err = SerializeAccountRoot(parsed)
	if err != nil {
		t.Fatalf("serialize cleared AccountRoot: %v", err)
	}
	parsed, err = ParseAccountRoot(raw)
	if err != nil {
		t.Fatalf("parse cleared AccountRoot: %v", err)
	}
	if parsed.HasAMMID() {
		t.Fatal("cleared AMMID was serialized")
	}
}
