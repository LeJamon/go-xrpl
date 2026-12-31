package adaptor

import (
	"context"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	validatorlist "github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/stretchr/testify/require"
)

type heldPreparationAdaptor struct {
	*Adaptor
	preparing  chan struct{}
	finalizing chan struct{}
	release    chan struct{}
}

func (a *heldPreparationAdaptor) OnLedgerFullyValidated(id consensus.LedgerID, seq uint32) {
	a.finalizing <- struct{}{}
	a.Adaptor.OnLedgerFullyValidated(id, seq)
}

func (a *heldPreparationAdaptor) PreparePreferredLedger(ctx context.Context, l consensus.Ledger) (consensus.PreferredLedgerPreparation, error) {
	prepared, err := a.Adaptor.PreparePreferredLedger(ctx, l)
	if err != nil {
		return nil, err
	}
	close(a.preparing)
	return heldPreparation{prepared, a.release}, nil
}

type heldPreparation struct {
	consensus.PreferredLedgerPreparation
	release chan struct{}
}

func (p heldPreparation) Wait(ctx context.Context) error {
	<-p.release
	return p.PreferredLedgerPreparation.Wait(ctx)
}

func TestRoundStartsWhileTrustChangeFinalizesLedger(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(*testing.T, Config) (*Adaptor, func())
	}{
		{"publisher list", func(t *testing.T, cfg Config) (*Adaptor, func()) {
			fixture := newTokenFixture(t, 0x78, 3)
			publisher, err := newValidatorIdentityFromToken(fixture.tokenBlock)
			require.NoError(t, err)
			t.Cleanup(func() { _ = publisher.Close() })
			cfg.ValidatorManifests = manifest.NewCache()
			agg, err := validatorlist.New(validatorlist.Config{
				PublisherKeys:      []validatorlist.PublisherKey{validatorlist.PublisherKey(publisher.MasterKey)},
				Threshold:          1,
				ValidatorManifests: cfg.ValidatorManifests,
				PublisherManifests: manifest.NewCache(),
				Clock:              time.Now,
			})
			require.NoError(t, err)
			cfg.RefreshUNL = agg.RefreshTrust
			cfg.UNLBlocked = agg.IsUNLBlocked
			cfg.QuorumUnavailable = agg.IsQuorumUnavailable
			cfg.Listed = agg.IsListed
			a := New(cfg)
			wireValidatorListTrust(&Components{Adaptor: a, ValidatorList: agg})
			blob, signature := signedConnectList(t, fixture, cfg.Identity.MasterKey)
			rawManifest := []byte(base64.StdEncoding.EncodeToString(publisher.SerializedMfst))
			return a, func() { agg.ApplyList(rawManifest, blob, signature, 1, "site://") }
		}},
		{"static reload", func(_ *testing.T, cfg Config) (*Adaptor, func()) {
			a := New(cfg)
			c := &Components{Adaptor: a}
			key := [33]byte{0xed, 1}
			c.ReloadStaticValidators([]consensus.NodeID{consensus.CalcNodeID(key)}, [][33]byte{key})
			return a, func() { c.ReloadStaticValidators(nil, nil) }
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService(t, nonStandaloneServiceConfig)
			identity, err := NewValidatorIdentity(testValidatorSeed)
			require.NoError(t, err)
			base, changeTrust := tt.setup(t, Config{LedgerService: svc, Identity: identity})
			base.SetOperatingMode(consensus.OpModeConnected)
			a := &heldPreparationAdaptor{base, make(chan struct{}), make(chan struct{}, 2), make(chan struct{})}
			cfg := rcl.DefaultConfig()
			cfg.ManualTick = true
			cfg.Timing.LedgerIdleInterval = -time.Minute
			engine := rcl.NewEngine(a, cfg)
			require.NoError(t, engine.Start(t.Context()))
			release := sync.OnceFunc(func() { close(a.release) })
			t.Cleanup(func() {
				release()
				svc.Stop()
				_ = engine.Stop()
			})

			closed := svc.GetClosedLedger()
			_, child, _, _ := buildSuccessorAgainstParent(t, closed)
			_, next, _, _ := buildSuccessorAgainstParent(t, child)
			state, err := next.StateMapSnapshot()
			require.NoError(t, err)
			txs, err := next.TxMapSnapshot()
			require.NoError(t, err)
			header := next.Header()
			require.NoError(t, svc.StoreLedgerWithState(t.Context(), &header, state, txs))
			for i, l := range []*ledger.Ledger{closed, next} {
				validation := &consensus.Validation{
					LedgerSeq: l.Sequence(), LedgerID: l.Hash(),
					SignTime: a.Now().Add(time.Duration(i) * time.Second), SeenTime: a.Now(), Full: true,
				}
				require.NoError(t, a.SignValidation(validation))
				require.NoError(t, engine.OnValidation(validation, 0))
			}
			require.Nil(t, svc.GetValidatedLedger())
			result, err := engine.TrySwitchToLedger(next.Hash())
			require.NoError(t, err)
			require.Equal(t, consensus.LedgerSwitchBusy, result)

			wait := func(what string, done <-chan struct{}) {
				t.Helper()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s is blocked", what)
				}
			}
			wait("switch preparation", a.preparing)

			changed := make(chan struct{})
			go func() {
				defer close(changed)
				changeTrust()
			}()
			wait("trust change", a.finalizing)

			started := make(chan struct{})
			go func() {
				defer close(started)
				engine.TimerEntry()
			}()
			wait("round start", started)
			require.Equal(t, []consensus.NodeID{identity.NodeID}, a.GetTrustedValidators())
			require.Equal(t, 1, a.GetQuorum())
			require.Nil(t, svc.GetValidatedLedger())

			release()
			wait("ledger finalization", changed)
			require.Eventually(t, func() bool {
				validated := svc.GetValidatedLedger()
				return validated != nil && (validated.Hash() == closed.Hash() || validated.Hash() == next.Hash())
			}, 5*time.Second, time.Millisecond)
		})
	}
}
