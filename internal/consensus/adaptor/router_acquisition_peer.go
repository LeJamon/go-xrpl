package adaptor

import (
	"slices"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

const (
	peerAvailabilityTTL   = 10 * time.Second
	peerAvailabilityLimit = 256
)

const (
	peerUnavailable = iota
	peerBehind
	peerUnknown
	peerAdvertised
)

type peerAvailabilityMiss struct {
	hash       [32]byte
	seq        uint32
	last       uint32
	closed     uint32
	advertised bool
	newer      bool
	expiresAt  time.Time
}

func (c *catchupReplayCoordinator) resolveAcquisitionPeer(seq uint32, hash [32]byte, preferred uint64) (uint64, bool) {
	return c.chooseAcquisitionPeer(seq, hash, preferred, nil, false)
}

func (c *catchupReplayCoordinator) resolveReplayPeer(seq uint32, hash [32]byte, preferred uint64) (uint64, bool) {
	if hash == ([32]byte{}) {
		if entry, ok := c.view.SeqHash(seq); ok {
			hash = entry.hash
		}
	}
	return c.chooseAcquisitionPeer(seq, hash, preferred, nil, true)
}

// Availability outranks both the forwarding hint and replay support. Unknown
// advertisements remain usable; a lagging topology can still use standard fetches.
func (c *catchupReplayCoordinator) chooseAcquisitionPeer(seq uint32, hash [32]byte, preferred uint64, excluded map[uint64]struct{}, replayOnly bool) (uint64, bool) {
	peers := c.view.Peers()
	ids := make([]uint64, 0, len(peers)+1)
	for _, peer := range peers {
		ids = append(ids, uint64(peer.peerID))
	}
	ids = appendUniquePeer(ids, preferred)
	skip := make([]uint64, 0, len(excluded))
	for id := range excluded {
		skip = append(skip, id)
		if replayOnly {
			ids = append(ids, id)
		}
	}
	ids = append(ids, c.acquisition.SelectLedgerPeers(hash, seq, skip, replayAvailabilityPeerSelectionLimit)...)
	if replayOnly {
		ids = append(ids, c.acquisition.ReplayCapablePeersExcluding(skip, replayAvailabilityPeerSelectionLimit)...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	bestRank, bestReplayRank := -1, -1
	var best, bestReplay uint64
	now := time.Now()
	for _, id := range ids {
		if id == 0 {
			continue
		}
		_, skip := excluded[id]
		if skip && !replayOnly {
			continue
		}
		if c.peerSessions != nil && !c.peerSessions.IsPeerConnected(peermanagement.PeerID(id)) {
			continue
		}
		rank := c.acquisitionPeerRank(id, seq, hash, now)
		if rank > bestRank || rank == bestRank && id == preferred {
			best, bestRank = id, rank
		}
		if replayOnly && !skip && c.acquisition.PeerSupportsReplay(id) &&
			(rank > bestReplayRank || rank == bestReplayRank && id == preferred) {
			bestReplay, bestReplayRank = id, rank
		}
	}
	if replayOnly {
		return bestReplay, bestReplay != 0 && bestReplayRank >= peerUnknown && bestReplayRank >= bestRank
	}
	return best, best != 0
}

func (c *catchupReplayCoordinator) acquisitionPeerRank(peerID uint64, seq uint32, hash [32]byte, now time.Time) int {
	has, first, last := c.acquisition.PeerLedgerAvailability(peerID, hash, seq)
	return c.view.RankPeer(peerID, seq, hash, now, has, first, last)
}

func (c *catchupReplayCoordinator) recordPeerAvailabilityMiss(peerID uint64, seq uint32, hash [32]byte, reply message.ReplyError, now time.Time) {
	advertised, _, last := c.acquisition.PeerLedgerAvailability(peerID, hash, seq)
	c.view.RecordAvailabilityMiss(peerID, seq, hash, reply, now, advertised, last)
}
