package adaptor

import (
	"errors"
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/stretchr/testify/require"
)

func TestObjectRequestReplyLifetime(t *testing.T) {
	var r peerObjectRequests
	hash := [32]byte{1}
	kind := message.ObjectTypeStateNode
	now := time.Unix(100, 0)
	r.record(1, kind, [][32]byte{hash, hash}, now)
	require.Equal(t, objectUnrequested, r.take(2, kind, hash[:], now))
	require.Equal(t, objectUnrequested, r.take(1, message.ObjectTypeTransactionNode, hash[:], now))
	require.Equal(t, objectAwaited, r.take(1, kind, hash[:], now.Add(30*time.Second)))
	require.Equal(t, objectLate, r.take(1, kind, hash[:], now.Add(31*time.Second)))
	require.Equal(t, objectUnrequested, r.take(1, kind, hash[:], now.Add(32*time.Second)))
	kind = message.ObjectTypeFetchPack
	r.record(1, kind, [][32]byte{hash}, now)
	require.Equal(t, objectUnrequested, r.take(1, kind, hash[:], now.Add(121*time.Second)))
	require.Error(t, r.send(1, kind, [][32]byte{hash}, func() error { return errors.New("closed") }))
	require.Equal(t, objectUnrequested, r.take(1, kind, hash[:], now))
	r.record(1, kind, [][32]byte{hash}, now)
	r.disconnect(1)
	require.Equal(t, objectUnrequested, r.take(1, kind, hash[:], now))
}

func TestObjectReplyTakesOneRequestPerUsableHash(t *testing.T) {
	var r peerObjectRequests
	hash := [32]byte{1}
	kind := message.ObjectTypeStateNode
	now := time.Unix(100, 0)
	r.record(1, kind, [][32]byte{hash, hash}, now)
	objects := []message.IndexedObject{
		{Hash: hash[:], Data: make([]byte, message.MaxFetchPackNodeBytes+1)},
		{Hash: hash[:]}, {Hash: hash[:]},
	}
	require.Equal(t, []objectAnswer{objectUnrequested, objectAwaited, objectUnrequested}, r.takeObjects(1, kind, objects, now))
	require.Equal(t, objectAwaited, r.take(1, kind, hash[:], now))
	require.Equal(t, objectUnrequested, r.take(1, kind, hash[:], now))
}
