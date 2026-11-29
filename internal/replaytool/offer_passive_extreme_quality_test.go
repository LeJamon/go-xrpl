package replaytool

import (
	_ "embed"
	"testing"

	"github.com/stretchr/testify/require"
)

//go:embed testdata/offer_passive_extreme_quality_76117.json
var offerPassiveExtremeQualityFixture []byte

func TestHistoricalOfferPassiveExtremeQuality(t *testing.T) {
	fixture := parseHistoricalLedgerFixture(t, offerPassiveExtremeQualityFixture)
	require.Len(t, fixture.Transactions, 5)
	offerRecord := fixture.Transactions[1]
	require.Equal(t, "B2082E580CA517BFAB68398E38F8851C7EF588D6E7D77530FF2B78D179C9F541", offerRecord.Hash)
	require.Equal(t, "tesSUCCESS", offerRecord.PeerResult)

	replayHistoricalLedgerFixture(t, fixture)
}
