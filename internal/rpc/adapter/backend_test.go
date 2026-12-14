package adapter

import (
	"context"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/stretchr/testify/require"
)

type fakeBackend struct {
	Backend
	validated       uint32
	validatedLedger *ledger.Ledger
	status          replayfault.Status
	err             error
}

func (f *fakeBackend) GetValidatedLedgerIndex() uint32                    { return f.validated }
func (f *fakeBackend) GetValidatedLedgerAge() time.Duration               { return 0 }
func (f *fakeBackend) ReplayFaultStatus() replayfault.Status              { return f.status }
func (f *fakeBackend) ReplayBlocked() bool                                { return f.status.Blocked }
func (f *fakeBackend) GetLedgerBySequence(uint32) (*ledger.Ledger, error) { return nil, f.err }
func (f *fakeBackend) GetLedgerByHash([32]byte) (*ledger.Ledger, error)   { return nil, f.err }
func (f *fakeBackend) GetLedgerByHashContext(context.Context, [32]byte) (*ledger.Ledger, error) {
	return nil, f.err
}

func newStandaloneService(t *testing.T) *service.Service {
	t.Helper()
	svc, err := service.New(service.Config{Standalone: true, GenesisConfig: genesis.DefaultConfig()})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	return svc
}

func TestLedgerServiceAdapterDelegatesToBackend(t *testing.T) {
	status := replayfault.Status{FollowerMode: true}
	a := NewLedgerServiceAdapter(&fakeBackend{validated: 42, status: status})
	require.Equal(t, uint32(42), a.GetValidatedLedgerIndex())
	require.False(t, a.ReplayBlocked())
	require.Equal(t, status, a.ReplayFaultStatus())
}

func TestLedgerServiceAdapterWithoutServiceIsReplayBlocked(t *testing.T) {
	var svc *service.Service
	for name, a := range map[string]*LedgerServiceAdapter{
		"nil":        NewLedgerServiceAdapter(nil),
		"typed nil":  NewLedgerServiceAdapter(svc),
		"zero value": {},
	} {
		t.Run(name, func(t *testing.T) {
			require.True(t, a.ReplayBlocked())
			status := a.ReplayFaultStatus()
			require.True(t, status.Blocked)
			require.Error(t, status.PersistenceError)
			require.Error(t, a.StartReplayFaultRecovery("id"))
			require.Error(t, a.RevalidateReplayFault(t.Context(), "id"))
		})
	}
}

func (f *fakeBackend) GetValidatedLedger() *ledger.Ledger { return f.validatedLedger }

func TestValidatedLedgerView(t *testing.T) {
	backend := &fakeBackend{}
	adapter := NewLedgerServiceAdapter(backend)
	require.Nil(t, adapter.GetValidatedLedgerView())
	backend.validatedLedger = newStandaloneService(t).GetValidatedLedger()
	require.NotNil(t, backend.validatedLedger)
	require.Same(t, backend.validatedLedger, adapter.GetValidatedLedgerView())
}
