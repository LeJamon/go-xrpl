// Outbound TMEndpoints periodic emission. Mirrors rippled's
// OverlayImpl::sendEndpoints (OverlayImpl.cpp:1348-1364) which fires
// off the once-per-second Timer::on_timer hook. rippled rate-limits the
// outbound broadcast through PeerFinder::Logic::buildEndpointsForPeers
// at Tuning::secondsPerMessage=151s; go-xrpl has no PeerFinder, so we
// drive the broadcast directly from the overlay maintenance loop at the
// same outer cadence.

package peermanagement

import (
	"container/list"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
)

// endpointsBroadcastInterval matches rippled's
// peerfinder/detail/Tuning.h:124 Tuning::secondsPerMessage. The same
// constant gates a peer's willingness to accept a fresh endpoints
// frame from us (Logic.h:882 whenAcceptEndpoints), so emitting more
// often than this would have every peer charge us for over-eager
// gossip.
const endpointsBroadcastInterval = 151 * time.Second

const endpointsBroadcastMaxEntries = 2 * maxGossipHops

type endpointCandidate struct {
	host  netip.Addr
	entry message.Endpointv2
}

type endpointHandout struct {
	hosts   map[netip.Addr]struct{}
	recent  *livecache
	entries []message.Endpointv2
}

func newEndpointHandout(recipient netip.Addr, recent *livecache) endpointHandout {
	return endpointHandout{
		hosts:  map[netip.Addr]struct{}{recipient.Unmap(): {}},
		recent: recent,
	}
}

func (h *endpointHandout) takeOne(bucket *list.List, now time.Time) bool {
	for item := bucket.Front(); item != nil; item = item.Next() {
		candidate := item.Value.(endpointCandidate)
		if _, seen := h.hosts[candidate.host]; seen {
			continue
		}
		e := candidate.entry
		if h.recent != nil && !h.recent.markSent(e.Endpoint, e.Hops, now) {
			continue
		}
		h.hosts[candidate.host] = struct{}{}
		h.entries = append(h.entries, e)
		bucket.MoveToBack(item)
		return true
	}
	return false
}

// Each recipient gets one eligible address per hop count per round.
// Rotating only successful handouts leaves skipped addresses first for the next peer.
func (d *Discovery) distributeEndpoints(targets []endpointHandout, limit int) {
	entries := d.liveEndpoints()
	// #nosec G404 -- Randomize addresses within each hop count.
	rand.Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })
	var buckets [maxGossipHops + 1]list.List
	for _, e := range entries {
		addr, err := netip.ParseAddrPort(e.Endpoint)
		if err != nil || e.Hops == 0 || e.Hops > maxGossipHops {
			continue
		}
		buckets[e.Hops].PushBack(endpointCandidate{host: addr.Addr().Unmap(), entry: e})
	}

	now := d.now()
	for i := range targets {
		if recent := targets[i].recent; recent != nil {
			recent.expire(now)
		}
	}
	for {
		progress := false
		for i := range buckets {
			for j := range targets {
				target := &targets[j]
				if len(target.entries) < limit && target.takeOne(&buckets[i], now) {
					progress = true
				}
			}
		}
		if !progress {
			return
		}
	}
}

func (o *Overlay) sendEndpoints() {
	peers := o.connectedPeers()
	if len(peers) == 0 {
		return
	}
	// #nosec G404 -- Vary which peer receives the first address.
	rand.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })
	self, hasSelf := o.localEndpointForGossip()
	targets := make([]endpointHandout, len(peers))
	for i, p := range peers {
		host, _ := netip.ParseAddr(p.peer.Endpoint().Host)
		targets[i] = newEndpointHandout(host, &p.peer.recentEndpoints)
		if hasSelf {
			targets[i].entries = append(targets[i].entries, self)
		}
	}
	o.discovery.distributeEndpoints(targets, endpointsBroadcastMaxEntries)

	for i, p := range peers {
		frame, err := buildEndpointsFrame(targets[i].entries)
		if err != nil {
			slog.Debug("sendEndpoints frame build failed",
				"t", "Overlay", "peer", p.id, "err", err)
			continue
		}
		if err := p.peer.Send(frame); err != nil {
			slog.Debug("sendEndpoints send failed",
				"t", "Overlay", "peer", p.id, "err", err)
		}
	}
}

// localEndpointForGossip leaves the address unspecified: recipients take the IP from the socket.
func (o *Overlay) localEndpointForGossip() (message.Endpointv2, bool) {
	port := listenPortFromAddr(o.cfg.ListenAddr)
	if o.cfg.PrivateMode || o.cfg.MaxInbound == 0 || port == "" || port == "0" {
		return message.Endpointv2{}, false
	}
	return message.Endpointv2{Endpoint: net.JoinHostPort("::", port)}, true
}

// listenPortFromAddr extracts the port number from a ListenAddr like
// ":51235" or "0.0.0.0:51235". Returns "" when the input is empty or
// the SplitHostPort call fails — the caller falls back to suppressing
// the self-entry.
func listenPortFromAddr(addr string) string {
	if addr == "" {
		return ""
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if _, convErr := strconv.Atoi(port); convErr != nil {
		return ""
	}
	return port
}

// buildEndpointsFrame encodes a single TMEndpoints frame at protocol
// version 2 (the only version rippled accepts inbound — see the gate at
// PeerImp.cpp:1201).
func buildEndpointsFrame(eps []message.Endpointv2) ([]byte, error) {
	msg := &message.Endpoints{
		Version:     2,
		EndpointsV2: eps,
	}
	return message.EncodeFrame(msg)
}
