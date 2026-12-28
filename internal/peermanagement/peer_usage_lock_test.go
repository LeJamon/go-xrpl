package peermanagement

import (
	"testing"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/stretchr/testify/require"
)

func TestAttachUsageDoesNotWaitForThePeerLockUnderTheUsageLock(t *testing.T) {
	peer := newTestPeer(t, 1)
	consumer := resource.NewManager(nil, nil).NewInboundEndpoint(peer.Endpoint().String())

	peer.mu.Lock()
	attached := make(chan struct{})
	go func() {
		peer.attachUsage(consumer, func() {})
		close(attached)
	}()
	usageLocked := func() bool {
		if !peer.usageMu.TryRLock() {
			return true
		}
		peer.usageMu.RUnlock()
		return false
	}
	require.Never(t, usageLocked, 100*time.Millisecond, time.Millisecond)
	peer.mu.Unlock()

	<-attached
	require.Same(t, consumer, peer.usageHandle())
}
