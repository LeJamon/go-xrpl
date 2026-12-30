package adaptor

import (
	"testing"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/stretchr/testify/require"
)

type uncachedValidatedLedgers struct{ adaptorLedgers }

func (uncachedValidatedLedgers) GetCachedLedgerByHash([32]byte) (*ledger.Ledger, bool) {
	return nil, false
}

func TestFreshNonStandaloneValidatedFrontierAdvancesAtQuorum(t *testing.T) {
	svc := adg_newNonStandaloneService(t)
	t.Cleanup(svc.Stop)
	a := New(Config{LedgerService: svc})

	require.Equal(t, consensus.LedgerID{}, a.GetValidatedLedgerHash())
	require.Zero(t, a.GetValidatedLedgerIndex())

	closed := svc.GetClosedLedger()
	require.NotNil(t, closed)
	a.OnLedgerFullyValidated(consensus.LedgerID(closed.Hash()), closed.Sequence())

	validated := svc.GetValidatedLedger()
	require.NotNil(t, validated)
	require.Equal(t, closed.Sequence(), svc.GetValidatedLedgerIndex())
	require.Equal(t, closed.Hash(), validated.Hash())
	require.Equal(t, consensus.LedgerID(closed.Hash()), a.GetValidatedLedgerHash())
	require.Equal(t, closed.Sequence(), a.GetValidatedLedgerIndex())

	uncached := New(Config{LedgerService: uncachedValidatedLedgers{svc}})
	id := uncached.GetValidatedLedgerHash()
	require.Equal(t, consensus.LedgerID(closed.Hash()), id)
	_, err := uncached.GetLedger(id)
	require.ErrorIs(t, err, errLedgerNotFound)
	require.Equal(t, closed.Sequence(), uncached.GetValidatedLedgerIndex())
	require.Equal(t, id, consensus.LedgerID(uncached.validatedLedger().Hash()))
}
