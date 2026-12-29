package adapter

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/stretchr/testify/require"
)

func TestLedgerReaderAdapterPreservesHeaderRootsAndRules(t *testing.T) {
	svc := newStandaloneService(t)
	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	reader, err := NewLedgerServiceAdapter(svc).GetLedgerBySequence(closed.Sequence())
	require.NoError(t, err)

	header := closed.Header()
	require.Equal(t, header.TxHash, reader.TxMapHash())
	require.Equal(t, header.AccountHash, reader.StateMapHash())

	rulesSource, ok := reader.(types.LedgerAmendmentRulesErrorSource)
	require.True(t, ok)
	rules, err := rulesSource.LedgerAmendmentRulesWithError()
	require.NoError(t, err)
	require.NotNil(t, rules)
	require.Same(t, rules, reader.(types.LedgerAmendmentRulesSource).LedgerAmendmentRules())
}

func TestLedgerReaderAdapterReturnsOpenHeaderRoots(t *testing.T) {
	svc := newStandaloneService(t)
	open := svc.GetOpenLedger()
	require.NotNil(t, open)
	parent := svc.GetClosedLedger()
	require.NotNil(t, parent)
	header := open.Header()
	parentHeader := parent.Header()
	require.NotEqual(t, parentHeader.Hash, header.Hash)
	require.Equal(t, [32]byte{}, header.TxHash)
	require.Equal(t, [32]byte{}, header.AccountHash)
	require.Zero(t, header.CloseFlags)

	// Pending writes change the live roots while RPC retains the parent's roots.
	require.NoError(t, open.AddTransaction([32]byte{0x01}, make([]byte, 12)))
	require.NoError(t, open.Insert(keylet.Keylet{Key: [32]byte{0x02}}, make([]byte, 12)))
	liveTxHash, err := open.TxMapHash()
	require.NoError(t, err)
	liveStateHash, err := open.StateMapHash()
	require.NoError(t, err)
	require.NotEqual(t, header.TxHash, liveTxHash)
	require.NotEqual(t, header.AccountHash, liveStateHash)

	reader, err := NewLedgerServiceAdapter(svc).GetLedgerBySequence(open.Sequence())
	require.NoError(t, err)
	require.Equal(t, parentHeader.Hash, reader.Hash())
	require.Equal(t, parentHeader.TxHash, reader.TxMapHash())
	require.Equal(t, parentHeader.AccountHash, reader.StateMapHash())
	require.Equal(t, header, open.Header())
}

func TestLedgerServiceAdapterRejectsMalformedTransactionBlob(t *testing.T) {
	txJSON := []byte(`{"TransactionType":"AccountSet","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Fee":"10","Sequence":1,"SigningPubKey":""}`)
	_, err := NewLedgerServiceAdapter(nil).SubmitTransaction(txJSON, "not-hex")
	require.Error(t, err)
	require.ErrorContains(t, err, "decode tx_blob")
}
