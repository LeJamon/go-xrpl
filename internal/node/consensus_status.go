package node

import (
	"time"

	"github.com/LeJamon/go-xrpl/internal/consensus/adaptor"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

type roundStatus interface {
	LastAcceptedClose() (int, time.Duration)
	GetJSON(full bool) map[string]any
}

type operatingStatus interface {
	GetQuorum() int
	StateAccounting() adaptor.StateAccountingSnapshot
	CloseOffset() time.Duration
}

type peerStatus interface {
	NodePublicKey() string
	PeerDisconnects() uint64
	PeerDisconnectsResources() uint64
	DroppedTransactions() uint64
	TxMetricsSnapshot() peermanagement.TxMetricsSnapshot
}

type routerStatus interface {
	DroppedTxJobs() uint64
	FetchInfo() map[string]any
	FetchPackCacheSize() uint32
	FastSyncMetrics() adaptor.FastSyncMetrics
	TransactionIngressMetrics() adaptor.TransactionIngressMetrics
}

func bindConsensusStatus(dst *types.ServiceGraphBuilder, round roundStatus, state operatingStatus) {
	dst.LastCloseInfo = func() (int, int) {
		proposers, elapsed := round.LastAcceptedClose()
		return proposers, int(elapsed.Milliseconds())
	}
	dst.ConsensusInfo = round.GetJSON
	dst.ValidationQuorum = state.GetQuorum
	dst.CloseTimeOffset = state.CloseOffset
	dst.StateAccounting = func() types.StateAccountingSnapshot {
		snapshot := state.StateAccounting()
		if len(snapshot.Modes) == 0 {
			return types.StateAccountingSnapshot{}
		}
		modes := make(map[string]types.StateAccountingEntry, len(snapshot.Modes))
		for mode, entry := range snapshot.Modes {
			modes[mode] = types.StateAccountingEntry(entry)
		}
		return types.StateAccountingSnapshot{
			Modes:             modes,
			CurrentDurationUs: snapshot.CurrentDurationUs,
			InitialSyncUs:     snapshot.InitialSyncUs,
		}
	}
}

func bindPeerStatus(dst *types.ServiceGraphBuilder, peers peerStatus, router routerStatus) {
	dst.NodePublicKey = peers.NodePublicKey()
	dst.PeerDisconnects = func() (uint64, uint64) {
		return peers.PeerDisconnects(), peers.PeerDisconnectsResources()
	}
	dst.TxReduceRelayMetrics = func() types.TxReduceRelayMetrics {
		return types.TxReduceRelayMetrics(peers.TxMetricsSnapshot())
	}
	// The ingress gate and the router discard disjoint sets of transactions.
	dst.JqTransOverflow = func() uint64 {
		total := peers.DroppedTransactions()
		if router != nil {
			total += router.DroppedTxJobs()
		}
		return total
	}
	if router != nil {
		dst.FetchInfo = router.FetchInfo
		dst.FetchPackCacheSize = router.FetchPackCacheSize
		dst.FastSyncMetrics = func() types.FastSyncMetrics {
			return types.FastSyncMetrics(router.FastSyncMetrics())
		}
	}
}
