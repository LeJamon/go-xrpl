package node

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/config"
	"github.com/LeJamon/go-xrpl/internal/consensus/adaptor"
	"github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/rpc"
	"github.com/LeJamon/go-xrpl/internal/rpc/subscription"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func signedManifest(t *testing.T, masterSeed, signingSeed byte) *manifest.Manifest {
	t.Helper()
	master := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{masterSeed}, ed25519.SeedSize))
	signing := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{signingSeed}, ed25519.SeedSize))
	fields := map[string]any{
		"PublicKey":     "ED" + hex.EncodeToString(master.Public().(ed25519.PublicKey)),
		"SigningPubKey": "ED" + hex.EncodeToString(signing.Public().(ed25519.PublicKey)),
		"Sequence":      uint32(1),
	}
	encode := func() []byte {
		encoded, err := binarycodec.Encode(fields)
		require.NoError(t, err)
		wire, err := hex.DecodeString(encoded)
		require.NoError(t, err)
		return wire
	}
	prefix := protocol.HashPrefixManifest()
	body := append(prefix[:], encode()...)
	fields["Signature"] = hex.EncodeToString(ed25519.Sign(signing, body))
	fields["MasterSignature"] = hex.EncodeToString(ed25519.Sign(master, body))
	parsed, err := manifest.Deserialize(encode())
	require.NoError(t, err)
	return parsed
}

func TestManifestStreamCarriesOnlyThePeerManifests(t *testing.T) {
	svc, err := service.New(service.Config{Standalone: true})
	require.NoError(t, err)
	require.NoError(t, svc.Start())
	t.Cleanup(svc.Stop)
	components, err := adaptor.NewFromConfig(t.Context(), &config.Config{DatabasePath: t.TempDir()},
		svc, nil, adaptor.Resources{}, peermanagement.WithBootstrapPeers())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, components.Stop()) })

	manager := subscription.NewManager()
	runtime := &nodeRuntime{
		ledger:       svc,
		serviceGraph: serverStatusTestServices(svc),
		publisher:    rpc.NewPublisher(manager),
		consensus:    components,
	}
	require.NoError(t, runtime.bindStreams())
	conn := subscription.NewConnection("manifests", make(chan []byte, 2))
	registration, attached := manager.Attach(conn)
	require.True(t, attached)
	t.Cleanup(func() { manager.Detach(registration) })
	require.Nil(t, manager.HandleSubscribe(registration, types.SubscriptionRequest{
		Streams: []types.SubscriptionType{types.SubManifests},
	}, true))
	require.NoError(t, components.Start(t.Context()))

	peer, err := peermanagement.New(
		peermanagement.WithListenAddr("127.0.0.1:0"),
		peermanagement.WithDataDir(t.TempDir()),
		peermanagement.WithBootstrapPeers(),
	)
	require.NoError(t, err)
	peerDone := make(chan error, 1)
	go func() { peerDone <- peer.Run(t.Context()) }()
	t.Cleanup(func() {
		_ = peer.Stop()
		<-peerDone
	})
	select {
	case <-peer.ListenerReady():
	case <-time.After(progressTimeout):
		t.Fatal("peer listener not ready")
	}
	require.NoError(t, components.Overlay.Connect(peer.ListenAddr()))
	require.Eventually(t, func() bool { return peer.PeerCount() == 1 }, progressTimeout, time.Millisecond)

	require.Equal(t, manifest.Accepted,
		components.ValidatorManifests.ApplyManifest(signedManifest(t, 0x01, 0x02), manifest.Uncapped))
	sent := signedManifest(t, 0x03, 0x04)
	frame, err := message.EncodeFrame(&message.Manifests{List: []message.Manifest{{STObject: sent.Serialized()}}})
	require.NoError(t, err)
	require.NoError(t, peer.Broadcast(frame))

	select {
	case event := <-conn.Outbound():
		want, err := json.Marshal(buildManifestEvent(sent))
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(event))
	case <-time.After(progressTimeout):
		t.Fatal("peer manifest not published")
	}
}
