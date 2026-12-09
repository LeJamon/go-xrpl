package adapter

import "github.com/LeJamon/go-xrpl/protocol"

func formatLedgerHash(hash [32]byte) string {
	return protocol.Hash256Hex(hash)
}

func formatHash(data []byte) string {
	return protocol.UpperHex(data)
}
