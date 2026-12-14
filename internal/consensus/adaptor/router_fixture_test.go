package adaptor

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/shamap"
)

// hookFamily exposes only the base Family interface, so optional storage
// capabilities of the wrapped family stay hidden. Nil hooks delegate.
type hookFamily struct {
	shamap.Family
	fetch      func(ctx context.Context, hash [32]byte) ([]byte, error)
	storeBatch func(ctx context.Context, entries []shamap.FlushEntry) error
}

func (f *hookFamily) Fetch(ctx context.Context, hash [32]byte) ([]byte, error) {
	if f.fetch != nil {
		return f.fetch(ctx, hash)
	}
	return f.Family.Fetch(ctx, hash)
}

func (f *hookFamily) StoreBatch(ctx context.Context, entries []shamap.FlushEntry) error {
	if f.storeBatch != nil {
		return f.storeBatch(ctx, entries)
	}
	return f.Family.StoreBatch(ctx, entries)
}

// routerFixture is a Router wired the way startup wires it: one network
// serves the adaptor and every router network role.
type routerFixture struct {
	router  *Router
	adaptor *Adaptor
	svc     *service.Service
	net     *fakeNetwork
	inbox   chan *peermanagement.InboundMessage
}

type fixtureConfig struct {
	engine         consensus.RouterEngine
	svc            *service.Service
	noService      bool
	serviceConfig  []func(*service.Config)
	adaptor        *Adaptor
	adaptorConfig  []func(*Config)
	noIdentity     bool
	unl            *[]consensus.NodeID
	inbox          chan *peermanagement.InboundMessage
	headerRequests bool
	replaySupport  bool
	network        []func(*routerNetworkConfig)
	deps           []func(*routerDeps)
}

type fixtureOption func(*fixtureConfig)

func withEngine(engine consensus.RouterEngine) fixtureOption {
	return func(c *fixtureConfig) { c.engine = engine }
}

func withService(svc *service.Service) fixtureOption {
	return func(c *fixtureConfig) { c.svc = svc }
}

func withLedgerService(svc *service.Service) fixtureOption {
	return func(c *fixtureConfig) {
		c.deps = append(c.deps, func(d *routerDeps) {
			if d.ledgers == nil {
				d.ledgers = svc
			}
			if d.catchupDeps.ledgers == nil {
				d.catchupDeps.ledgers = svc
			}
		})
	}
}

// withServiceConfig adjusts the standalone service the fixture starts.
func withServiceConfig(mutate func(*service.Config)) fixtureOption {
	return func(c *fixtureConfig) { c.serviceConfig = append(c.serviceConfig, mutate) }
}

func withoutService() fixtureOption {
	return func(c *fixtureConfig) { c.noService = true }
}

// withAdaptor routes the router through a caller-built adaptor; the fake
// network then serves only the router.
func withAdaptor(a *Adaptor) fixtureOption {
	return func(c *fixtureConfig) { c.adaptor = a }
}

func withAdaptorConfig(mutate func(*Config)) fixtureOption {
	return func(c *fixtureConfig) { c.adaptorConfig = append(c.adaptorConfig, mutate) }
}

// withoutIdentity builds a non-validating adaptor with an empty UNL.
func withoutIdentity() fixtureOption {
	return func(c *fixtureConfig) { c.noIdentity = true }
}

// withUNL replaces the default UNL, which holds only the local validator.
func withUNL(validators ...consensus.NodeID) fixtureOption {
	return func(c *fixtureConfig) { c.unl = &validators }
}

func withInbox(inbox chan *peermanagement.InboundMessage) fixtureOption {
	return func(c *fixtureConfig) { c.inbox = inbox }
}

func withHeaderRequests() fixtureOption {
	return func(c *fixtureConfig) { c.headerRequests = true }
}

// withReplaySupport models a production overlay whose peers advertise
// ledger replay and accept ledger-header requests.
func withReplaySupport() fixtureOption {
	return func(c *fixtureConfig) {
		c.headerRequests = true
		c.replaySupport = true
	}
}

func withNetwork(mutate func(*routerNetworkConfig)) fixtureOption {
	return func(c *fixtureConfig) { c.network = append(c.network, mutate) }
}

func withDeps(mutate func(*routerDeps)) fixtureOption {
	return func(c *fixtureConfig) { c.deps = append(c.deps, mutate) }
}

func withPeerSessions(view peerSessionView) fixtureOption {
	return withDeps(func(d *routerDeps) { d.peerSessions = view })
}

func withFloor(floor MinimumOnlineFloor) fixtureOption {
	return withDeps(func(d *routerDeps) { d.floor = floor })
}

func withHistory(backfill bool, depth uint32, onlineDelete bool) fixtureOption {
	return withDeps(func(d *routerDeps) { d.history = &historyPolicy{backfill, depth, onlineDelete} })
}

func withAcquisitionFamily(family shamap.Family) fixtureOption {
	return withDeps(func(d *routerDeps) { d.family = family })
}

func withAcquisitionMemory(budget *shamap.AcquisitionBudget) fixtureOption {
	return withDeps(func(d *routerDeps) { d.acquisitionMemory = budget })
}

func (c *fixtureConfig) routerDeps() routerDeps {
	var deps routerDeps
	for _, m := range c.deps {
		m(&deps)
	}
	return deps
}

func newTestService(tb testing.TB, mutate ...func(*service.Config)) *service.Service {
	tb.Helper()
	cfg := service.Config{
		Standalone:    true,
		GenesisConfig: genesis.DefaultConfig(),
	}
	for _, m := range mutate {
		m(&cfg)
	}
	svc, err := service.New(cfg)
	require.NoError(tb, err)
	require.NoError(tb, svc.Start())
	return svc
}

func newRouterFixture(tb testing.TB, opts ...fixtureOption) *routerFixture {
	tb.Helper()
	var cfg fixtureConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	f := &routerFixture{net: &fakeNetwork{}, inbox: cfg.inbox}
	if cfg.replaySupport {
		f.net.peerSupportsReplay = func(uint64) bool { return true }
	}
	if f.inbox == nil {
		f.inbox = make(chan *peermanagement.InboundMessage, 8)
	}
	f.svc = cfg.svc
	if f.svc == nil && !cfg.noService {
		f.svc = newTestService(tb, cfg.serviceConfig...)
	}

	f.adaptor = cfg.adaptor
	if f.adaptor == nil {
		adaptorCfg := Config{Sender: f.net}
		if f.svc != nil {
			adaptorCfg.LedgerService = f.svc
		}
		if !cfg.noIdentity {
			identity, err := NewValidatorIdentity(testValidatorSeed)
			require.NoError(tb, err)
			adaptorCfg.Identity = identity
			adaptorCfg.Validators = []consensus.NodeID{identity.NodeID}
		}
		if cfg.unl != nil {
			adaptorCfg.Validators = *cfg.unl
		}
		for _, m := range cfg.adaptorConfig {
			m(&adaptorCfg)
		}
		f.adaptor = New(adaptorCfg)
	}

	network := routerNetworkConfig{gossip: f.net, txSet: f.net, acquisition: f.net, serve: f.net}
	if cfg.headerRequests {
		network.acquisition = headerNetwork{f.net}
	}
	for _, m := range cfg.network {
		m(&network)
	}
	deps := cfg.routerDeps()
	if deps.ledgers == nil && f.svc != nil {
		deps.ledgers = f.svc
	}
	if deps.catchupDeps.ledgers == nil && f.svc != nil {
		deps.catchupDeps.ledgers = f.svc
	}
	f.router = newRouter(cfg.engine, f.adaptor, f.inbox, network, deps)
	return f
}
