package adapter

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/ledger/replayfault"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/stretchr/testify/require"
)

type fakeBackend struct {
	Backend
	validated uint32
	status    replayfault.Status
}

func (f *fakeBackend) GetValidatedLedgerIndex() uint32       { return f.validated }
func (f *fakeBackend) ReplayFaultStatus() replayfault.Status { return f.status }
func (f *fakeBackend) ReplayBlocked() bool                   { return f.status.Blocked }

func TestLedgerServiceAdapterDelegatesToBackend(t *testing.T) {
	status := replayfault.Status{FollowerMode: true}
	a := NewLedgerServiceAdapter(&fakeBackend{validated: 42, status: status})
	require.Equal(t, uint32(42), a.GetValidatedLedgerIndex())
	require.False(t, a.ReplayBlocked())
	require.Equal(t, status, a.ReplayFaultStatus())
}

func TestLedgerServiceAdapterWithoutService(t *testing.T) {
	var svc *service.Service
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, a := range map[string]*LedgerServiceAdapter{
		"nil":        NewLedgerServiceAdapter(nil),
		"typed nil":  NewLedgerServiceAdapter(svc),
		"zero value": {},
	} {
		t.Run(name, func(t *testing.T) {
			address, err := a.GetGenesisAccount()
			require.NoError(t, err)
			require.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", address)

			_, err = a.GetAccountInfo(ctx, "", "current")
			require.ErrorIs(t, err, context.Canceled)
			_, err = a.GetLedgerByHashContext(ctx, [32]byte{})
			require.ErrorIs(t, err, context.Canceled)
			_, err = a.GetAutofillFee(nil, false, 1, 0)
			require.ErrorContains(t, err, "invalid fee limit factors")

			require.True(t, a.ReplayBlocked())
			status := a.ReplayFaultStatus()
			require.True(t, status.Blocked)
			require.Error(t, status.PersistenceError)
			require.Error(t, a.StartReplayFaultRecovery("id"))
			require.Error(t, a.RevalidateReplayFault(t.Context(), "id"))
		})
	}
}

// TestUnavailableBackendMatchesNilService pins the stand-in to what each
// method of a nil *service.Service returns or whether it panics.
func TestUnavailableBackendMatchesNilService(t *testing.T) {
	type pagers interface {
		accountCurrenciesPagerBackend
		noRippleCheckPagerBackend
	}
	methods := []reflect.Type{reflect.TypeFor[Backend](), reflect.TypeFor[pagers]()}
	want := reflect.ValueOf((*service.Service)(nil))
	got := reflect.ValueOf(unavailableBackend{})
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	for _, ctx := range []context.Context{cancelled, t.Context()} {
		for _, intArg := range []int{0, 1} {
			for _, iface := range methods {
				for i := range iface.NumMethod() {
					name := iface.Method(i).Name
					args := nilProbeArgs(want.MethodByName(name).Type(), ctx, intArg)
					wantOut, wantPanic := callRecover(want.MethodByName(name), args)
					gotOut, gotPanic := callRecover(got.MethodByName(name), args)
					require.Equal(t, wantPanic, gotPanic, "%s panic (ctx err %v, int %d)", name, ctx.Err(), intArg)
					require.Equal(t, wantOut, gotOut, "%s result (ctx err %v, int %d)", name, ctx.Err(), intArg)
				}
			}
		}
	}
}

func nilProbeArgs(fn reflect.Type, ctx context.Context, intArg int) []reflect.Value {
	args := make([]reflect.Value, fn.NumIn())
	for i := range args {
		switch in := fn.In(i); {
		case in == reflect.TypeFor[context.Context]():
			args[i] = reflect.ValueOf(ctx)
		case in.Kind() == reflect.Int:
			args[i] = reflect.ValueOf(intArg)
		default:
			args[i] = reflect.Zero(in)
		}
	}
	return args
}

func callRecover(fn reflect.Value, args []reflect.Value) (out []string, panicked bool) {
	defer func() {
		if recover() != nil {
			out, panicked = nil, true
		}
	}()
	for _, v := range fn.Call(args) {
		out = append(out, fmt.Sprint(v.Interface()))
	}
	return out, false
}
