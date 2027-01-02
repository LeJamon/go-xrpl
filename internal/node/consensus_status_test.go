package node

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/adaptor"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	validatorlist "github.com/LeJamon/go-xrpl/internal/validator/list"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

type roundProbe struct{ elapsed time.Duration }

func (p *roundProbe) LastAcceptedClose() (int, time.Duration) { return 7, p.elapsed }
func (*roundProbe) GetJSON(full bool) map[string]any          { return map[string]any{"full": full} }

type operatingProbe struct {
	snapshot adaptor.StateAccountingSnapshot
}

func (*operatingProbe) GetQuorum() int                                     { return 5 }
func (*operatingProbe) CloseOffset() time.Duration                         { return -time.Second }
func (p *operatingProbe) StateAccounting() adaptor.StateAccountingSnapshot { return p.snapshot }

func TestConsensusStatusReadsLiveState(t *testing.T) {
	dst := types.NewServiceGraphBuilder(nil)
	round, state := &roundProbe{}, &operatingProbe{}
	bindConsensusStatus(dst, round, state)
	require.Equal(t, types.StateAccountingSnapshot{}, dst.StateAccounting())

	round.elapsed = 16500 * time.Microsecond
	proposers, millis := dst.LastCloseInfo()
	require.Equal(t, 7, proposers)
	require.Equal(t, 16, millis)
	require.Equal(t, true, dst.ConsensusInfo(true)["full"])
	require.Equal(t, 5, dst.ValidationQuorum())
	require.Equal(t, -time.Second, dst.CloseTimeOffset())

	state.snapshot = adaptor.StateAccountingSnapshot{
		Modes:             map[string]adaptor.StateAccountingEntry{"full": {Transitions: 3, DurationUs: 150}},
		CurrentDurationUs: 120, InitialSyncUs: 900,
	}
	got := dst.StateAccounting()
	require.Equal(t, types.StateAccountingSnapshot{
		Modes:             map[string]types.StateAccountingEntry{"full": {Transitions: 3, DurationUs: 150}},
		CurrentDurationUs: 120, InitialSyncUs: 900,
	}, got)
	delete(got.Modes, "full")
	require.Contains(t, dst.StateAccounting().Modes, "full")
}

type peerProbe struct{ dropped uint64 }

func (*peerProbe) NodePublicKey() string            { return "node" }
func (*peerProbe) PeerDisconnects() uint64          { return 5 }
func (*peerProbe) PeerDisconnectsResources() uint64 { return 2 }
func (p *peerProbe) DroppedTransactions() uint64    { return p.dropped }
func (*peerProbe) TxMetricsSnapshot() peermanagement.TxMetricsSnapshot {
	return peermanagement.TxMetricsSnapshot{TxCnt: 9, MissingTxFreq: 3}
}

type routerProbe struct{ dropped, frames uint64 }

func (p *routerProbe) DroppedTxJobs() uint64    { return p.dropped }
func (*routerProbe) FetchInfo() map[string]any  { return map[string]any{"seq": 91} }
func (*routerProbe) FetchPackCacheSize() uint32 { return 47 }
func (*routerProbe) FastSyncMetrics() adaptor.FastSyncMetrics {
	return adaptor.FastSyncMetrics{TargetSuperseded: 4, ReplayPipelineGeneration: 13, ReplayPipelineTargetSeq: 91}
}
func (p *routerProbe) TransactionIngressMetrics() adaptor.TransactionIngressMetrics {
	return adaptor.TransactionIngressMetrics{Frames: p.frames}
}

func TestPeerStatusWithOptionalRouter(t *testing.T) {
	dst := types.NewServiceGraphBuilder(nil)
	peer := &peerProbe{dropped: 2}
	bindPeerStatus(dst, peer, nil)
	require.Equal(t, "node", dst.NodePublicKey)
	require.Equal(t, uint64(2), dst.JqTransOverflow())
	require.Nil(t, dst.FetchInfo)
	require.Nil(t, dst.FetchPackCacheSize)
	require.Nil(t, dst.FastSyncMetrics)

	router := &routerProbe{}
	bindPeerStatus(dst, peer, router)
	peer.dropped, router.dropped = 7, 11
	require.Equal(t, uint64(18), dst.JqTransOverflow())
	total, resources := dst.PeerDisconnects()
	require.Equal(t, uint64(5), total)
	require.Equal(t, uint64(2), resources)
	require.Equal(t, types.TxReduceRelayMetrics{TxCnt: 9, MissingTxFreq: 3}, dst.TxReduceRelayMetrics())
	require.Equal(t, 91, dst.FetchInfo()["seq"])
	require.Equal(t, uint32(47), dst.FetchPackCacheSize())
	require.Equal(t, types.FastSyncMetrics{TargetSuperseded: 4, ReplayPipelineGeneration: 13, ReplayPipelineTargetSeq: 91}, dst.FastSyncMetrics())
}

func TestValidatorStatusFollowsReload(t *testing.T) {
	c := &adaptor.Components{Adaptor: adaptor.New(adaptor.Config{})}
	dst := types.NewServiceGraphBuilder(nil)
	bindValidatorStatus(dst, c.Adaptor, c.StaticTrustedMasterKeys, nil, nil)
	require.Nil(t, dst.Manifests)
	require.Nil(t, dst.SigningKeysBase58)
	require.False(t, dst.UNLBlocked())
	require.Nil(t, dst.ValidatorPublicKey)
	require.Nil(t, dst.NegativeUNLBase58())
	require.Empty(t, dst.TrustedValidatorKeysBase58())

	keys := [][33]byte{{0xed, 1}}
	c.ReloadStaticValidators([]consensus.NodeID{{1}}, keys)
	require.Equal(t, validatorKeysBase58(keys), dst.LocalStaticTrustedKeysBase58())
	require.Equal(t, validatorKeysBase58(keys), dst.TrustedValidatorKeysBase58())
	require.Equal(t, []types.ListedValidator{{MasterKey: keys[0], Trusted: true}}, dst.ValidatorList.ListedValidators())

	signing, unrelated := [33]byte{0xed, 2}, [33]byte{0xed, 3}
	snapshot := map[[33]byte][33]byte{keys[0]: signing, unrelated: {0xed, 4}}
	masterKey, _ := validatorKeyBase58(keys[0])
	signingKey, _ := validatorKeyBase58(signing)
	require.Equal(t, map[string]string{masterKey: signingKey}, signingKeysBase58(snapshot, keys, nil))

	c.ReloadStaticValidators(nil, nil)
	require.Empty(t, dst.LocalStaticTrustedKeysBase58())
	require.Empty(t, dst.TrustedValidatorKeysBase58())
	require.Nil(t, signingKeysBase58(snapshot, c.Adaptor.GetTrustedMasterKeys(), nil))
}

func TestValidatorStatusWithSigningKey(t *testing.T) {
	identity := &adaptor.ValidatorIdentity{SigningKey: [33]byte{0xed, 5}, NodeID: consensus.NodeID{6}}
	c := &adaptor.Components{Adaptor: adaptor.New(adaptor.Config{Identity: identity})}
	cache := manifest.NewCache()
	list, err := validatorlist.New(validatorlist.Config{ValidatorManifests: cache})
	require.NoError(t, err)
	dst := types.NewServiceGraphBuilder(nil)
	bindValidatorStatus(dst, c.Adaptor, c.StaticTrustedMasterKeys, cache, list)

	require.Same(t, cache, dst.Manifests)
	require.Nil(t, dst.SigningKeysBase58())
	require.False(t, dst.UNLBlocked())
	require.Equal(t, identity.SigningKey[:], dst.ValidatorPublicKey)
	dst.ValidatorPublicKey[1]++
	require.Equal(t, byte(5), identity.SigningKey[1])
}

func TestValidatorStatusReportsRevokedStaticKey(t *testing.T) {
	revocation := revokedValidatorManifest(t)
	keys := [][33]byte{{0xed, 1}, revocation.MasterKey()}
	nodes := []consensus.NodeID{consensus.CalcNodeID(keys[0]), consensus.CalcNodeID(keys[1])}
	cache := manifest.NewCache()
	c := &adaptor.Components{Adaptor: adaptor.New(adaptor.Config{ValidatorManifests: cache})}
	dst := types.NewServiceGraphBuilder(nil)
	bindValidatorStatus(dst, c.Adaptor, c.StaticTrustedMasterKeys, cache, nil)

	require.Equal(t, manifest.Accepted, cache.ApplyManifest(revocation, manifest.Uncapped))
	c.ReloadStaticValidators(nodes, keys)
	require.Equal(t, validatorKeysBase58(keys), dst.LocalStaticTrustedKeysBase58())
	require.Equal(t, validatorKeysBase58(keys[:1]), dst.TrustedValidatorKeysBase58())
	require.ElementsMatch(t, []types.ListedValidator{
		{MasterKey: keys[0], Trusted: true},
		{MasterKey: keys[1]},
	}, dst.ValidatorList.ListedValidators())
	require.False(t, dst.UNLBlocked())

	c.ReloadStaticValidators(nodes[1:], keys[1:])
	require.True(t, dst.UNLBlocked())
	require.True(t, dst.ValidatorList.IsUNLBlocked())
}

func revokedValidatorManifest(t *testing.T) *manifest.Manifest {
	t.Helper()
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x43}, ed25519.SeedSize))
	fields := map[string]any{
		"PublicKey": "ED" + hex.EncodeToString(private.Public().(ed25519.PublicKey)),
		"Sequence":  manifest.RevokedSequence,
	}
	encode := func() []byte {
		encoded, err := binarycodec.Encode(fields)
		require.NoError(t, err)
		wire, err := hex.DecodeString(encoded)
		require.NoError(t, err)
		return wire
	}
	prefix := protocol.HashPrefixManifest()
	fields["MasterSignature"] = hex.EncodeToString(ed25519.Sign(private, append(prefix[:], encode()...)))
	parsed, err := manifest.Deserialize(encode())
	require.NoError(t, err)
	return parsed
}
