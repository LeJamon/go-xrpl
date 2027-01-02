package adaptor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	validatorlist "github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func overlayConfigFrom(appCfg *config.Config) peermanagement.Config {
	cfg := peermanagement.DefaultConfig()
	for _, opt := range OverlayOptionsFromConfig(appCfg) {
		opt(&cfg)
	}
	return cfg
}

func TestOverlayOptionsFromConfig(t *testing.T) {
	trusted, untrusted := 700, 400
	tests := []struct {
		name   string
		appCfg *config.Config
		check  func(t *testing.T, cfg peermanagement.Config)
	}{
		{
			name: "cluster nodes",
			appCfg: &config.Config{ClusterNodes: []string{
				"n9MDGCfimuyCmKXUAMcR12rv39PE6PY5YfFpNs75ZjtY3UWt31td primary",
				"nHU75pVH2Tak7adBWNP3H2CU3wcUtSgf45sKrd1uGyFyRcTozXNm",
			}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.Equal(t, []string{
					"n9MDGCfimuyCmKXUAMcR12rv39PE6PY5YfFpNs75ZjtY3UWt31td primary",
					"nHU75pVH2Tak7adBWNP3H2CU3wcUtSgf45sKrd1uGyFyRcTozXNm",
				}, cfg.ClusterNodes)
			},
		},
		{
			name:   "tracking timeouts",
			appCfg: &config.Config{Overlay: config.OverlayConfig{MaxUnknownTime: 900, MaxDivergedTime: 120}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.Equal(t, 15*time.Minute, cfg.MaxUnknownTime)
				assert.Equal(t, 2*time.Minute, cfg.MaxDivergedTime)
			},
		},
		{
			name:   "omitted tracking timeouts",
			appCfg: &config.Config{},
			check: func(t *testing.T, cfg peermanagement.Config) {
				require.NoError(t, cfg.Validate())
				assert.Equal(t, 10*time.Minute, cfg.MaxUnknownTime)
				assert.Equal(t, 5*time.Minute, cfg.MaxDivergedTime)
			},
		},
		{
			name: "server domain and public IP",
			appCfg: &config.Config{
				ServerDomain: "example.com",
				Overlay:      config.OverlayConfig{PublicIP: "203.0.113.7"},
			},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.Equal(t, "example.com", cfg.ServerDomain)
				assert.Equal(t, "203.0.113.7", cfg.PublicIP.String())
			},
		},
		{
			name:   "unset cluster, domain and IP emit no option",
			appCfg: &config.Config{},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.Empty(t, cfg.ClusterNodes)
				assert.Empty(t, cfg.ServerDomain)
				assert.Nil(t, cfg.PublicIP)
			},
		},
		{
			name:   "network ID",
			appCfg: &config.Config{NetworkID: config.NetworkID{Set: true, ID: 1}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.Equal(t, uint32(1), cfg.NetworkID)
			},
		},
		{
			name: "peer port",
			appCfg: &config.Config{Ports: map[string]config.PortConfig{
				"peer": {Port: 51235, IP: "0.0.0.0", Protocol: "peer", SSLCiphers: "DHE-RSA-AES128-GCM-SHA256"},
			}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.Contains(t, cfg.ListenAddr, "51235")
				assert.Equal(t, "DHE-RSA-AES128-GCM-SHA256", cfg.SSLCiphers)
			},
		},
		{
			name: "bootstrap and fixed peers",
			appCfg: &config.Config{
				IPs:      []string{"r.ripple.com 51235"},
				IPsFixed: []string{"alt.ripple.com 51235"},
			},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.Contains(t, cfg.BootstrapPeers, "r.ripple.com:51235")
				assert.Contains(t, cfg.FixedPeers, "alt.ripple.com:51235")
			},
		},
		{
			name:   "ledger replay and max transactions",
			appCfg: &config.Config{LedgerReplay: 1, MaxTransactions: 500},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.True(t, cfg.EnableLedgerReplay)
				assert.Equal(t, 500, cfg.MaxTransactions)
			},
		},
		{
			name: "manifest payload",
			appCfg: &config.Config{Overlay: config.OverlayConfig{
				MaxTrustedCount:   &trusted,
				MaxUntrustedCount: &untrusted,
			}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				want := peermanagement.MaximumManifestsMessageSize(trusted, untrusted)
				assert.Equal(t, uint32(want), cfg.MaxManifestPayload)
			},
		},
		{
			name:   "compression",
			appCfg: &config.Config{Compression: true},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.True(t, cfg.EnableCompression)
			},
		},
		{
			name:   "inbound retained bytes",
			appCfg: &config.Config{Overlay: config.OverlayConfig{InboundRetainedBytes: 4 * 64 * 1024 * 1024}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				assert.EqualValues(t, 4*64*1024*1024, cfg.InboundRetainedBytes)
			},
		},
		{
			name: "resource limits",
			appCfg: &config.Config{Overlay: config.OverlayConfig{ResourceLimits: config.ResourceLimitsConfig{
				MaxEntries: 100, MaxImportedEntries: 75, MaxImportOrigins: 12, MaxImportItems: 64,
			}}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				want := resource.DefaultLimits()
				want.MaxEntries = 100
				want.MaxImportedEntries = 75
				want.MaxImports = 12
				want.MaxGossipItems = 64
				assert.Equal(t, want, cfg.ResourceLimits)
			},
		},
		{
			name: "partial resource limits retain defaults",
			appCfg: &config.Config{Overlay: config.OverlayConfig{
				ResourceLimits: config.ResourceLimitsConfig{MaxEntries: 100},
			}},
			check: func(t *testing.T, cfg peermanagement.Config) {
				want := resource.DefaultLimits()
				want.MaxEntries = 100
				want.MaxImportedEntries = 100
				assert.Equal(t, want, cfg.ResourceLimits)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, overlayConfigFrom(tc.appCfg))
		})
	}
}

func TestOverlayOptionsFromConfig_PeerLimits(t *testing.T) {
	peerPort := map[string]config.PortConfig{
		"port_peer": {IP: "0.0.0.0", Port: 51235, Protocol: "peer"},
	}
	tests := []struct {
		name         string
		peersMax     int
		peerPrivate  int
		ports        map[string]config.PortConfig
		wantMax      int
		wantInbound  int
		wantOutbound int
		wantIPLimit  int
	}{
		{name: "omitted limit uses default", ports: peerPort, wantMax: 21, wantInbound: 11, wantOutbound: 10, wantIPLimit: 2},
		{name: "small limit is clamped", peersMax: 5, ports: peerPort, wantMax: 10, wantInbound: 0, wantOutbound: 10, wantIPLimit: 1},
		{name: "twenty peers", peersMax: 20, ports: peerPort, wantMax: 20, wantInbound: 10, wantOutbound: 10, wantIPLimit: 2},
		{name: "rippled default", peersMax: 21, ports: peerPort, wantMax: 21, wantInbound: 11, wantOutbound: 10, wantIPLimit: 2},
		{name: "large limit", peersMax: 100, ports: peerPort, wantMax: 100, wantInbound: 85, wantOutbound: 15, wantIPLimit: 6},
		{name: "limit beyond default outbound budget", peersMax: 225, ports: peerPort, wantMax: 225, wantInbound: 191, wantOutbound: 34, wantIPLimit: 7},
		{name: "private", peersMax: 20, peerPrivate: 1, ports: peerPort, wantMax: 20, wantInbound: 0, wantOutbound: 20, wantIPLimit: 1},
		{name: "no peer listener", peersMax: 20, wantMax: 20, wantInbound: 0, wantOutbound: 20, wantIPLimit: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pcfg := overlayConfigFrom(&config.Config{
				PeersMax:    tt.peersMax,
				PeerPrivate: tt.peerPrivate,
				Ports:       tt.ports,
			})

			assert.Equal(t, tt.wantMax, pcfg.MaxPeers)
			assert.Equal(t, tt.wantInbound, pcfg.MaxInbound)
			assert.Equal(t, tt.wantOutbound, pcfg.MaxOutbound)
			assert.Equal(t, tt.peerPrivate != 0, pcfg.PrivateMode)
			if tt.ports == nil {
				assert.Empty(t, pcfg.ListenAddr)
			} else {
				assert.Equal(t, "0.0.0.0:51235", pcfg.ListenAddr)
			}
			require.NoError(t, pcfg.Validate())
			assert.Equal(t, tt.wantIPLimit, pcfg.IPLimit)
			assert.GreaterOrEqual(t, pcfg.OutboundRetainedBytes,
				peermanagement.MinimumOutboundRetainedBytes(tt.wantMax))
		})
	}
}

func TestOverlayOptionsFromConfig_BootstrapPrecedence(t *testing.T) {
	tests := []struct {
		name          string
		appCfg        *config.Config
		wantBootstrap []string
		wantFixed     []string
	}{
		{
			name: "configured ips",
			appCfg: &config.Config{
				IPs:      []string{"bootstrap.example", "2001:db8::1 51235", "zero.example:0"},
				IPsFixed: []string{"fixed.example 6000"},
			},
			wantBootstrap: []string{"bootstrap.example:2459", "[2001:db8::1]:51235", "zero.example:2459"},
			wantFixed:     []string{"fixed.example:6000"},
		},
		{
			name: "fixed fallback",
			appCfg: &config.Config{
				IPsFixed: []string{
					"fixed.example",
					"2001:db8::2",
					"empty.example:",
					"[2001:db8::3]:0",
					"space-zero.example 0",
					"[2001:db8::4",
				},
			},
			wantBootstrap: []string{
				"fixed.example:2459",
				"[2001:db8::2]:2459",
				"empty.example:2459",
				"[2001:db8::3]:2459",
				"space-zero.example:2459",
				"[2001:db8::4]:2459",
			},
			wantFixed: []string{
				"fixed.example:2459",
				"[2001:db8::2]:2459",
				"empty.example:2459",
				"[2001:db8::3]:2459",
				"space-zero.example:2459",
				"[2001:db8::4]:2459",
			},
		},
		{
			name:   "public defaults",
			appCfg: &config.Config{},
			wantBootstrap: []string{
				"r.ripple.com:51235",
				"sahyadri.isrdc.in:51235",
				"hubs.xrpkuwait.com:51235",
				"hub.xrpl-commons.org:51235",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := overlayConfigFrom(tt.appCfg)
			assert.Equal(t, tt.wantBootstrap, cfg.BootstrapPeers)
			assert.Equal(t, tt.wantFixed, cfg.FixedPeers)
		})
	}
}

func TestOverlayOptionsFromConfig_FixedFallbackConnectsThroughBootstrap(t *testing.T) {
	source := startBootstrapFallbackOverlay(t)
	connected := make(chan struct{}, 1)
	source.SetPeerConnectCallback(func(peermanagement.PeerID) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	opts := OverlayOptionsFromConfig(&config.Config{
		IPsFixed: []string{source.ListenAddr()},
	})
	opts = append(opts,
		peermanagement.WithListenAddr("127.0.0.1:0"),
		peermanagement.WithMaxPeers(2),
		peermanagement.WithMaxInbound(0),
		peermanagement.WithMaxOutbound(1),
		peermanagement.WithPrivateMode(false),
		peermanagement.WithFixedPeers(),
	)
	client := startBootstrapFallbackOverlay(t, opts...)

	select {
	case <-connected:
		require.Eventually(t, func() bool {
			return client.PeerCount() == 1
		}, progressTimeout, 10*time.Millisecond)
	case <-time.After(progressTimeout):
		t.Fatal("fixed-only fallback was not selected through the bootstrap lane")
	}
}

func TestNormalizeAddresses(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "nil", in: nil, want: nil},
		{name: "space separated", in: []string{"r.ripple.com 51235", "alt.ripple.com 51235"}, want: []string{"r.ripple.com:51235", "alt.ripple.com:51235"}},
		{name: "already colon separated", in: []string{"127.0.0.1:51235"}, want: []string{"127.0.0.1:51235"}},
		{name: "mixed", in: []string{"host1 1234", "host2:5678"}, want: []string{"host1:1234", "host2:5678"}},
		{name: "IPv6 whitespace ports", in: []string{"2001:db8::1 51235", "[2001:db8::2] 51235"}, want: []string{"[2001:db8::1]:51235", "[2001:db8::2]:51235"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeAddresses(tc.in)
			if len(tc.want) == 0 {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestNormalizeAddressesPreservesInvalidForms(t *testing.T) {
	for _, input := range []string{
		"2001:db8::1]",
		"[not-an-ip]",
		"[2001:db8::1 51235",
	} {
		got := normalizeAddresses([]string{input})
		require.Equal(t, []string{input}, got)
		_, err := peermanagement.ParseEndpoint(got[0])
		require.Error(t, err)
	}
}

func startBootstrapFallbackOverlay(t *testing.T, opts ...peermanagement.Option) *peermanagement.Overlay {
	t.Helper()
	base := []peermanagement.Option{
		peermanagement.WithListenAddr("127.0.0.1:0"),
		peermanagement.WithMaxPeers(2),
		peermanagement.WithMaxInbound(1),
		peermanagement.WithMaxOutbound(0),
		peermanagement.WithPrivateMode(true),
		peermanagement.WithCompression(false),
	}
	overlay, err := peermanagement.New(append(base, opts...)...)
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() {
		runDone <- overlay.Run(context.Background())
	}()
	select {
	case <-overlay.ListenerReady():
	case err := <-runDone:
		t.Fatalf("overlay stopped before its listener became ready: %v", err)
	case <-time.After(progressTimeout):
		t.Fatal("overlay listener did not become ready")
	}
	t.Cleanup(func() {
		require.NoError(t, overlay.Stop())
		select {
		case <-runDone:
		case <-time.After(progressTimeout):
			t.Error("overlay did not stop")
		}
	})
	return overlay
}

func TestFeeVoteFromConfig(t *testing.T) {
	got := feeVoteFromConfig(config.VotingConfig{
		ReferenceFee:      12,
		AccountReserve:    25_000_000,
		OwnerReserve:      5_000_000,
		ReferenceFeeSet:   true,
		AccountReserveSet: true,
		OwnerReserveSet:   true,
	})
	assert.Equal(t, FeeVoteStance{
		BaseFee:             12,
		ReserveBase:         25_000_000,
		ReserveIncrement:    5_000_000,
		BaseFeeSet:          true,
		ReserveBaseSet:      true,
		ReserveIncrementSet: true,
	}, got)

	assert.Equal(t, FeeVoteStance{}, feeVoteFromConfig(config.VotingConfig{}))

	explicitZero := feeVoteFromConfig(config.VotingConfig{
		ReferenceFeeSet:   true,
		AccountReserveSet: true,
		OwnerReserveSet:   true,
	})
	assert.Zero(t, explicitZero.BaseFee)
	assert.Zero(t, explicitZero.ReserveBase)
	assert.Zero(t, explicitZero.ReserveIncrement)
	assert.True(t, explicitZero.BaseFeeSet)
	assert.True(t, explicitZero.ReserveBaseSet)
	assert.True(t, explicitZero.ReserveIncrementSet)

	mixed := New(Config{FeeVote: feeVoteFromConfig(config.VotingConfig{
		ReferenceFeeSet: true,
	})}).feeVote
	assert.Zero(t, mixed.BaseFee)
	assert.EqualValues(t, 10_000_000, mixed.ReserveBase)
	assert.EqualValues(t, 2_000_000, mixed.ReserveIncrement)
}

func TestFeeVoteIgnoresLedgerFeeDefault(t *testing.T) {
	var validators config.ValidatorsConfig
	var peers [4]consensus.NodeID
	for i := range peers {
		key := makeRawMasterKey(byte(i + 1))
		peers[i] = consensus.CalcNodeID(key)
		encoded, err := addresscodec.EncodeNodePublicKey(key[:])
		require.NoError(t, err)
		validators.Validators = append(validators.Validators, encoded)
	}

	unanimous := [4]uint64{12, 12, 12, 12}
	tests := []struct {
		name                     string
		feeDefault, referenceFee *int
		votes                    [4]uint64
		target, winner           uint64
	}{
		{"split", new(10), new(12), unanimous, 12, 12},
		{"voting only", nil, new(12), unanimous, 12, 12},
		{"equal", new(12), new(12), unanimous, 12, 12},
		{"default only", new(12), nil, unanimous, 10, 10},
		{"zero override", new(0), new(12), unanimous, 12, 12},
		{"zero vote", new(12), new(0), unanimous, 0, 0},
		{"tied votes", nil, new(14), [4]uint64{13, 11, 13, 11}, 14, 11},
	}

	for _, xrpFees := range []bool{false, true} {
		voting, flag := feeVotingLedgers(t, xrpFees)
		svc := newTestService(t)
		require.NoError(t, svc.SwitchToPreferredLedger(flag))
		parent := WrapLedger(flag)
		for _, tc := range tests {
			t.Run(fmt.Sprintf("%s/XRPFees=%t", tc.name, xrpFees), func(t *testing.T) {
				cfg := &config.Config{
					DatabasePath:   t.TempDir(),
					ValidationSeed: testValidatorSeed,
					Validators:     validators,
					FeeDefault:     tc.feeDefault,
				}
				if tc.referenceFee != nil {
					cfg.Voting.ReferenceFee = *tc.referenceFee
					cfg.Voting.ReferenceFeeSet = true
				}
				c, err := NewFromConfig(t.Context(), cfg, svc, nil, Resources{})
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, c.Stop()) })
				a := c.Adaptor
				want := consensus.FeeVoteResult{PostXRPFees: xrpFees}
				if tc.target != 10 {
					want.BaseFee, want.BaseFeeSet = tc.target, true
				}
				assert.Equal(t, want, a.GetFeeVote(WrapLedger(voting)))

				trusted, quorum := a.GetTrustedValidatorsAndQuorum()
				require.Len(t, trusted, 5)
				require.Equal(t, 4, quorum)
				require.Empty(t, a.GetNegativeUNL())
				votes := make([]*consensus.Validation, len(peers))
				for i, id := range peers {
					v := &consensus.Validation{LedgerID: voting.Hash(), LedgerSeq: 255, Full: true, NodeID: id}
					if xrpFees {
						v.SetBaseFeeDrops(drops.XRPAmount(tc.votes[i]))
					} else {
						v.SetBaseFee(tc.votes[i])
					}
					votes[i] = v
				}
				require.Empty(t, a.GenerateFlagLedgerPseudoTxs(parent, votes[:3]))
				txs := a.GenerateFlagLedgerPseudoTxs(parent, votes)
				if tc.winner == 10 {
					require.Empty(t, txs)
					return
				}
				require.Len(t, txs, 1)
				wantTx := map[string]any{
					"TransactionType": "SetFee", "Account": protocol.ZeroAccount,
					"Sequence": uint32(0), "LedgerSequence": uint32(257), "Fee": "0", "SigningPubKey": "",
				}
				if xrpFees {
					wantTx["BaseFeeDrops"] = strconv.FormatUint(tc.winner, 10)
					wantTx["ReserveBaseDrops"] = "10000000"
					wantTx["ReserveIncrementDrops"] = "2000000"
				} else {
					wantTx["BaseFee"] = strconv.FormatUint(tc.winner, 16)
					wantTx["ReserveBase"] = uint32(10_000_000)
					wantTx["ReserveIncrement"] = uint32(2_000_000)
					wantTx["ReferenceFeeUnits"] = uint32(10)
				}
				assert.Equal(t, wantTx, decodeTx(t, txs[0]))
			})
		}
	}
}

func feeVotingLedgers(t *testing.T, xrpFees bool) (*ledger.Ledger, *ledger.Ledger) {
	t.Helper()
	cfg := genesis.DefaultConfig()
	cfg.Amendments = nil
	if xrpFees {
		cfg.Amendments = [][32]byte{amendment.FeatureXRPFees}
	}
	start, err := genesis.Create(cfg)
	require.NoError(t, err)
	flag, err := ledger.FromGenesis(start.Header, start.StateMap, start.TxMap, drops.DefaultFees())
	require.NoError(t, err)
	var voting *ledger.Ledger
	for flag.Sequence() < 256 {
		voting = flag
		closeTime := voting.CloseTime().Add(10 * time.Second)
		flag, err = ledger.NewOpen(voting, closeTime)
		require.NoError(t, err)
		require.NoError(t, flag.Close(closeTime, 0))
	}
	require.EqualValues(t, 255, voting.Sequence())
	require.Equal(t, voting.Hash(), flag.ParentHash())
	for _, l := range []*ledger.Ledger{voting, flag} {
		require.Equal(t, xrpFees, l.Rules().Enabled(amendment.FeatureXRPFees))
		require.False(t, l.Rules().Enabled(amendment.FeatureSmartEscrow))
		require.EqualValues(t, 10, l.Fees().Base)
		require.EqualValues(t, 10_000_000, l.Fees().Reserve)
		require.EqualValues(t, 2_000_000, l.Fees().Increment)
	}
	return voting, flag
}

func TestMergeValidators(t *testing.T) {
	mk := func(b byte) [33]byte { return [33]byte{0x02, b} }
	tests := []struct {
		name        string
		aIDs        []consensus.NodeID
		aMKs        [][33]byte
		bIDs        []consensus.NodeID
		bMKs        [][33]byte
		wantIDs     []consensus.NodeID
		wantMasters [][33]byte
	}{
		{
			name:        "empty inputs",
			wantIDs:     []consensus.NodeID{},
			wantMasters: [][33]byte{},
		},
		{
			name:        "one side empty",
			aIDs:        []consensus.NodeID{{0x01}},
			aMKs:        [][33]byte{mk(0x01)},
			wantIDs:     []consensus.NodeID{{0x01}},
			wantMasters: [][33]byte{mk(0x01)},
		},
		{
			name:        "disjoint sets",
			aIDs:        []consensus.NodeID{{0x01}, {0x02}},
			aMKs:        [][33]byte{mk(0x01), mk(0x02)},
			bIDs:        []consensus.NodeID{{0x03}, {0x04}},
			bMKs:        [][33]byte{mk(0x03), mk(0x04)},
			wantIDs:     []consensus.NodeID{{0x01}, {0x02}, {0x03}, {0x04}},
			wantMasters: [][33]byte{mk(0x01), mk(0x02), mk(0x03), mk(0x04)},
		},
		{
			name:        "duplicate master key is deduplicated",
			aIDs:        []consensus.NodeID{{0x01}},
			aMKs:        [][33]byte{mk(0xAA)},
			bIDs:        []consensus.NodeID{{0x01}},
			bMKs:        [][33]byte{mk(0xAA)},
			wantIDs:     []consensus.NodeID{{0x01}},
			wantMasters: [][33]byte{mk(0xAA)},
		},
		{
			name:        "sorted by master key",
			aIDs:        []consensus.NodeID{{0x01}, {0x03}},
			aMKs:        [][33]byte{mk(0x01), mk(0x03)},
			bIDs:        []consensus.NodeID{{0x02}},
			bMKs:        [][33]byte{mk(0x02)},
			wantIDs:     []consensus.NodeID{{0x01}, {0x02}, {0x03}},
			wantMasters: [][33]byte{mk(0x01), mk(0x02), mk(0x03)},
		},
		{
			name:        "master without node ID derives it",
			aIDs:        []consensus.NodeID{{0x01}},
			aMKs:        [][33]byte{mk(0x01), mk(0x02)},
			wantIDs:     []consensus.NodeID{{0x01}, consensus.CalcNodeID(mk(0x02))},
			wantMasters: [][33]byte{mk(0x01), mk(0x02)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ids, masters := mergeValidators(tc.aIDs, tc.aMKs, tc.bIDs, tc.bMKs)
			assert.Equal(t, tc.wantIDs, ids)
			assert.Equal(t, tc.wantMasters, masters)

			ids, masters = mergeValidators(tc.bIDs, tc.bMKs, tc.aIDs, tc.aMKs)
			assert.Equal(t, tc.wantIDs, ids, "output must not depend on argument order")
			assert.Equal(t, tc.wantMasters, masters)
		})
	}
}

func TestStartupIncludeLocalValidator(t *testing.T) {
	master := [33]byte{0x02, 0xAA}
	identity := &ValidatorIdentity{
		MasterKey: master,
		NodeID:    consensus.CalcNodeID(master),
	}

	ids, masters := includeLocalValidator(nil, nil, identity)
	require.Equal(t, []consensus.NodeID{identity.NodeID}, ids)
	require.Equal(t, [][33]byte{master}, masters)

	ids, masters = includeLocalValidator(ids, masters, identity)
	require.Len(t, ids, 1)
	require.Len(t, masters, 1)
	configuredIDs, configuredMasters := excludeLocalValidator(ids, masters, identity)
	require.Empty(t, configuredIDs)
	require.Empty(t, configuredMasters)

	c := &Components{}
	require.Empty(t, c.StaticTrustedMasterKeys())
}

func encodedNodePublicKey(t *testing.T, seed string) string {
	t.Helper()
	id, err := NewValidatorIdentity(seed)
	require.NoError(t, err)
	encoded, err := addresscodec.EncodeNodePublicKey(id.SigningPubKey())
	require.NoError(t, err)
	return encoded
}

func TestParseValidatorKeysWithMaster(t *testing.T) {
	tests := []struct {
		name       string
		validators []string
		wantLen    int
		wantErr    bool
	}{
		{name: "none configured"},
		{
			name: "two keys",
			validators: []string{
				encodedNodePublicKey(t, "snoPBrXtMeMyMHUVTgbuqAfg1SUTb"),
				encodedNodePublicKey(t, "spqPaiDYkYJ2H7cpziSk9XWyAeCPE"),
			},
			wantLen: 2,
		},
		{name: "invalid key", validators: []string{"nINVALIDKEYXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Validators: config.ValidatorsConfig{Validators: tc.validators}}
			ids, masters, err := ParseValidatorKeysWithMaster(cfg)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.wantLen == 0 {
				assert.Nil(t, ids)
				assert.Nil(t, masters)
				return
			}
			require.Len(t, ids, tc.wantLen)
			require.Len(t, masters, tc.wantLen)
			for i := range ids {
				assert.Equal(t, consensus.CalcNodeID(masters[i]), ids[i])
			}
		})
	}
}

func TestParseValidatorListPublisherKeys(t *testing.T) {
	const zeros31 = "00000000000000000000000000000000000000000000000000000000000000"
	tests := []struct {
		name    string
		keys    []string
		wantLen int
		wantErr bool
	}{
		{name: "none configured"},
		{name: "one ed25519 key", keys: []string{"ED" + zeros31 + "01"}, wantLen: 1},
		{name: "two keys", keys: []string{"ED" + zeros31 + "01", "ED" + zeros31 + "02"}, wantLen: 2},
		{name: "bad hex", keys: []string{"ZZ" + zeros31 + "01"}, wantErr: true},
		{name: "one byte short", keys: []string{"ED" + zeros31}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Validators: config.ValidatorsConfig{ValidatorListKeys: tc.keys}}
			keys, err := ParseValidatorListPublisherKeys(cfg)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.wantLen == 0 {
				assert.Nil(t, keys)
				return
			}
			require.Len(t, keys, tc.wantLen)
			for _, key := range keys {
				assert.Equal(t, byte(0xED), key[0])
			}
		})
	}
}

func newStaticComponents() *Components {
	return &Components{
		staticValidators: []consensus.NodeID{{0x01}, {0x02}},
		staticMasterKeys: [][33]byte{{0x02, 0x01}, {0x02, 0x02}},
	}
}

func TestComponentsSnapshotStaticReturnsCopy(t *testing.T) {
	c := newStaticComponents()
	ids, masters := c.snapshotStatic()
	assert.Len(t, ids, 2)
	assert.Len(t, masters, 2)
	assert.Len(t, c.StaticTrustedMasterKeys(), 2)

	ids[0] = consensus.NodeID{0xFF}
	c.trustMergeMu.Lock()
	stored := c.staticValidators[0]
	c.trustMergeMu.Unlock()
	assert.NotEqual(t, consensus.NodeID{0xFF}, stored)
}

func stup_newAggregator(t *testing.T) *validatorlist.Aggregator {
	t.Helper()
	pk := validatorlist.PublisherKey{0xED}
	pk[32] = 0x01
	agg, err := validatorlist.New(validatorlist.Config{
		PublisherKeys:      []validatorlist.PublisherKey{pk},
		Threshold:          1,
		ValidatorManifests: manifest.NewCache(),
		PublisherManifests: manifest.NewCache(),
		Logger:             slog.Default(),
	})
	require.NoError(t, err)
	return agg
}

func TestComponentsReloadStaticValidators(t *testing.T) {
	tests := []struct {
		name          string
		static        bool
		withAdaptor   bool
		withValidList bool
	}{
		{name: "without adaptor", static: true},
		{name: "updates adaptor trust", static: true, withAdaptor: true},
		{name: "merges empty publisher set", withAdaptor: true, withValidList: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Components{}
			if tc.static {
				c = newStaticComponents()
			}
			var a *Adaptor
			if tc.withAdaptor {
				a = New(Config{LedgerService: newTestService(t)})
				c.Adaptor = a
			}
			if tc.withValidList {
				c.ValidatorList = stup_newAggregator(t)
			}

			newIDs := []consensus.NodeID{{0x05}, {0x06}}
			newMKs := [][33]byte{{0x02, 0x05}, {0x02, 0x06}}
			c.ReloadStaticValidators(newIDs, newMKs)

			ids, masters := c.snapshotStatic()
			assert.Equal(t, newIDs, ids)
			assert.Equal(t, newMKs, masters)
			if a != nil {
				assert.ElementsMatch(t, newIDs, a.GetTrustedValidators())
			}
		})
	}
}

func TestRunValidatorListTickWithoutListReturns(t *testing.T) {
	c := &Components{ValidatorList: nil}
	c.runValidatorListTick(t.Context(), 10*time.Millisecond)
}

func TestWireValidatorListTrustInitializesUnavailableQuorum(t *testing.T) {
	static := consensus.NodeID{0xBB}
	master := [33]byte{0x02, 0xBB}
	agg := stup_newAggregator(t)
	a := New(Config{Validators: []consensus.NodeID{static}, QuorumUnavailable: agg.IsQuorumUnavailable})
	c := &Components{
		Adaptor:          a,
		ValidatorList:    agg,
		staticValidators: []consensus.NodeID{static},
		staticMasterKeys: [][33]byte{master},
	}

	wireValidatorListTrust(c)

	assert.Equal(t, math.MaxInt, a.GetQuorum())
	assert.Equal(t, []consensus.NodeID{static}, a.GetTrustedValidators())
}

type stopErrorEngine struct {
	mockEngine
	err error
}

func (e *stopErrorEngine) Stop() error { return e.err }

type startErrorEngine struct {
	mockEngine
	err error
}

func (e *startErrorEngine) Start(context.Context) error { return e.err }

func TestComponentsStop(t *testing.T) {
	stopErr := errors.New("engine stop failed")
	tests := []struct {
		name    string
		c       *Components
		wantErr error
	}{
		{name: "empty components", c: &Components{}},
		{name: "engine stop error", c: &Components{Engine: &stopErrorEngine{err: stopErr}}, wantErr: stopErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() { err = tc.c.Stop() })
			assert.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestComponentsStartAndStop(t *testing.T) {
	ad, svc := newTestAdaptorWithService(t)

	overlay, err := peermanagement.New(peermanagement.WithListenAddr("127.0.0.1:0"))
	require.NoError(t, err)

	eng := &mockEngine{}
	inbox := overlay.Messages()
	router := newTestRouter(eng, ad, inbox, withService(svc))

	c := &Components{
		Overlay:             overlay,
		Engine:              eng,
		Adaptor:             ad,
		Router:              router,
		ValidatorList:       nil,
		ValidatorListPoller: nil,
	}
	err = c.Start(t.Context())
	require.NoError(t, err)

	assert.NotNil(t, c.runCancel)
	assert.NotNil(t, c.overlayDone)
	assert.NotNil(t, c.routerDone)
	assert.Nil(t, c.vlTickDone, "no ValidatorList configured")

	assert.NotPanics(t, func() { c.Stop() })
}

func TestComponentsStartListenerBindFailure(t *testing.T) {
	// A malformed listen address makes startListener return before signalling
	// ListenerReady, so Start must surface the error rather than run deaf.
	overlay, err := peermanagement.New(peermanagement.WithListenAddr("not-a-valid-listen-address"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = overlay.Stop() })

	eng := &mockEngine{}
	ad, svc := newTestAdaptorWithService(t)
	c := &Components{
		Overlay: overlay,
		Engine:  eng,
		Adaptor: ad,
		Router:  NewRouter(eng, ad, overlay.ConsensusMessages(), withService(svc)),
	}

	done := make(chan error, 1)
	go func() { done <- c.Start(t.Context()) }()
	select {
	case startErr := <-done:
		require.Error(t, startErr, "a listener bind failure must fail boot")
	case <-time.After(progressTimeout):
		t.Fatal("Start hung on a listener bind failure instead of returning an error")
	}
}

func TestComponentsStartEngineStartError(t *testing.T) {
	overlay, err := peermanagement.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = overlay.Stop() })

	eng := &startErrorEngine{err: assert.AnError}
	ad, svc := newTestAdaptorWithService(t)
	c := &Components{
		Overlay: overlay,
		Engine:  eng,
		Adaptor: ad,
		Router:  NewRouter(eng, ad, overlay.ConsensusMessages(), withService(svc)),
	}
	assert.Error(t, c.Start(t.Context()))
}

func TestNewFromConfigWiresOverlayLanes(t *testing.T) {
	svc := newTestService(t)
	cfg := &config.Config{DatabasePath: t.TempDir()}
	const bufferSize = 17
	c, err := NewFromConfig(t.Context(), cfg, svc, nil, Resources{}, peermanagement.WithMessageBufferSize(bufferSize))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, c.Stop()) })

	require.Equal(t, bufferSize, cap(c.Overlay.Messages()))
	require.Equal(t, c.Overlay.ConsensusMessages(), c.Router.inbox)
	require.Equal(t, c.Overlay.ConsensusControlMessages(), c.Router.consensusControlInbox)
	require.Equal(t, c.Overlay.Messages(), c.Router.serviceInbox)
	require.Equal(t, c.Overlay.TxMessages(), c.Router.txInbox)
	require.Equal(t, c.Overlay.LedgerDataMessages(), c.Router.acqInbox)
	require.Equal(t, c.Overlay.ManifestMessages(), c.Router.manifestInbox)
}
