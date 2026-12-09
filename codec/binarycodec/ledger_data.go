package binarycodec

import (
	"encoding/binary"
	"encoding/hex"
	"strconv"

	"github.com/LeJamon/go-xrpl/codec/binarycodec/definitions"
	"github.com/LeJamon/go-xrpl/codec/binarycodec/serdes"
	"github.com/LeJamon/go-xrpl/protocol"
)

// LedgerData represents the data of a ledger.
type LedgerData struct {
	LedgerIndex         uint32
	TotalCoins          string
	ParentHash          string
	TransactionHash     string
	AccountHash         string
	ParentCloseTime     uint32
	CloseTime           uint32
	CloseTimeResolution uint8
	CloseFlags          uint8
}

// DecodeLedgerData decodes a hex string in the canonical binary format into a LedgerData object.
// The hex string should represent a ledger data object.
func DecodeLedgerData(data string) (LedgerData, error) {
	decoded, err := hex.DecodeString(data)
	if err != nil {
		return LedgerData{}, err
	}

	parser := serdes.NewBinaryParser(decoded, definitions.Get())
	var ledgerData LedgerData

	ledgerIndex, err := parser.ReadBytes(4)
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.LedgerIndex = binary.BigEndian.Uint32(ledgerIndex)

	totalCoins, err := parser.ReadBytes(8)
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.TotalCoins = strconv.FormatUint(binary.BigEndian.Uint64(totalCoins), 10)

	parentHash, err := parser.ReadBytes(32)
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.ParentHash = protocol.UpperHex(parentHash)

	transactionHash, err := parser.ReadBytes(32)
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.TransactionHash = protocol.UpperHex(transactionHash)

	accountHash, err := parser.ReadBytes(32)
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.AccountHash = protocol.UpperHex(accountHash)

	parentCloseTime, err := parser.ReadBytes(4)
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.ParentCloseTime = binary.BigEndian.Uint32(parentCloseTime)

	closeTime, err := parser.ReadBytes(4)
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.CloseTime = binary.BigEndian.Uint32(closeTime)

	closeTimeResolution, err := parser.ReadByte()
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.CloseTimeResolution = closeTimeResolution

	closeFlags, err := parser.ReadByte()
	if err != nil {
		return LedgerData{}, err
	}

	ledgerData.CloseFlags = closeFlags

	return ledgerData, nil
}
