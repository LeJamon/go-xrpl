//go:generate go run ./cmd/txtypegen

package tx

import "github.com/LeJamon/go-xrpl/protocol"

// Type represents a transaction type code. It aliases protocol.TxType so the
// transaction type table lives in a single leaf package shared with the
// invariants checker.
type Type = protocol.TxType

// TypeFromName returns the transaction type for a given name.
func TypeFromName(name string) (Type, bool) {
	return protocol.TxTypeFromName(name)
}
