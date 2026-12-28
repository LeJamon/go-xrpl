package subscription

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHasProposedTransactionSubscribers(t *testing.T) {
	for _, body := range []string{
		`{"streams":["transactions_proposed"]}`,
		`{"accounts_proposed":["rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"]}`,
	} {
		t.Run(body, func(t *testing.T) {
			manager := NewManager()
			_, registration := attach(t, manager, "proposed", 1)
			require.Nil(t, manager.HandleSubscribe(registration, decodeRequest(t, `{"streams":["transactions"]}`), false))
			require.False(t, manager.HasProposedTransactionSubscribers())
			require.Nil(t, manager.HandleSubscribe(registration, decodeRequest(t, body), false))
			require.True(t, manager.HasProposedTransactionSubscribers())
			require.Nil(t, manager.HandleUnsubscribe(registration, decodeRequest(t, body)))
			require.False(t, manager.HasProposedTransactionSubscribers())
		})
	}
}
