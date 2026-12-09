package inboundtest

import (
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
)

func AccountSetBytes(t testing.TB, sequence uint32) []byte {
	t.Helper()
	wire, err := binarycodec.EncodeBytes(map[string]any{
		"TransactionType": "AccountSet",
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Sequence":        sequence,
		"Fee":             "10",
		"SigningPubKey":   "",
	})
	if err != nil {
		t.Fatal(err)
	}
	return wire
}
