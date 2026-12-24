package adaptor

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/crypto/sha512half"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	jtx "github.com/LeJamon/go-xrpl/internal/testing"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type trackingPeerSessions map[peermanagement.PeerID]peermanagement.PeerTracking

func (s trackingPeerSessions) IsPeerConnected(id peermanagement.PeerID) bool {
	_, ok := s[id]
	return ok
}

func (s trackingPeerSessions) PeerTracking(id peermanagement.PeerID) peermanagement.PeerTracking {
	return s[id]
}

func withNetworkStartup() fixtureOption {
	return withServiceConfig(func(c *service.Config) {
		c.Standalone = false
		c.Startup.Mode = service.StartupNetwork
	})
}

func statePaymentBlob(t *testing.T) []byte {
	t.Helper()
	return routerSignedPaymentWithFee(t, jtx.NewTestEnv(t), jtx.MasterAccount(), jtx.NewAccount("state-destination"), 10, 1)
}

func TestPeerTransactionFromDivergedPeerIsIgnored(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}), withPeerSessions(trackingPeerSessions{
		7: peermanagement.PeerTrackingDiverged,
		8: peermanagement.PeerTrackingConverged,
		9: peermanagement.PeerTrackingUnknown,
	}))
	blob := statePaymentBlob(t)

	assert.Zero(t, f.router.handleTransaction(routerIngressMessage(blob, 7)))
	assert.Zero(t, f.router.handleTransaction(routerIngressMessage([]byte{1}, 7)), "malformed blob")
	assert.Zero(t, f.router.TransactionIngressMetrics().ParseWork)

	assert.True(t, f.router.handleTransaction(routerIngressMessage(blob, 8)).relayed)
	assert.Equal(t, resource.FeeInvalidData(), f.router.handleTransaction(routerIngressMessage([]byte{1}, 9)).charge)
}

func TestPeerTransactionIsIgnoredUntilNetworkLedger(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}), withNetworkStartup())
	blob := statePaymentBlob(t)
	require.True(t, f.svc.NeedsInitialSync())

	assert.Zero(t, f.router.handleTransaction(routerIngressMessage(blob, 7)))
	assert.Zero(t, f.router.handleTransaction(routerIngressMessage([]byte{1}, 7)), "malformed blob")
	assert.Zero(t, f.router.TransactionIngressMetrics().ParseWork)

	closed := f.svc.GetClosedLedger()
	f.adaptor.OnLedgerFullyValidated(consensus.LedgerID(closed.Hash()), closed.Sequence())
	require.False(t, f.svc.NeedsInitialSync())
	assert.True(t, f.router.handleTransaction(routerIngressMessage(blob, 7)).relayed)
}

func TestTxSetTransactionIsNotLearnedUntilNetworkLedger(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}), withNetworkStartup())
	blob := statePaymentBlob(t)
	id := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), blob)
	job := txSetLearnJob{peer: 7, id: id, blob: blob}

	f.router.handleTxSetLearnJob(job)
	known, err := f.adaptor.HasTx(consensus.TxID(id))
	require.NoError(t, err)
	assert.False(t, known)

	closed := f.svc.GetClosedLedger()
	f.adaptor.OnLedgerFullyValidated(consensus.LedgerID(closed.Hash()), closed.Sequence())
	f.router.handleTxSetLearnJob(job)
	known, err = f.adaptor.HasTx(consensus.TxID(id))
	require.NoError(t, err)
	assert.True(t, known)
}

func TestPeerTransactionNeedsRecentValidatedLedger(t *testing.T) {
	for _, tc := range []struct {
		name    string
		startup service.StartupMode
		age     time.Duration
		relayed bool
	}{
		{name: "four minutes old", age: 4 * time.Minute, relayed: true},
		{name: "older than four minutes", age: 4*time.Minute + time.Second},
		{name: "fresh network without a validated ledger", startup: service.StartupFresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouterFixture(t, withEngine(&mockEngine{}), withServiceConfig(func(c *service.Config) {
				c.Standalone = tc.startup == service.StartupNormal
				c.Startup.Mode = tc.startup
			}))
			closed := f.svc.GetClosedLedger()
			f.svc.SetValidatedLedgerAgeClock(func() time.Time { return closed.CloseTime().Add(tc.age) })
			blob := statePaymentBlob(t)

			first := f.router.handleTransaction(routerIngressMessage(blob, 7))
			assert.Equal(t, tc.relayed, first.relayed)
			assert.Zero(t, first.charge)

			f.svc.SetValidatedLedgerAt(closed.Sequence(), closed.Hash(), closed.CloseTime())
			f.svc.SetValidatedLedgerAgeClock(closed.CloseTime)
			assert.Zero(t, f.router.handleTransaction(routerIngressMessage(blob, 8)))
			assert.Equal(t, uint64(1), f.router.TransactionIngressMetrics().Deduped)
		})
	}
}

func TestPeerTransactionChargesWithStaleValidatedLedger(t *testing.T) {
	f := newRouterFixture(t, withEngine(&mockEngine{}))
	closed := f.svc.GetClosedLedger()
	f.svc.SetValidatedLedgerAgeClock(func() time.Time { return closed.CloseTime().Add(time.Hour) })
	blob := statePaymentBlob(t)
	hash := sha512half.Sum(protocol.HashPrefixTransactionID().Bytes(), blob)

	malformed := f.router.handleTransaction(routerIngressMessage([]byte{1}, 7))
	assert.Equal(t, resource.FeeInvalidData(), malformed.charge)

	require.Zero(t, f.router.handleTransaction(routerIngressMessage(blob, 7)))
	f.router.txSeen.markBad(hash)
	knownBad := f.router.handleTransaction(routerIngressMessage(blob, 7))
	assert.Equal(t, resource.FeeUselessData(), knownBad.charge)
	f.router.txSeen.now = func() time.Time { return time.Now().Add(transactionProcessInterval) }
	assert.Zero(t, f.router.handleTransaction(routerIngressMessage(blob, 7)), "checks of the submit job must not run")
}
