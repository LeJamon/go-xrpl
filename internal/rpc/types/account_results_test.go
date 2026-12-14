package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountResultJSON(t *testing.T) {
	line, err := json.Marshal(TrustLine{Account: "rPeer", Currency: "USD", Balance: "0", Limit: "0", LimitPeer: "0", HasReserve: true})
	require.NoError(t, err)
	require.JSONEq(t, `{"account":"rPeer","currency":"USD","balance":"0","limit":"0","limit_peer":"0"}`, string(line))

	offer, err := json.Marshal(AccountOffer{TakerGets: "1", TakerPays: "2", Quality: "2"})
	require.NoError(t, err)
	require.JSONEq(t, `{"flags":0,"seq":0,"quality":"2","taker_gets":"1","taker_pays":"2"}`, string(offer))
}
