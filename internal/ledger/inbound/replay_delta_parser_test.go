package inbound

import (
	"bytes"
	"context"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/ledger/header"
	"github.com/LeJamon/go-xrpl/internal/ledger/inbound/inboundtest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/LeJamon/go-xrpl/shamap"
	"github.com/stretchr/testify/require"
)

func parserTestReorderedAccountSet(t *testing.T, canonical []byte, sequence uint32) []byte {
	t.Helper()
	typeBytes, err := binarycodec.EncodeBytes(map[string]any{"TransactionType": "AccountSet"})
	require.NoError(t, err)
	sequenceBytes, err := binarycodec.EncodeBytes(map[string]any{"Sequence": sequence})
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(canonical, typeBytes))
	canonical = canonical[len(typeBytes):]
	require.True(t, bytes.HasPrefix(canonical, sequenceBytes))
	canonical = canonical[len(sequenceBytes):]
	return append(append(append([]byte(nil), sequenceBytes...), typeBytes...), canonical...)
}

func parserTestLeaf(t *testing.T, txBytes []byte, txIndex uint32, withTerminator bool) []byte {
	return parserTestLeafWithMetadata(t, txBytes, map[string]any{
		"TransactionResult": "tesSUCCESS",
		"TransactionIndex":  txIndex,
	}, withTerminator)
}

func parserTestLeafWithMetadata(t *testing.T, txBytes []byte, metadata map[string]any, withTerminator bool) []byte {
	t.Helper()
	metaBytes, err := binarycodec.EncodeBytesTrusted(metadata)
	require.NoError(t, err)
	if withTerminator {
		metaBytes = append(metaBytes, 0xE1)
	}
	txVL, err := tx.EncodeWithVL(txBytes)
	require.NoError(t, err)
	metaVL, err := tx.EncodeWithVL(metaBytes)
	require.NoError(t, err)
	return append(txVL, metaVL...)
}

func parserTestResponse(t *testing.T, leaves [][]byte) *message.ReplayDeltaResponse {
	t.Helper()
	txMap := shamap.New(shamap.TypeTransaction)
	for _, leaf := range leaves {
		txBytes, _, err := splitTxWithMetaBlob(leaf)
		require.NoError(t, err)
		parsed, err := tx.ParseFromBinary(txBytes)
		require.NoError(t, err)
		canonical := parsed.GetRawBytes()
		txID := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), canonical)
		require.NoError(t, txMap.PutWithNodeType(txID, leaf, shamap.NodeTypeTransactionWithMeta))
	}
	require.NoError(t, txMap.SetImmutable())
	txRoot, err := txMap.Hash()
	require.NoError(t, err)
	hdr := header.LedgerHeader{TxHash: txRoot}
	hdrBytes := header.AddRaw(hdr, false)
	hash := header.CalculateHash(hdr)
	return &message.ReplayDeltaResponse{
		LedgerHash:   hash[:],
		LedgerHeader: hdrBytes,
		Transactions: leaves,
	}
}

func TestVerifyReplayDeltaResponseCanonicalizesTxAndPreservesLeaf(t *testing.T) {
	canonical := inboundtest.AccountSetBytes(t, 1)
	reordered := parserTestReorderedAccountSet(t, canonical, 1)
	leaf := parserTestLeaf(t, reordered, 7, false)
	response := parserTestResponse(t, [][]byte{leaf})
	response.LedgerHeader = append(response.LedgerHeader, 0xA5, 0x5A)

	_, txMap, decoded, err := verifyReplayDeltaResponse(context.Background(), response)
	require.NoError(t, err)
	require.Equal(t, 1, txMap.Size())
	require.Len(t, decoded, 1)
	require.Equal(t, canonical, decoded[0].TxBytes)
	require.Equal(t, leaf, decoded[0].LeafBlob)
	require.Equal(t, uint32(7), decoded[0].Index)
}

// rippled 3.5.0 parses the metadata as a top-level STObject, which rejects an
// end-of-object marker (LedgerReplayMsgHandler.cpp:319, STObject.cpp:229-235).
func TestVerifyReplayDeltaResponseRejectsMetadataTerminator(t *testing.T) {
	leaf := parserTestLeaf(t, inboundtest.AccountSetBytes(t, 1), 7, true)
	response := parserTestResponse(t, [][]byte{leaf})

	_, _, _, err := verifyReplayDeltaResponse(context.Background(), response)
	require.ErrorIs(t, err, ErrReplayMalformed)
}

func TestVerifyReplayDeltaResponseKeepsDistinctIDsForDuplicateMetadataIndex(t *testing.T) {
	first := parserTestLeaf(t, inboundtest.AccountSetBytes(t, 1), 7, false)
	second := parserTestLeaf(t, inboundtest.AccountSetBytes(t, 2), 7, false)
	response := parserTestResponse(t, [][]byte{first, second})

	_, txMap, decoded, err := verifyReplayDeltaResponse(context.Background(), response)
	require.NoError(t, err)
	require.Equal(t, 2, txMap.Size())
	require.Len(t, decoded, 1)
	require.Equal(t, uint32(7), decoded[0].Index)
	require.Equal(t, first, decoded[0].LeafBlob)
}

func TestVerifyReplayDeltaResponseRejectsNilAsMalformed(t *testing.T) {
	err := VerifyReplayDeltaResponse(nil)
	require.ErrorIs(t, err, ErrReplayMalformed)
}

func TestVerifyReplayDeltaResponseRejectsMissingMetadataIndex(t *testing.T) {
	leaf := parserTestLeafWithMetadata(t, inboundtest.AccountSetBytes(t, 1), map[string]any{
		"TransactionResult": "tesSUCCESS",
	}, false)
	response := parserTestResponse(t, [][]byte{leaf})

	err := VerifyReplayDeltaResponse(response)
	require.ErrorIs(t, err, ErrReplayMalformed)
}

func TestVerifyReplayDeltaResponseRejectsInvalidTransactionWithMatchingRoot(t *testing.T) {
	missingFee, err := binarycodec.EncodeBytes(map[string]any{
		"TransactionType": "AccountSet",
		"Account":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"Sequence":        1,
		"SigningPubKey":   "",
	})
	require.NoError(t, err)
	leaf, id := makeTxWithMetaBlob(t, missingFee, 0)
	response, _ := buildDeltaResponse(t, makeGenesisLedger(t), [][]byte{leaf}, [][32]byte{id})
	require.ErrorIs(t, VerifyReplayDeltaResponse(response), ErrReplayMalformed)
}

// VerifyReplayDeltaResponse checks a response without an acquisition to
// match it against.
func VerifyReplayDeltaResponse(resp *message.ReplayDeltaResponse) error {
	_, _, _, err := verifyReplayDeltaResponse(context.Background(), resp)
	return err
}
