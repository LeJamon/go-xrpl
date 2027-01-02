package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/adaptor"
	"github.com/LeJamon/go-xrpl/internal/ledger/cleaner"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/ledger/shamapstore"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/observability"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/rpc"
	rpcadapter "github.com/LeJamon/go-xrpl/internal/rpc/adapter"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/internal/watchdog"
	xrpllog "github.com/LeJamon/go-xrpl/log"
	"github.com/LeJamon/go-xrpl/shamap/backend"
	"github.com/LeJamon/go-xrpl/storage/nodestore"
	"github.com/LeJamon/go-xrpl/storage/relationaldb"
)

type nodeRuntime struct {
	ctx    context.Context
	cancel context.CancelCauseFunc

	appConfig  *config.Config
	configPath string
	standalone bool
	startup    service.StartupConfig
	rootLogger xrpllog.Logger
	serverLog  xrpllog.Logger
	options    RunOptions

	nodeStore  nodestore.Database
	repo       relationaldb.RepositoryManager
	nodeFamily *backend.NodeStore
	memory     *nodeMemory

	ledger        *service.Service
	cleaner       *cleaner.Cleaner
	cleanerSource *ledgerCleanerSource
	rotator       *shamapstore.Rotator

	consensus            *adaptor.Components
	peerConnectScheduler *peerConnectScheduler
	resourceManager      *resource.Manager
	ownsResourceManager  bool

	services       *types.ServiceGraphBuilder
	serviceGraph   *types.ServiceGraph
	ledgerAdapter  *rpcadapter.LedgerServiceAdapter
	httpServer     *rpc.Server
	wsServer       *rpc.WebSocketServer
	publisher      *rpc.Publisher
	accountHistory *accountHistorySubscriptions
	transports     *boundRPCTransports
	watchdog       *watchdog.Watchdog

	networkID                     uint32
	retentionFloor                func() uint32
	prepareFastLoadCheckpoint     func(context.Context) (bool, error)
	shutdownCh                    chan struct{}
	shutdowner                    types.Shutdowner
	stopSampler                   func()
	stopWatchdog                  func()
	stopLoadManager               func()
	stopMemoryMetrics             func()
	stopSHAMapMetrics             func()
	stopNodeStoreMetrics          func()
	stopLedgerServeMetrics        func()
	stopTransactionIngressMetrics func()
}

func newNodeRuntime(
	ctx context.Context,
	appConfig *config.Config,
	configPath string,
	standalone bool,
	startup service.StartupConfig,
	rootLogger, serverLog xrpllog.Logger,
	options RunOptions,
) *nodeRuntime {
	runtimeCtx, cancel := context.WithCancelCause(ctx)
	shutdownCh := make(chan struct{}, 1)
	return &nodeRuntime{
		ctx:        runtimeCtx,
		cancel:     cancel,
		appConfig:  appConfig,
		configPath: configPath,
		standalone: standalone,
		startup:    startup,
		rootLogger: rootLogger,
		serverLog:  serverLog,
		options:    options,
		shutdownCh: shutdownCh,
		shutdowner: &shutdownController{log: serverLog, ch: shutdownCh},
	}
}

type shutdownController struct {
	log xrpllog.Logger
	ch  chan<- struct{}
}

func (c *shutdownController) RequestShutdown() {
	if c == nil {
		return
	}
	c.log.Info("Shutdown requested via RPC stop command")
	select {
	case c.ch <- struct{}{}:
	default:
	}
}

func (r *nodeRuntime) run() (runErr error) {
	defer r.cancel(nil)
	if err := context.Cause(r.ctx); err != nil {
		return err
	}
	if err := validateTrustedValidatorConfig(r.appConfig, r.standalone); err != nil {
		return err
	}

	defer func() {
		r.stopRuntime()
		if shutdownErr := r.shutdown(); shutdownErr != nil {
			runErr = errors.Join(runErr, shutdownErr)
		}
		if r.stopMemoryMetrics != nil {
			r.stopMemoryMetrics()
		}
		if r.stopNodeStoreMetrics != nil {
			r.stopNodeStoreMetrics()
		}
		if r.stopSHAMapMetrics != nil {
			r.stopSHAMapMetrics()
		}
		if r.stopLedgerServeMetrics != nil {
			r.stopLedgerServeMetrics()
		}
		if r.stopTransactionIngressMetrics != nil {
			r.stopTransactionIngressMetrics()
		}
	}()

	stages := []func() error{
		r.configureMemory,
		r.configureStorage,
		r.configureLedger,
		r.configureMaintenance,
		r.configureConsensus,
		r.configureWatchdog,
		r.bindRPC,
		r.bindStreams,
		r.bindTransports,
		r.start,
	}
	for _, stage := range stages {
		if err := stage(); err != nil {
			return err
		}
	}
	return r.wait()
}

func (r *nodeRuntime) configureStorage() error {
	var cacheMemory nodestore.MemoryBudget
	if r.memory != nil {
		cacheMemory = r.memory.nodes
		if r.memory.storage != nil {
			if !r.memory.storage.TryReserve(r.memory.storageBytes) {
				return errors.New("resources: storage commitment unavailable")
			}
			r.memory.releaseStorage = sync.OnceFunc(func() { r.memory.storage.Release(r.memory.storageBytes) })
		}
	}
	nodeStore, repo, err := setupStorage(r.ctx, r.appConfig, r.serverLog, cacheMemory)
	r.nodeStore = nodeStore
	r.repo = repo
	if err != nil {
		if r.memory != nil && r.memory.releaseStorage != nil {
			r.memory.releaseStorage()
		}
		return err
	}
	if err := context.Cause(r.ctx); err != nil {
		return err
	}
	if r.nodeStore != nil {
		var options backend.NodeStoreOptions
		if r.memory != nil {
			options.CacheMemoryBudget = r.memory.fullBelow
			options.CleanMemoryBudget = r.memory.cleanNodes
			options.CleanCacheBytes = r.memory.cleanNodes.Limit()
		}
		r.nodeFamily = backend.New(r.nodeStore, options)
		r.stopSHAMapMetrics = observability.SetSHAMapCleanResidency(r.nodeFamily.SHAMapCleanResidency())
		r.stopNodeStoreMetrics = observability.SetNodeStore(r.nodeStore)
	}
	return nil
}

func (r *nodeRuntime) configureLedger() error {
	ctx := r.ctx
	genesisFile := r.appConfig.GenesisFile
	var genesisConfig genesis.Config
	var genesisJSONConfig *config.GenesisConfig
	if genesisFile != "" {
		genesisJSON, err := config.LoadGenesisJSON(genesisFile)
		if err != nil {
			return fmt.Errorf("load genesis file %q: %w", genesisFile, err)
		}
		if err := genesisJSON.Validate(); err != nil {
			return fmt.Errorf("invalid genesis file %q: %w", genesisFile, err)
		}
		genesisCfg, err := genesisJSON.ToGenesisConfig()
		if err != nil {
			return fmt.Errorf("parse genesis configuration %q: %w", genesisFile, err)
		}
		genesisJSONConfig = genesisCfg
		genesisConfig = genesis.Config{
			TotalXRP:            genesisCfg.TotalXRP,
			CloseTimeResolution: genesisCfg.CloseTimeResolution,
			Fees: genesis.DefaultFees{
				BaseFee:          genesisCfg.BaseFee,
				ReserveBase:      genesisCfg.ReserveBase,
				ReserveIncrement: genesisCfg.ReserveIncrement,
				SmartEscrow:      genesisCfg.SmartEscrowVotes.WithDefaults(),
				SmartEscrowSet:   slices.Contains(genesisCfg.Amendments, amendment.FeatureSmartEscrow),
			},
			Amendments: genesisCfg.Amendments,
		}
		for _, acc := range genesisCfg.InitialAccounts {
			genesisConfig.InitialAccounts = append(genesisConfig.InitialAccounts, genesis.InitialAccount{
				Address:  acc.Address,
				Balance:  acc.Balance,
				Sequence: acc.Sequence,
				Flags:    acc.Flags,
			})
		}
		r.serverLog.Info("Genesis config loaded", "path", genesisFile)
	} else {
		genesisConfig = genesis.DefaultConfig()
		if r.appConfig.GenesisAmendmentsDisabled {
			genesisConfig.Amendments = nil
		}
		r.serverLog.Info("Genesis config using built-in defaults")
	}
	applyGenesisVotingSmartEscrowFees(&genesisConfig, genesisJSONConfig, r.appConfig.Voting)

	networkID, err := r.appConfig.ResolvedNetworkID()
	if err != nil {
		return fmt.Errorf("get network ID: %w", err)
	}
	r.networkID = uint32(networkID)

	// One instance is shared between the ledger service (which folds validated
	// flag ledgers into it) and the consensus adaptor (which sources vote
	// stances from it).
	amendmentTable, err := buildTable(ctx, r.appConfig.Amendments, r.repo, r.serverLog)
	if err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}

	// Build the transaction-queue config from the operator's
	// [transaction_queue] stanza layered over the rippled defaults.
	txqCfg, err := service.TxQConfigFromTuning(r.appConfig.TransactionQueue, r.standalone)
	if err != nil {
		return err
	}

	cfg := service.Config{
		ReplayFaultPath:     replayFaultPath(r.appConfig),
		Standalone:          r.standalone,
		NodeSize:            r.appConfig.NodeSize,
		SweepInterval:       r.appConfig.ResolvedSweepInterval(),
		FetchDepth:          effectivePeerFetchDepth(r.appConfig.GetFetchDepthUint32(), r.appConfig.NodeDB.OnlineDelete),
		LedgerCacheSize:     uint32(r.appConfig.ResolvedLedgerCacheSize()),
		NetworkID:           uint32(networkID),
		NodeStore:           r.nodeStore,
		FastLoad:            r.appConfig.NodeDB.FastLoad,
		FastLoadWorkers:     r.appConfig.NodeDB.FastLoadWorkers,
		RelationalDB:        r.repo,
		Logger:              r.rootLogger,
		Table:               amendmentTable,
		TxQ:                 &txqCfg,
		LocalLoadFeeUpdates: r.appConfig.LocalLoadFeeUpdates,
		Startup:             r.startup,
	}
	if r.nodeFamily != nil {
		cfg.SHAMapFamily = r.nodeFamily
	}
	if r.memory != nil {
		cfg.RelayMemory = r.memory.relay
		if r.memory.persistence != nil {
			cfg.PersistenceMemory = r.memory.persistence
		}
		if r.memory.speculative != nil {
			cfg.SpeculativeMemory = r.memory.speculative
		}
		if r.memory.replayVerification != nil {
			cfg.ReplayVerificationMemory = r.memory.replayVerification
		}
	}
	cfg.GenesisConfig = genesisConfig
	configuredFees := configuredLedgerLoadFees(r.appConfig)
	if slices.Contains(genesisConfig.Amendments, amendment.FeatureSmartEscrow) {
		configuredFees.SmartEscrow = genesisConfig.Fees.SmartEscrow
		configuredFees.SmartEscrowSet = genesisConfig.Fees.SmartEscrowSet
	}
	cfg.ConfiguredFees = &configuredFees

	r.ledger, err = service.New(cfg)
	if err != nil {
		return fmt.Errorf("create ledger service: %w", err)
	}

	if err := r.ledger.Start(); err != nil {
		return fmt.Errorf("start ledger service: %w", err)
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return nil
}

func applyGenesisVotingSmartEscrowFees(dst *genesis.Config, source *config.GenesisConfig, voting config.VotingConfig) {
	if dst == nil || !slices.Contains(dst.Amendments, amendment.FeatureSmartEscrow) {
		return
	}
	votes := voting.SmartEscrowVotes()
	if source != nil {
		if source.SmartEscrowVotes.GasLimit != nil {
			votes.GasLimit = source.SmartEscrowVotes.GasLimit
		}
		if source.SmartEscrowVotes.BytecodeSizeLimit != nil {
			votes.BytecodeSizeLimit = source.SmartEscrowVotes.BytecodeSizeLimit
		}
		if source.SmartEscrowVotes.GasPrice != nil {
			votes.GasPrice = source.SmartEscrowVotes.GasPrice
		}
	}
	dst.Fees.SmartEscrow = votes.WithDefaults()
	dst.Fees.SmartEscrowSet = true
}

func replayFaultPath(appCfg *config.Config) string {
	if appCfg == nil {
		return ""
	}
	if dataDir := appCfg.LocalStateDir(); dataDir != "" {
		return filepath.Join(dataDir, "replay-fault.json")
	}
	return ""
}

func (r *nodeRuntime) configureMaintenance() error {
	ctx := r.ctx
	sampler := observability.NewSchedLatencySampler()
	if err := sampler.Start(ctx); err != nil {
		return fmt.Errorf("start scheduler latency sampler: %w", err)
	}
	r.stopSampler = sampler.Stop

	r.ledgerAdapter = rpcadapter.NewLedgerServiceAdapter(r.ledger)
	r.services = newRPCServiceGraphBuilder(r.ledgerAdapter, r.appConfig)
	if err := r.configureStandaloneNodeIdentity(); err != nil {
		return err
	}

	// Advisory-delete state (can_delete RPC). Available in both standalone and
	// consensus modes; gated by node_db advisory_delete and persisted under
	// database_path. Mirrors rippled's SHAMapStore advisory-delete state.
	if advisoryStore, asErr := shamapstore.New(
		r.appConfig.NodeDB.IsOnlineDeleteEnabled() && r.appConfig.NodeDB.IsAdvisoryDeleteEnabled(),
		r.appConfig.LocalStateDir(),
	); asErr != nil {
		if r.appConfig.NodeDB.IsOnlineDeleteEnabled() {
			return fmt.Errorf("load online-delete state: %w", asErr)
		}
		r.serverLog.Warn("Failed to load advisory-delete state", "err", asErr)
	} else {
		r.services.AdvisoryDeleteState = advisoryStore

		// Online-delete rotation: when node_db online_delete is set and the
		// node store can enumerate its keyspace, run a background job that
		// reclaims disk by deleting complete ledgers below the rotation
		// boundary. NewRotator returns nil when online_delete is off.
		if r.appConfig.NodeDB.IsOnlineDeleteEnabled() {
			if prunable, ok := r.nodeStore.(shamapstore.NodePruner); ok {
				var relPruner shamapstore.RelationalPruner
				if r.repo != nil {
					relPruner = relationaldb.NewLedgerPruner(r.repo, r.appConfig.NodeDB.DeleteBatch)
				}
				r.rotator = shamapstore.NewRotator(
					advisoryStore,
					prunable,
					relPruner,
					shamapstore.RotationConfig{
						DeleteInterval: uint32(r.appConfig.NodeDB.OnlineDelete),
						DeleteBatch:    r.appConfig.NodeDB.DeleteBatch,
						BackOff:        time.Duration(r.appConfig.NodeDB.BackOffMilliseconds) * time.Millisecond,
					},
					r.serverLog,
				)
				if err := r.rotator.ReconcileGenerationState(); err != nil {
					return fmt.Errorf("reconcile online-delete generation state: %w", err)
				}
				minimumOnline := r.rotator.MinimumOnline()
				if minimumOnline == 0 && r.repo != nil {
					minSeq, minErr := r.repo.Ledger().GetMinLedgerSeq(ctx)
					if minErr != nil {
						return fmt.Errorf("load online-delete minimum ledger: %w", minErr)
					}
					if minSeq != nil {
						minimumOnline = uint32(*minSeq)
						if err := r.rotator.SetMinimumOnlineFloor(minimumOnline); err != nil {
							return fmt.Errorf("persist online-delete minimum ledger: %w", err)
						}
					}
				}
				if minimumOnline > 0 {
					r.nodeFamily.SetMinimumLedgerSeq(minimumOnline)
				}
				r.rotator.SetStateRefresh(
					r.ledger.RefreshValidatedState,
					func(minimumOnline uint32) {
						r.ledger.AdvanceMinimumOnlineFloor(minimumOnline)
						r.nodeFamily.SetMinimumLedgerSeq(minimumOnline)
					},
					func() func() {
						r.ledger.InvalidateFastLoadCheckpointEligibility()
						finish := r.nodeFamily.BeginPrune()
						return func() {
							finish()
							r.ledger.RequestStateBaseRecertification()
						}
					},
				)
				r.rotator.SetRetentionGuard(r.ledger.BeginStateBaseRetentionChange)
				r.rotator.SetStateRetention(r.ledger.PrepareStateRetention)
				if err := context.Cause(ctx); err != nil {
					return err
				}
				r.rotator.Start()
				r.serverLog.Info("Online delete enabled",
					"online_delete", r.appConfig.NodeDB.OnlineDelete,
					"advisory_delete", r.appConfig.NodeDB.IsAdvisoryDeleteEnabled())
			} else {
				r.serverLog.Warn("online_delete configured but node store backend does not support pruning")
			}
		}
	}
	r.retentionFloor = func() uint32 {
		var floor uint32
		// Standalone ledgers start at genesis, below the network history bound.
		if !r.standalone {
			floor = uint32(r.appConfig.NodeDB.EarliestSeq)
		}
		if r.rotator != nil && r.rotator.MinimumOnline() > floor {
			floor = r.rotator.MinimumOnline()
		}
		return floor
	}
	if r.appConfig.NodeDB.EarliestSeq > 0 || r.rotator != nil {
		r.ledger.SetMinimumOnlineFunc(r.retentionFloor)
		r.ledger.AdvanceMinimumOnlineFloor(r.retentionFloor())
		if r.nodeFamily != nil {
			r.nodeFamily.SetMinimumLedgerSeq(r.retentionFloor())
		}
	}

	// TxQ metrics are available in both standalone and consensus modes,
	// so wire the server_info hook before the consensus branch.
	ledgerSvcRef := r.ledger
	r.services.TxQMetrics = func() types.TxQServerMetrics {
		m := ledgerSvcRef.TxQMetrics()
		return types.TxQServerMetrics{
			ReferenceFeeLevel:     m.ReferenceFeeLevel,
			MinProcessingFeeLevel: m.MinProcessingFeeLevel,
			OpenLedgerFeeLevel:    m.OpenLedgerFeeLevel,
		}
	}
	r.services.TxQFeeMetrics = func() types.TxQFeeMetrics {
		m := ledgerSvcRef.TxQMetrics()
		return types.TxQFeeMetrics{
			TxCount:               m.TxCount,
			TxQMaxSize:            m.TxQMaxSize,
			TxInLedger:            m.TxInLedger,
			TxPerLedger:           m.TxPerLedger,
			ReferenceFeeLevel:     m.ReferenceFeeLevel,
			MinProcessingFeeLevel: m.MinProcessingFeeLevel,
			MedFeeLevel:           m.MedFeeLevel,
			OpenLedgerFeeLevel:    m.OpenLedgerFeeLevel,
		}
	}
	r.services.QueueAccountTxs = func(account [20]byte) []types.QueuedTxInfo {
		return queuedTxInfos(ledgerSvcRef.QueueAccountTxs(account))
	}
	r.services.QueueAllTxs = func() []types.QueuedTxInfo {
		return queuedTxInfos(ledgerSvcRef.QueueAllTxs())
	}

	r.services.GetCounts = func() types.CountsResult {
		c := ledgerSvcRef.Counts()
		res := types.CountsResult{
			Standalone: c.Standalone,
			LocalTxs:   c.LocalTxs,
		}
		res.ObjectCounts = c.ObjectCounts
		if c.NodeStore != nil {
			res.NodeStore = &types.NodeStoreCounts{
				Reads:      c.NodeStore.Reads,
				FetchHits:  c.NodeStore.FetchHits,
				Writes:     c.NodeStore.Writes,
				ReadBytes:  c.NodeStore.ReadBytes,
				WriteBytes: c.NodeStore.WriteBytes,
			}
		}
		if c.FullBelow != nil {
			res.FullBelow = &types.FullBelowCounts{
				Size: c.FullBelow.Size, TargetSize: c.FullBelow.TargetSize,
				Hits: c.FullBelow.Hits, Misses: c.FullBelow.Misses,
				Inserts: c.FullBelow.Inserts, Evictions: c.FullBelow.Evictions,
				Sweeps: c.FullBelow.Sweeps,
			}
		}
		return res
	}

	// LoadFactorFees surfaces the local/net/cluster fee factors that
	// drive the admin-only human-mode load_factor_local / load_factor_net /
	// load_factor_cluster emissions (NetworkOPs.cpp:2887-2901). Net here
	// mirrors rippled's "remote" axis — LoadFeeTrack stores it under
	// remoteFee_. The closure re-reads on every server_info call so the
	// hook tracks live tracker state without rewiring.
	r.services.LoadFactorFees = func() types.LoadFactorFees {
		ft := ledgerSvcRef.FeeTrack()
		if ft == nil {
			base := uint32(256)
			return types.LoadFactorFees{Local: base, Net: base, Cluster: base}
		}
		return types.LoadFactorFees{
			Local:   ft.LocalFee(),
			Net:     ft.RemoteFee(),
			Cluster: ft.ClusterFee(),
		}
	}
	r.services.IsLoadedCluster = func() bool {
		ft := ledgerSvcRef.FeeTrack()
		return ft != nil && ft.IsLoadedCluster()
	}
	r.services.IsLoadedLocal = func() bool {
		ft := ledgerSvcRef.FeeTrack()
		return ft != nil && ft.IsLoadedLocal()
	}

	// Background ledger-integrity verification requires the same durable SHAMap
	// family used by the ledger service. A private in-memory fallback cannot
	// verify persisted ledger contents and would report misleading failures.
	if r.nodeFamily != nil {
		r.cleanerSource = &ledgerCleanerSource{svc: ledgerSvcRef, family: r.nodeFamily}
		r.cleaner = cleaner.New(r.cleanerSource, r.rootLogger)
		if err := context.Cause(ctx); err != nil {
			return err
		}
		r.cleaner.Start()

		cleanerRef := r.cleaner
		r.services.LedgerCleanerConfigure = func(p types.LedgerCleanerParams) types.LedgerCleanerStatus {
			return toCleanerStatus(cleanerRef.Clean(cleaner.Params{
				Ledger:     p.Ledger,
				MinLedger:  p.MinLedger,
				MaxLedger:  p.MaxLedger,
				Full:       p.Full,
				CheckNodes: p.CheckNodes,
				FixTxns:    p.FixTxns,
				Stop:       p.Stop,
			}))
		}
	}
	return nil
}

func (r *nodeRuntime) configureStandaloneNodeIdentity() error {
	if !r.standalone {
		return nil
	}
	dataDir := r.appConfig.LocalStateDir()
	if dataDir != "" {
		dataDir = filepath.Join(dataDir, "peers")
	}
	identity, err := peermanagement.LoadOrCreateIdentity(dataDir)
	if err != nil {
		return fmt.Errorf("load node identity: %w", err)
	}
	r.services.NodePublicKey = identity.EncodedPublicKey()
	return nil
}

func (r *nodeRuntime) configureConsensus() error {
	var routerReads routerStatus
	var relay *adaptor.TransactionRelay
	ctx := r.ctx
	if r.standalone {
		relay = adaptor.NewStandaloneTransactionRelay()
		r.resourceManager = resource.NewManager(nil, nil)
		r.ownsResourceManager = true
		genesisAddr, _ := r.ledger.GetGenesisAccount()
		r.serverLog.Info("Running in standalone mode",
			"genesisAccount", genesisAddr,
			"validatedLedger", r.ledger.GetValidatedLedgerIndex(),
			"openLedger", r.ledger.GetCurrentLedgerIndex(),
		)
	} else {
		c, err := r.newConsensus(ctx)
		if err != nil {
			return err
		}
		r.consensus = c
		if c.Router != nil {
			routerReads = c.Router
			relay = &c.Router.TransactionRelay
			r.stopLedgerServeMetrics = observability.SetLedgerServeMetrics(c.Router.LedgerServeMetrics)
		}
		r.resourceManager = c.Overlay.ResourceManager()
		r.bindConsensusMaintenance()

		bindConsensusStatus(r.services, c.Engine, c.Adaptor)
		bindPeerStatus(r.services, c.Overlay, routerReads)
		r.bindPeerControl(ctx, c.Overlay)
		bindValidatorStatus(r.services, c.Adaptor, c.StaticTrustedMasterKeys, c.ValidatorManifests, c.ValidatorList)
		r.serverLog.Info("Running in consensus mode",
			"validator", r.appConfig.IsValidator(),
			"peers", len(r.appConfig.IPs)+len(r.appConfig.IPsFixed),
		)
	}
	if relay != nil {
		r.ledger.SetTransactionRouter(relay)
		r.ledgerAdapter.SetTxBroadcaster(relay.RelaySubmittedTransaction)
		r.ledger.SetTxRelay(relay.RelayRecoveredTransaction)
	}
	r.stopTransactionIngressMetrics = observeTransactionIngress(r.ledger.OpenLedgerIngressMetrics, routerReads)
	return nil
}

func (r *nodeRuntime) bindRPC() error {
	if r.resourceManager == nil {
		r.resourceManager = resource.NewManager(nil, nil)
		r.ownsResourceManager = true
	}
	if r.services == nil {
		return errors.New("bind RPC: service graph builder is unavailable")
	}
	disabledRPCs := r.appConfig.DisabledPublicRPCNames()
	if err := rpc.ValidateDisabledPublicRPCs(disabledRPCs); err != nil {
		return fmt.Errorf("validate disabled public RPCs: %w", err)
	}
	r.services.ResourceBlacklist = r.resourceManager.BlacklistJSON
	var peerSource types.PeerSource
	if r.consensus != nil && r.consensus.Overlay != nil {
		peerSource = r.consensus.Overlay
	}
	manager := subscription.NewManagerWithLimit(r.appConfig.ResolvedMaxSubscriptionsPerConnection())
	r.services.Shutdown = r.shutdowner
	r.services.SubscriptionMetrics = manager.Metrics
	ledgerInfo := &ledgerInfoAdapter{}
	if r.ledger != nil {
		ledgerInfo.ledgerService = r.ledger
		if r.ledger.UseTxTables() && r.services.AccountHistorySubscriptions == nil {
			r.accountHistory = newAccountHistorySubscriptions(r.ledger, r.networkID, manager)
			r.services.AccountHistorySubscriptions = r.accountHistory
		}
	}
	graph, err := r.services.Build()
	if err != nil {
		return fmt.Errorf("build RPC service graph: %w", err)
	}
	r.serviceGraph = graph
	r.wirePeerHTTPProviders(graph, peerSource)
	urlSubscriptions := rpc.NewURLSubscriptionService(manager, graph, ledgerInfo)

	// Create HTTP JSON-RPC server. The dispatch timeout stays strictly below
	// the transport WriteTimeout (see httpWriteTimeout) so a timed-out request
	// can still serialize its error envelope.
	r.httpServer = rpc.NewServer(rpc.ServerOptions{
		Timeout:            rpcDispatchTimeout,
		Services:           graph,
		ResourceManager:    r.resourceManager,
		PeerSource:         peerSource,
		URLSubscriptions:   urlSubscriptions,
		DisabledPublicRPCs: disabledRPCs,
	})

	pingInterval := time.Duration(r.appConfig.WebsocketPingFrequency) * time.Second
	r.wsServer = rpc.NewWebSocketServer(rpc.WebSocketServerOptions{
		Timeout:             rpcDispatchTimeout,
		Services:            graph,
		ResourceManager:     r.resourceManager,
		PeerSource:          peerSource,
		PingInterval:        pingInterval,
		LedgerInfoProvider:  ledgerInfo,
		SubscriptionManager: manager,
		URLSubscriptions:    urlSubscriptions,
		DisabledPublicRPCs:  disabledRPCs,
	})

	r.publisher = rpc.NewPublisher(r.wsServer.SubscriptionManager())
	return nil
}

func (r *nodeRuntime) bindStreams() error {
	// Wire each WebSocket event source to its upstream publisher. Each call
	// mirrors a rippled pubXxx feed (NetworkOPs.cpp), so subscribed streams
	// receive the corresponding ledger and network events.
	if r.consensus != nil && r.consensus.Overlay != nil {
		// pubPeerStatus → peer_status (NetworkOPs.cpp:2514-2540).
		r.consensus.Overlay.SetPeerStatusPublisher(func(u peermanagement.PeerStatusUpdate) {
			r.publisher.PublishPeerStatus(&rpc.PeerStatusEvent{
				Type:           "peerStatusChange",
				Status:         u.Status,
				Action:         u.Action,
				Date:           u.Date,
				LedgerHash:     u.LedgerHash,
				LedgerIndex:    u.LedgerIndex,
				LedgerIndexMin: u.LedgerIndexMin,
				LedgerIndexMax: u.LedgerIndexMax,
			})
		})

		// pubManifest → manifests (NetworkOPs.cpp:2234-2261). One sink
		// installed on the cache, fed by every accepted manifest
		// regardless of source (overlay relay, startup, validator-list
		// aggregator, local-manifest emit).
		if r.consensus.ValidatorManifests != nil {
			r.consensus.ValidatorManifests.SubscribeAccepted(func(m *manifest.Manifest) {
				publishManifestIfSubscribed(r.publisher, m)
			})
		}

		// pubValidation + pubConsensus → validations / consensus
		// (NetworkOPs.cpp:2380-2510). One subscriber on the engine's
		// event bus, fanning the typed events out to the publisher.
		// The manifest cache feeds master_key resolution for
		// pubValidation (NetworkOPs.cpp:2434-2438).
		if r.consensus.Engine != nil {
			r.consensus.Engine.Subscribe(&rpcEventBridge{
				publisher: r.publisher,
				manifests: r.consensus.ValidatorManifests,
				networkID: r.networkID,
			})
		}
	}

	r.ledger.SetSubmittedTxCallback(func(ev service.SubmittedTxEvent) {
		r.publisher.PublishProposedTransaction(
			buildProposedTxEvent(ev),
			ev.AffectedAccounts,
		)
	})

	serverStatus := newServerStatusPublisher(r.serviceGraph, r.publisher)
	r.ledger.SetServerStatusCallback(serverStatus.publish)
	if feeTrack := r.ledger.FeeTrack(); feeTrack != nil {
		feeTrack.SetOnChange(func() {
			r.ledger.SignalServerStatus()
		})
	}
	if r.consensus != nil && r.consensus.Adaptor != nil {
		r.consensus.Adaptor.SetOnOperatingModeChange(func(mode consensus.OperatingMode) {
			r.ledger.SignalServerStatusPublication(serverStatus.modePublication(mode.String()))
		})
	}

	r.ledger.SetEventSink(service.EventSinkFunc(func(event *service.LedgerAcceptedEvent) error {
		if event == nil || event.LedgerInfo == nil {
			return nil
		}
		publications, bookTransactions, err := prepareAcceptedPublications(event, r.networkID)
		if err != nil {
			return err
		}

		// Drive online-delete rotation off the validated-ledger advance. The
		// callback fires from both the standalone accept path and the
		// consensus SetValidatedLedger path, so the rotator sees every
		// validated sequence. Notify never blocks.
		if r.rotator != nil {
			r.rotator.Notify(event.LedgerInfo.Sequence)
		}

		serverInfo := r.ledger.GetServerInfo()
		ledgerCloseEvent := buildLedgerCloseEvent(event, serverInfo)
		if ledgerCloseEvent == nil {
			return fmt.Errorf("accepted ledger event %d has no source ledger", event.LedgerInfo.Sequence)
		}
		r.publisher.PublishLedgerClosed(ledgerCloseEvent)

		// pubBookChanges → book_changes aggregate stream
		// (Subscribe.cpp:139-142 + NetworkOPs.cpp:3160-3174). Feed the
		// already-closed ledger view directly from the event so a slow
		// adapter store cannot drop the announce when the ledger isn't
		// yet visible to GetLedgerBySequence.
		bookView := newAcceptedLedgerView(*event.LedgerInfo)
		payload, err := handlers.ComputeBookChangesFromTransactionsStrict(bookView, bookTransactions)
		if err != nil {
			return fmt.Errorf("compute accepted ledger book changes: %w", err)
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal accepted ledger book changes: %w", err)
		}
		r.wsServer.SubscriptionManager().BroadcastToStream(types.SubBookChanges, data)

		if r.accountHistory != nil {
			r.accountHistory.startPending(event.Ledger)
		}
		for i, publication := range publications {
			r.publisher.PublishTransactionWithBooks(publication.event, publication.projection.affectedAccounts, acceptedOrderBookPairs(publication))
			if r.accountHistory != nil {
				r.accountHistory.publish(publication, i == len(publications)-1)
			}
		}

		serverStatus.publish(nil)

		r.wsServer.UpdatePathFindSessions(func() (types.LedgerStateView, error) {
			return r.serviceGraph.LedgerViews().GetClosedLedgerView()
		})

		r.serverLog.Debug("Broadcasted ledger",
			"sequence", event.LedgerInfo.Sequence,
			"txs", len(event.TransactionResults),
		)
		return nil
	}))
	return nil
}

func (r *nodeRuntime) configureWatchdog() error {
	if r.standalone || !r.appConfig.Watchdog.IsEnabled() {
		return nil
	}
	warn, fatal, abort, err := r.appConfig.Watchdog.Thresholds()
	if err != nil {
		return fmt.Errorf("configure watchdog: %w", err)
	}
	wd, err := watchdog.New(warn, fatal, abort, nil)
	if err != nil {
		return fmt.Errorf("configure watchdog: %w", err)
	}
	if r.consensus == nil || r.consensus.Engine == nil {
		return errors.New("configure watchdog: consensus heartbeat is unavailable")
	}
	target, ok := r.consensus.Engine.(stallPinger)
	if !ok {
		return fmt.Errorf("configure watchdog: consensus engine %T does not support stall heartbeats", r.consensus.Engine)
	}
	registration, err := wd.Register("consensus")
	if err != nil {
		return fmt.Errorf("configure watchdog: %w", err)
	}
	target.SetStallPing(registration.Ping)
	r.watchdog = wd
	r.stopWatchdog = func() {
		target.SetStallPing(nil)
		registration.Close()
		wd.Stop()
	}
	return nil
}

func (r *nodeRuntime) bindTransports() error {
	ctx := r.ctx

	if err := context.Cause(ctx); err != nil {
		return err
	}
	transports, err := bindRPCTransports(
		ctx,
		r.serverLog,
		r.appConfig,
		r.httpServer,
		r.wsServer,
		r.ledger,
		r.resourceManager,
		systemListen,
	)
	r.transports = transports
	if err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return nil
}

func (r *nodeRuntime) start() error {
	ctx := r.ctx
	if r.ownsResourceManager {
		r.resourceManager.Start()
	}
	if r.consensus != nil {
		if err := r.consensus.Start(ctx); err != nil {
			return fmt.Errorf("start consensus components: %w", err)
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := r.transports.serve(r.serverLog); err != nil {
		return err
	}
	if r.transports.grpc != nil {
		r.serverLog.Info("gRPC server started", "name", r.transports.grpc.name, "addr", r.transports.grpc.address)
	}

	if r.watchdog != nil {
		if err := r.watchdog.Start(ctx); err != nil {
			return fmt.Errorf("start watchdog: %w", err)
		}
	}
	r.startLoadManager()
	return nil
}

func (r *nodeRuntime) wait() error {
	ctx := r.ctx
	var componentErrCh <-chan error
	if r.consensus != nil {
		componentErrCh = r.consensus.Errors()
	}
	if r.options.Ready != nil {
		r.options.Ready()
	}
	return waitForShutdown(
		ctx,
		r.serverLog,
		r.options.Reload,
		r.shutdownCh,
		r.transports.errors,
		componentErrCh,
		r.ledger.Errors(),
		r.consensus,
		r.configPath,
	)
}

func (r *nodeRuntime) stopRuntime() {
	if r.stopLoadManager != nil {
		r.stopLoadManager()
	}
	if r.stopWatchdog != nil {
		r.stopWatchdog()
	}
	if r.stopSampler != nil {
		r.stopSampler()
	}
	r.cancel(nil)
	if r.options.Stopping != nil {
		r.options.Stopping()
	}
}

const (
	nodeShutdownNonCheckpointGrace = time.Minute
	transportShutdownGrace         = 5 * time.Second
	producerShutdownGrace          = 5 * time.Second
	serviceShutdownGrace           = 10 * time.Second
	storeShutdownGrace             = 5 * time.Second
)

func (r *nodeRuntime) shutdown() error {
	return r.shutdownWithin(nodeShutdownTimeoutFor(r.appConfig.ResolvedCheckpointShutdownGrace()))
}

func nodeShutdownTimeoutFor(checkpointGrace time.Duration) time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	if checkpointGrace > maxDuration-nodeShutdownNonCheckpointGrace {
		return maxDuration
	}
	return checkpointGrace + nodeShutdownNonCheckpointGrace
}

func (r *nodeRuntime) shutdownWithin(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var errs []error

	transportsStopped, err := shutdownTransports(ctx, r.transports, r.wsServer, r.serverLog)
	if err != nil {
		errs = append(errs, err)
	}
	if !transportsStopped {
		errs = append(errs, errors.New("shutdown incomplete: dependencies left running because transport handlers did not stop"))
		return errors.Join(errs...)
	}
	if r.consensus != nil && r.consensus.Router != nil {
		legacy, replay := r.consensus.Router.StopAcquisitions()
		if legacy > 0 || replay > 0 {
			r.serverLog.Info("Ledger acquisitions drained before producer shutdown",
				"legacy_in_flight_at_stop", legacy,
				"replay_in_flight_at_stop", replay,
			)
		}
	}

	producersStopped := true
	// Release verification snapshots before waiting for a queued rotation.
	if r.ledger != nil {
		completed, err := runShutdownPhase(ctx, "stop state base re-certification", func() error {
			r.ledger.StopStateBaseRecertification()
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
		if !completed {
			return errors.Join(append(errs, errors.New("shutdown incomplete: stores left open because state base re-certification did not stop"))...)
		}
	}
	// Storage-backed producers can be finishing a cold read when canceled.
	// Let them drain within the overall shutdown budget; the old five-second
	// cap could abandon a producer just before it stopped, skipping the durable
	// checkpoint even with a generous configured checkpoint grace.
	if r.rotator != nil {
		completed, err := runShutdownPhase(ctx, "stop online delete rotator", func() error {
			r.rotator.Stop()
			return nil
		})
		producersStopped = producersStopped && completed
		if err != nil {
			errs = append(errs, err)
		} else {
			r.serverLog.Info("Online delete rotator stopped")
		}
	}
	if r.cleaner != nil {
		completed, err := runShutdownPhase(ctx, "stop ledger cleaner", func() error {
			r.cleaner.Stop()
			return nil
		})
		producersStopped = producersStopped && completed
		if err != nil {
			errs = append(errs, err)
		} else {
			r.serverLog.Info("Ledger cleaner stopped")
		}
	}
	if r.peerConnectScheduler != nil {
		completed, err := runShutdownPhaseWithin(ctx, producerShutdownGrace, "stop peer connect scheduler", func() error {
			r.peerConnectScheduler.Close()
			return nil
		})
		producersStopped = producersStopped && completed
		if err != nil {
			errs = append(errs, err)
		} else {
			r.serverLog.Info("Peer connect scheduler stopped")
		}
		if !completed {
			errs = append(errs, errors.New("shutdown incomplete: consensus left running because peer connect scheduler did not stop"))
			return errors.Join(errs...)
		}
	}
	if r.consensus != nil {
		completed, err := runShutdownPhase(ctx, "stop consensus components", r.consensus.Stop)
		producersStopped = producersStopped && completed
		if err != nil {
			errs = append(errs, err)
			if completed && r.consensus.Archive != nil {
				archiveCtx, cancelArchive := context.WithTimeout(context.Background(), producerShutdownGrace)
				terminalErr := r.consensus.Archive.Close(archiveCtx)
				cancelArchive()
				if terminalErr != nil && !errors.Is(err, terminalErr) {
					errs = append(errs, fmt.Errorf("close validation archive: %w", terminalErr))
					r.serverLog.Warn("Validation archive terminal shutdown failed", "err", terminalErr)
				}
			}
		}
		if r.consensus.Archive != nil {
			health := r.consensus.Archive.Health()
			if !health.Healthy {
				r.serverLog.Warn("Validation archive unhealthy at shutdown",
					"enqueued", health.Enqueued,
					"overload_dropped", health.OverloadDropped,
					"closed_dropped", health.ClosedDropped,
					"malformed_dropped", health.MalformedDropped,
					"persistence_dropped", health.PersistenceDropped,
					"write_failures", health.WriteFailures,
					"retention_failures", health.RetentionFailures,
					"last_error", health.LastError,
				)
			}
		}
		if completed {
			r.serverLog.Info("Consensus components stopped")
		}
	}
	if r.ownsResourceManager && r.resourceManager != nil {
		r.resourceManager.Stop()
		r.serverLog.Info("Resource manager stopped")
	}

	if !producersStopped {
		errs = append(errs, errors.New("shutdown incomplete: stores left open because producers did not stop"))
		return errors.Join(errs...)
	}

	serviceStopped := true
	if r.ledger != nil {
		completed, err := runShutdownPhase(ctx, "stop ledger service", func() error {
			r.ledger.Stop()
			return nil
		})
		serviceStopped = completed
		if err != nil {
			errs = append(errs, err)
		} else {
			r.serverLog.Info("Ledger service persistence drained")
		}
	}
	if !serviceStopped {
		errs = append(errs, errors.New("shutdown incomplete: stores left open because ledger service did not stop"))
		return errors.Join(errs...)
	}
	if r.consensus != nil && r.consensus.Router != nil && !r.consensus.Router.CloseAcquisitionMemoryBudget() {
		errs = append(errs, errors.New("shutdown incomplete: acquisition memory owners did not drain"))
	}

	prepareCheckpoint := r.prepareFastLoadCheckpoint
	if prepareCheckpoint == nil && r.ledger != nil {
		prepareCheckpoint = r.ledger.PrepareFastLoadCheckpoint
	}
	if len(errs) == 0 && prepareCheckpoint != nil {
		// Proof collection performs uncached random reads over the shallow
		// SHAMap frontier. On a cold or busy store it can legitimately take
		// longer than the small timeout used to close an already-flushed DB.
		checkpointGrace := r.appConfig.ResolvedCheckpointShutdownGrace()
		checkpointCtx, cancelCheckpoint := context.WithTimeout(ctx, checkpointGrace)
		checkpointDeadline, _ := checkpointCtx.Deadline()
		r.serverLog.Info("Fast-load checkpoint preparation started",
			"grace", checkpointGrace.String(),
			"deadline", checkpointDeadline,
		)
		var prepared bool
		completed, err := runShutdownPhase(checkpointCtx, "prepare fast-load checkpoint", func() error {
			var prepareErr error
			prepared, prepareErr = prepareCheckpoint(checkpointCtx)
			return prepareErr
		})
		cancelCheckpoint()
		if err != nil {
			errs = append(errs, err)
			message := "Fast-load checkpoint preparation failed"
			if errors.Is(err, context.DeadlineExceeded) {
				message = "Fast-load checkpoint preparation expired"
			}
			r.serverLog.Warn(message,
				"grace", checkpointGrace.String(),
				"deadline", checkpointDeadline,
				"err", err,
			)
		}
		if !completed {
			errs = append(errs, errors.New("shutdown incomplete: stores left open because fast-load checkpoint preparation did not stop"))
			return errors.Join(errs...)
		}
		if err == nil {
			if prepared {
				r.serverLog.Info("Fast-load checkpoint preparation complete", "prepared", true)
			} else {
				r.serverLog.Info("Fast-load checkpoint preparation skipped", "prepared", false)
			}
		}
	}

	if r.nodeFamily != nil {
		r.nodeFamily.FullBelowCache().Close()
		r.nodeFamily.SHAMapCleanResidency().Close()
	}
	if r.nodeStore != nil {
		_, err := runShutdownPhaseWithin(ctx, storeShutdownGrace, "close node store", func() error {
			err := r.nodeStore.Close()
			if r.memory != nil && r.memory.releaseStorage != nil {
				r.memory.releaseStorage()
			}
			return err
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	if r.repo != nil {
		_, err := runShutdownPhaseWithin(ctx, storeShutdownGrace, "close relational database", r.repo.Close)
		if err != nil {
			errs = append(errs, err)
		}
	}

	shutdownErr := errors.Join(errs...)
	if shutdownErr != nil {
		r.serverLog.Warn("Shutdown completed with errors", "err", shutdownErr)
	} else {
		r.serverLog.Info("Shutdown complete")
	}
	return shutdownErr
}

func runShutdownPhase(ctx context.Context, name string, stop func() error) (bool, error) {
	if err := context.Cause(ctx); err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	result := make(chan error, 1)
	go func() { result <- stop() }()
	select {
	case err := <-result:
		if err != nil {
			return true, fmt.Errorf("%s: %w", name, err)
		}
		return true, nil
	case <-ctx.Done():
		return false, fmt.Errorf("%s: %w", name, context.Cause(ctx))
	}
}

func runShutdownPhaseWithin(
	ctx context.Context,
	timeout time.Duration,
	name string,
	stop func() error,
) (bool, error) {
	phaseCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return runShutdownPhase(phaseCtx, name, stop)
}

func shutdownTransports(
	ctx context.Context,
	transports *boundRPCTransports,
	wsServer *rpc.WebSocketServer,
	logger xrpllog.Logger,
) (bool, error) {
	var errs []error
	var servers []*http.Server
	if transports != nil {
		transports.stopRequests()
		for _, bound := range transports.http {
			servers = append(servers, bound.server)
		}
		for _, bound := range transports.ws {
			servers = append(servers, bound.server)
		}
	}

	type shutdownResult struct {
		name string
		err  error
	}
	graceCtx, cancelGrace := context.WithTimeout(ctx, transportShutdownGrace)
	defer cancelGrace()

	resultCount := len(servers)
	if wsServer != nil {
		resultCount++
	}
	if transports != nil && transports.grpc != nil {
		resultCount++
	}
	results := make(chan shutdownResult, resultCount)
	for _, server := range servers {
		go func() {
			results <- shutdownResult{
				name: "drain HTTP server " + server.Addr,
				err:  server.Shutdown(graceCtx),
			}
		}()
	}
	if wsServer != nil {
		go func() {
			results <- shutdownResult{name: "close WebSocket sessions", err: wsServer.Close(graceCtx)}
		}()
	}
	if transports != nil && transports.grpc != nil {
		logger.Info("Draining gRPC connections...")
		go func() {
			transports.grpc.server.GracefulStop()
			results <- shutdownResult{name: "drain gRPC server"}
		}()
	}

	graceful := true
	for remaining := resultCount; remaining > 0; remaining-- {
		select {
		case result := <-results:
			if result.err != nil {
				graceful = false
				errs = append(errs, fmt.Errorf("%s: %w", result.name, result.err))
			}
		case <-graceCtx.Done():
			graceful = false
			errs = append(errs, fmt.Errorf("drain transports: %w", context.Cause(graceCtx)))
			remaining = 0
		}
	}

	if !graceful {
		for _, server := range servers {
			if err := server.Close(); err != nil {
				errs = append(errs, fmt.Errorf("force close HTTP server %s: %w", server.Addr, err))
			}
		}
		if transports != nil && transports.grpc != nil {
			transports.grpc.server.Stop()
		}
	}
	if transports != nil {
		if err := transports.closeListeners(); err != nil {
			errs = append(errs, fmt.Errorf("close transport listeners: %w", err))
		}
	}

	type joinResult struct {
		name string
		err  error
	}
	joinCount := 0
	joined := make(chan joinResult, 3)
	joinCtx, cancelJoin := context.WithTimeout(ctx, transportShutdownGrace)
	defer cancelJoin()
	if transports != nil {
		joinCount += 2
		go func() {
			transports.wait()
			joined <- joinResult{name: "join transport servers"}
		}()
		go func() {
			transports.waitRequests()
			joined <- joinResult{name: "join transport handlers"}
		}()
	}
	if wsServer != nil {
		joinCount++
		go func() {
			joined <- joinResult{name: "join WebSocket sessions", err: wsServer.Close(joinCtx)}
		}()
	}
	complete := true
	for remaining := joinCount; remaining > 0; remaining-- {
		select {
		case result := <-joined:
			if result.err != nil {
				complete = false
				errs = append(errs, fmt.Errorf("%s: %w", result.name, result.err))
			}
		case <-joinCtx.Done():
			complete = false
			errs = append(errs, fmt.Errorf("join transports: %w", context.Cause(joinCtx)))
			remaining = 0
		}
	}
	return complete, errors.Join(errs...)
}
