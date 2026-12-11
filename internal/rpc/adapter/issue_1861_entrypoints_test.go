package adapter

import (
	"encoding/hex"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	fixture "github.com/LeJamon/go-xrpl/internal/tx/testdata"
	"github.com/stretchr/testify/require"
)

func TestSubmitHistoricalOperationLimitBlobThroughAdapter(t *testing.T) {
	all.RegisterAll()

	raw, err := hex.DecodeString(fixture.Issue1861HistoricalTxBlobHex)
	require.NoError(t, err)

	result, err := NewLedgerServiceAdapter(newStandaloneService(t)).SubmitTransaction(nil, hex.EncodeToString(raw))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, ter.TerNO_ACCOUNT.String(), result.EngineResult)
}
