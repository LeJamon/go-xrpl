package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Config represents the complete goxrpl configuration.
// This mirrors the structure of rippled.cfg
type Config struct {
	// 1. Server section
	Server ServerConfig `toml:"server" mapstructure:"server"`

	// Port configurations (dynamic based on server.ports)
	Ports map[string]PortConfig `toml:"-" mapstructure:"-"`

	// 2. Peer Protocol
	Compression     bool     `toml:"compression" mapstructure:"compression"`
	IPs             []string `toml:"ips" mapstructure:"ips"`
	IPsFixed        []string `toml:"ips_fixed" mapstructure:"ips_fixed"`
	PeerPrivate     int      `toml:"peer_private" mapstructure:"peer_private"`
	PeersMax        int      `toml:"peers_max" mapstructure:"peers_max"`
	ClusterNodes    []string `toml:"cluster_nodes" mapstructure:"cluster_nodes"`
	MaxTransactions int      `toml:"max_transactions" mapstructure:"max_transactions"` // 0 = use default (250)
	// FeeDefault is the legacy reference-fee override applied after [voting].
	FeeDefault       *int                    `toml:"fee_default" mapstructure:"fee_default"`
	Overlay          OverlayConfig           `toml:"overlay" mapstructure:"overlay"`
	Crawl            CrawlConfig             `toml:"crawl" mapstructure:"crawl"`
	VL               ValidatorListHTTPConfig `toml:"vl" mapstructure:"vl"`
	TransactionQueue TransactionQueueConfig  `toml:"transaction_queue" mapstructure:"transaction_queue"`
	Acquisition      AcquisitionConfig       `toml:"acquisition" mapstructure:"acquisition"`
	Resources        ResourcesConfig         `toml:"resources" mapstructure:"resources"`

	// 3. Ripple Protocol
	RelayProposals   string        `toml:"relay_proposals" mapstructure:"relay_proposals"`     // optional; "" = default ("trusted")
	RelayValidations string        `toml:"relay_validations" mapstructure:"relay_validations"` // optional; "" = default ("all")
	LedgerHistory    LedgerHistory `toml:"ledger_history" mapstructure:"ledger_history"`       // integer, "full", or "none"; absent = 256
	Backfill         *bool         `toml:"backfill" mapstructure:"backfill"`                   // acquire missing historical ledgers; absent = true
	LedgerCacheSize  *int          `toml:"ledger_cache_size" mapstructure:"ledger_cache_size"` // in-memory ledger and persisted lookup caches; absent = 256
	FetchDepth       FetchDepth    `toml:"fetch_depth" mapstructure:"fetch_depth"`             // integer, "full", or "none"; absent = "full"; values < 10 are raised to 10
	ValidationSeed   string        `toml:"validation_seed" mapstructure:"validation_seed"`
	ValidatorToken   string        `toml:"validator_token" mapstructure:"validator_token"`
	ValidatorsFile   string        `toml:"validators_file" mapstructure:"validators_file"`
	NetworkID        NetworkID     `toml:"network_id" mapstructure:"network_id"` // integer or named string ("main", "testnet", "devnet")
	LedgerReplay     int           `toml:"ledger_replay" mapstructure:"ledger_replay"`

	// 6. Database
	NodeDB            NodeDBConfig            `toml:"node_db" mapstructure:"node_db"`
	DatabasePath      string                  `toml:"database_path" mapstructure:"database_path"`
	SQLite            SQLiteConfig            `toml:"sqlite" mapstructure:"sqlite"`
	ValidationArchive ValidationArchiveConfig `toml:"validation_archive" mapstructure:"validation_archive"`

	// 7. Diagnostics
	DebugLogfile string         `toml:"debug_logfile" mapstructure:"debug_logfile"`
	Logging      LoggingConfig  `toml:"logging" mapstructure:"logging"`
	Watchdog     WatchdogConfig `toml:"watchdog" mapstructure:"watchdog"`

	// 8. Voting
	Voting VotingConfig `toml:"voting" mapstructure:"voting"`

	// Amendments holds the operator's amendment voting preferences.
	Amendments AmendmentsConfig `toml:"amendments" mapstructure:"amendments"`

	// 9. Misc Settings
	NodeSize      string `toml:"node_size" mapstructure:"node_size"` // optional; "" = default ("medium")
	SweepInterval *int   `toml:"sweep_interval" mapstructure:"sweep_interval"`
	BetaRPCAPI    int    `toml:"beta_rpc_api" mapstructure:"beta_rpc_api"`
	// PathSearchMax is a pointer so an explicit zero remains distinct from
	// the absent default.
	PathSearchMax  *int `toml:"path_search_max" mapstructure:"path_search_max"`
	SigningSupport bool `toml:"signing_support" mapstructure:"signing_support"`

	// OperatorRPCs opts into additional admin-only methods by name.
	OperatorRPCs []string `toml:"operator_rpcs" mapstructure:"operator_rpcs"`
	// DisabledPublicRPCs contains public RPC method names disabled for
	// non-admin callers. The TOML form is a [disabled_public_rpcs] table whose
	// keys are method names; the values are intentionally ignored by callers.
	DisabledPublicRPCs map[string]bool `toml:"disabled_public_rpcs" mapstructure:"disabled_public_rpcs"`
	// MaxSubscriptionsPerConnection overrides the shared subscription cap. A
	// nil value selects the rippled default.
	MaxSubscriptionsPerConnection *int `toml:"max_subscriptions_per_connection" mapstructure:"max_subscriptions_per_connection"`
	// LocalLoadFeeUpdates controls whether the load manager updates the local
	// fee between ledger closes. An absent value preserves the enabled default.
	LocalLoadFeeUpdates *bool `toml:"local_load_fee_updates" mapstructure:"local_load_fee_updates"`

	// WebsocketPingFrequency is the keepalive ping cadence in seconds for
	// WebSocket clients. 0 = use the built-in default (30 seconds).
	WebsocketPingFrequency int    `toml:"websocket_ping_frequency" mapstructure:"websocket_ping_frequency"`
	ServerDomain           string `toml:"server_domain" mapstructure:"server_domain"`

	// Genesis file path (JSON format)
	// If empty, uses built-in default genesis configuration
	GenesisFile               string `toml:"genesis_file" mapstructure:"genesis_file"`
	GenesisAmendmentsDisabled bool   `toml:"genesis_amendments_disabled" mapstructure:"genesis_amendments_disabled"`

	// Validators configuration (loaded from separate file)
	Validators ValidatorsConfig `toml:"-" mapstructure:"-"`
}

const defaultMaxSubscriptionsPerConnection = 100_000

// ResolvedMaxSubscriptionsPerConnection returns the effective per-connection
// subscription cap.
func (c *Config) ResolvedMaxSubscriptionsPerConnection() int {
	if c == nil || c.MaxSubscriptionsPerConnection == nil {
		return defaultMaxSubscriptionsPerConnection
	}
	return *c.MaxSubscriptionsPerConnection
}

// LocalLoadFeeUpdatesEnabled reports whether the load manager should update
// its local fee between ledger closes. The default matches rippled.
func (c *Config) LocalLoadFeeUpdatesEnabled() bool {
	if c == nil || c.LocalLoadFeeUpdates == nil {
		return true
	}
	return *c.LocalLoadFeeUpdates
}

// DisabledPublicRPCNames returns the entries from the disabled RPC table in
// deterministic order for transport construction and validation. The values
// are ignored: the presence of a method name disables it, matching rippled's
// line-oriented configuration section.
func (c *Config) DisabledPublicRPCNames() []string {
	if c == nil || len(c.DisabledPublicRPCs) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.DisabledPublicRPCs))
	for name := range c.DisabledPublicRPCs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Paths holds the paths to configuration files
type Paths struct {
	Main           string // Path to main config file (goxrpl.toml)
	Validators     string // Path to validators file (validators.toml)
	SkipValidators bool   // Ignore trusted-validator configuration in standalone mode
}

// LocalStateDir returns a filesystem directory for node-local state.
func (c *Config) LocalStateDir() string {
	if c.DatabasePath != "" &&
		!strings.HasPrefix(c.DatabasePath, "postgres://") &&
		!strings.HasPrefix(c.DatabasePath, "postgresql://") {
		return c.DatabasePath
	}
	if c.NodeDB.Path == "" {
		return ""
	}
	return filepath.Dir(filepath.Clean(c.NodeDB.Path))
}

// ResolvedCheckpointShutdownGrace returns the configured checkpoint grace or its default.
func (c *Config) ResolvedCheckpointShutdownGrace() time.Duration {
	if c == nil || c.Server.CheckpointShutdownGrace == nil {
		return defaultCheckpointShutdownGrace
	}
	return *c.Server.CheckpointShutdownGrace
}

// networkIDByName maps rippled's named network aliases to their canonical
// IDs. The names are case-sensitive, matching rippled's operator==
// comparison (Config.cpp:525-530).
var networkIDByName = map[string]int{
	"main":    0,
	"testnet": 1,
	"devnet":  2,
}

// ResolvedNetworkID returns the network ID as an integer.
// String network names ("main", "testnet", "devnet") are mapped to their
// canonical IDs (0, 1, 2).
func (c *Config) ResolvedNetworkID() (int, error) {
	if !c.NetworkID.Set {
		return 0, fmt.Errorf("network_id is required but not set")
	}
	if c.NetworkID.Name == "" {
		return c.NetworkID.ID, nil
	}
	id, ok := networkIDByName[c.NetworkID.Name]
	if !ok {
		// Unreachable for decoder-produced values; kept for hand-built configs.
		return 0, fmt.Errorf("unknown network name: %s", c.NetworkID.Name)
	}
	return id, nil
}

// defaultLedgerHistory mirrors rippled's LEDGER_HISTORY default (Config.h).
const defaultLedgerHistory = 256

// Ledger cache bounds preserve the existing default and use rippled's largest
// node-size cache target as the safety ceiling.
const (
	MinLedgerCacheSize     = 1
	DefaultLedgerCacheSize = 256
	MaxLedgerCacheSize     = 384
)

// ResolvedLedgerHistory returns the configured ledger history as an integer.
// "full" maps to math.MaxInt32 (matching rippled's uint32 max sentinel)
// so that downstream comparisons such as the online_delete cross-check
// fire the same way they do in rippled. When the key is absent the
// rippled default of 256 applies.
func (c *Config) ResolvedLedgerHistory() int {
	if !c.LedgerHistory.Set {
		return defaultLedgerHistory
	}
	return c.LedgerHistory.Value()
}

// ResolvedBackfill preserves history acquisition unless explicitly disabled.
func (c *Config) ResolvedBackfill() bool {
	return c.Backfill == nil || *c.Backfill
}

// GetLedgerHistoryUint32 preserves the full protocol range for "full".
func (c *Config) GetLedgerHistoryUint32() uint32 {
	if c.LedgerHistory.Full {
		return ^uint32(0)
	}
	return uint32(c.ResolvedLedgerHistory())
}

// ResolvedLedgerCacheSize returns the configured size or DefaultLedgerCacheSize when unset.
func (c *Config) ResolvedLedgerCacheSize() int {
	if c.LedgerCacheSize == nil {
		return DefaultLedgerCacheSize
	}
	return *c.LedgerCacheSize
}

// defaultFetchDepth mirrors rippled's FETCH_DEPTH default (Config.h): the
// unset value is 1e9, distinct from the "full" keyword which maps to the
// uint32 max. Both are effectively unlimited for normal histories, but the
// protocol-width accessor preserves the distinction.
const defaultFetchDepth = 1000000000

// ResolvedFetchDepth returns the configured fetch depth as an integer.
// "full" maps to math.MaxInt32, and any explicit count below 10 is
// raised to 10 to mirror rippled's hard floor (Config.cpp:671-672).
// When the key is absent the rippled default of 1e9 applies.
func (c *Config) ResolvedFetchDepth() int {
	if !c.FetchDepth.Set {
		return defaultFetchDepth
	}
	return c.FetchDepth.Value()
}

// GetFetchDepthUint32 returns the protocol-width fetch depth. Unlike the
// legacy int accessor, "full" covers the entire uint32 ledger sequence space.
func (c *Config) GetFetchDepthUint32() uint32 {
	if !c.FetchDepth.Set {
		return defaultFetchDepth
	}
	if c.FetchDepth.Full {
		return ^uint32(0)
	}
	return uint32(c.FetchDepth.Count)
}

// IsValidator returns true if this node is configured as a validator
func (c *Config) IsValidator() bool {
	return c.ValidationSeed != "" || c.ValidatorToken != ""
}

const defaultPathSearchMax = 3

// ResolvedPathSearchMax returns the startup path-search limit. Validators
// disable pathfinding unless the operator explicitly configures a limit.
func (c *Config) ResolvedPathSearchMax() int {
	if c.PathSearchMax != nil {
		return *c.PathSearchMax
	}
	if c.IsValidator() {
		return 0
	}
	return defaultPathSearchMax
}

// PeerPort returns the port configured for peer protocol
func (c *Config) PeerPort() (string, PortConfig, bool) {
	for name, port := range c.Ports {
		if strings.Contains(port.Protocol, "peer") {
			return name, port, true
		}
	}
	return "", PortConfig{}, false
}

// GRPCPort returns the port configured for the gRPC protocol, if any.
// gRPC is disabled by default: absent a [port_grpc] section the third
// return value is false and no listener is started, matching rippled
// (GRPCServer.cpp only serves when [port_grpc] exists with ip + port).
func (c *Config) GRPCPort() (string, PortConfig, bool) {
	for name, port := range c.Ports {
		if port.HasGRPC() {
			return name, port, true
		}
	}
	return "", PortConfig{}, false
}

// HTTPPorts returns all ports that support HTTP/HTTPS protocols
func (c *Config) HTTPPorts() map[string]PortConfig {
	httpPorts := make(map[string]PortConfig)
	for name, port := range c.Ports {
		if strings.Contains(port.Protocol, "http") {
			httpPorts[name] = port
		}
	}
	return httpPorts
}

// WebSocketPorts returns all ports that support WebSocket protocols
func (c *Config) WebSocketPorts() map[string]PortConfig {
	wsPorts := make(map[string]PortConfig)
	for name, port := range c.Ports {
		if strings.Contains(port.Protocol, "ws") {
			wsPorts[name] = port
		}
	}
	return wsPorts
}
