package adaptor

import (
	"context"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
)

type relayedLedgerDataSender interface {
	SendRelayedToPeer(peerID uint64, frame []byte, infoType message.LedgerInfoType) error
}

type relayedLedgerDataAdmission interface {
	ShouldShedRelayedLedgerData(peerID uint64, candidate bool) bool
}

// maybeRelayGetLedger forwards an unsatisfiable GetLedger to a peer that
// advertises the requested ledger (liBASE / liAS_NODE / liTX_NODE) or
// tx-set (liTS_CANDIDATE), mirroring rippled's getLedger / getTxSet relay.
// It returns true when the request was relayed, in which case the caller
// must stop processing it locally.
//
// Only an ORIGINAL, indirect request is relayed: query_type present AND
// request_cookie absent — rippled's has_querytype() && !has_requestcookie()
// predicate. A request that already carries a cookie has been relayed once
// and is never relayed again (loop prevention); fan-out is capped at the
// single best peer. The relayed frame is stamped with
// request_cookie = our local id for the original requester so the eventual
// TMLedgerData reply routes back through routeRelayedLedgerData.
func (r *Router) maybeRelayGetLedger(ctx context.Context, from peermanagement.PeerID, req *message.GetLedger) bool {
	if ctx.Err() != nil || req.QueryType == nil || req.HasRequestCookie() {
		return false
	}

	var target [32]byte
	hasHash := len(req.LedgerHash) == 32
	if hasHash {
		copy(target[:], req.LedgerHash)
	}

	var peer uint64
	var ok bool
	accounting, hasAccounting := r.serve.(ledgerRelayAccounting)
	if req.InfoType == message.LedgerInfoTsCandidate {
		// A tx-set is located only by its root hash.
		if !hasHash {
			return false
		}
		if hasAccounting {
			peer, ok = accounting.PeerWithTxSetForRelay(target, uint64(from), uint64(from))
		} else {
			peer, ok = r.txSetNet.PeerWithTxSet(target, uint64(from))
		}
	} else {
		// rippled relays a ledger request only from its has_ledgerhash()
		// branch (getLedger, PeerImp.cpp:3165/3175); a seq-only miss is
		// never relayed. Require a hash, then pass the seq as the secondary
		// range filter exactly as getPeerWithLedger(hash, seq) does.
		if !hasHash {
			return false
		}
		if hasAccounting {
			peer, ok = accounting.PeerWithLedgerForRelay(target, req.LedgerSeq, uint64(from), uint64(from))
		} else {
			peer, ok = r.serve.PeerWithLedger(target, req.LedgerSeq, uint64(from))
		}
	}
	if !ok {
		return false
	}

	relayed := *req
	relayed.RequestCookie = uint64(from)
	if ctx.Err() != nil {
		return false
	}
	frame, err := message.EncodeFrame(&relayed)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		r.logger.Warn("failed to encode relayed get_ledger", "error", err)
		return false
	}
	if hasAccounting {
		if !accounting.AddRelayedRequest(peer, uint64(from), target, req.InfoType, relayedGetLedgerFee(len(req.NodeIDs))) {
			return false
		}
	}
	if err := r.serve.SendToPeer(peer, frame); err != nil {
		if hasAccounting {
			accounting.CancelRelayedRequest(peer, uint64(from), target, req.InfoType)
		}
		r.logger.Debug("failed to relay get_ledger",
			"error", err, "to", peer, "from", from)
		return false
	}
	r.logger.Debug("relayed get_ledger to peer with data",
		"from", from, "to", peer, "itype", req.InfoType)
	return true
}

// routeRelayedLedgerData forwards a TMLedgerData carrying a request_cookie
// back to the original requester named by the cookie, clearing the cookie
// so the requester consumes the reply locally rather than re-relaying it.
// Mirrors rippled onMessage(TMLedgerData)'s findPeerByShortID branch: an
// unroutable cookie (the requester has since disconnected) is dropped.
func (r *Router) routeRelayedLedgerData(
	ld *message.LedgerData,
	from peermanagement.PeerID,
	owner *peermanagement.InboundMessage,
) {
	target := uint64(ld.RequestCookie)
	var ledgerHash [32]byte
	copy(ledgerHash[:], ld.LedgerHash)
	accounting, hasAccounting := r.serve.(ledgerRelayAccounting)
	replyBytes := message.HeaderSizeUncompressed
	if owner != nil {
		replyBytes += len(owner.Payload)
	}
	if hasAccounting {
		answer := accounting.TakeRelayedRequest(
			uint64(from),
			target,
			ledgerHash,
			ld.InfoType,
			replyBytes,
		)
		if answer != peermanagement.RelayedRequestAwaited {
			fee := resource.FeeUselessData()
			reason := "unrequested relayed ledger data"
			if answer == peermanagement.RelayedRequestUnrequested {
				if sizeFee := resource.ReplyBytesFee(replyBytes); sizeFee.Cost() > fee.Cost() {
					fee = sizeFee
				}
			} else {
				reason = "late relayed ledger data"
			}
			if !owner.SelectPeerCharge(fee, reason) {
				accounting.ChargePeer(uint64(from), fee, reason)
			}
			return
		}
	}
	if r.peerSessions != nil &&
		!r.peerSessions.IsPeerConnected(peermanagement.PeerID(target)) {
		return
	}
	if hasAccounting && replyBytes > maxRelayedLedgerReplyBytes {
		size, err := message.LedgerDataFrameSize(ld)
		if size > maxRelayedLedgerReplyBytes || errors.Is(err, message.ErrMessageTooLarge) {
			accounting.ChargePeer(target, resource.ReplyBytesFee(ledgerServeReplyBytes), "TMLedgerData: oversized relayed reply")
			return
		}
		if err != nil {
			r.serve.IncPeerBadData(uint64(from), "ledger-data-node")
			return
		}
	}
	candidate := ld.InfoType == message.LedgerInfoTsCandidate
	if admission, ok := r.serve.(relayedLedgerDataAdmission); ok {
		if admission.ShouldShedRelayedLedgerData(target, candidate) {
			r.logger.Debug("dropping relayed ledger_data for busy requester", "peer", target)
			return
		}
	} else if !candidate && r.serve.ShouldShedLedgerRequest(target, false) {
		r.logger.Debug("dropping relayed ledger_data for busy requester", "peer", target)
		return
	}
	out := *ld
	var err error
	out.Nodes, err = relayLedgerNodes(ld, r.serve.PeerSupportsNodeDepth(target))
	if err != nil {
		if !owner.SelectPeerCharge(resource.FeeInvalidData(), "ledger-data-node") {
			r.serve.IncPeerBadData(uint64(from), "ledger-data-node")
		}
		return
	}
	out.RequestCookie = 0
	out.RequestCookieSet = false
	frame, err := message.EncodeLedgerDataFrame(&out, maxRelayedLedgerReplyBytes)
	if err != nil {
		if hasAccounting && errors.Is(err, message.ErrMessageTooLarge) {
			accounting.ChargePeer(target, resource.ReplyBytesFee(ledgerServeReplyBytes), "TMLedgerData: oversized relayed reply")
			return
		}
		r.logger.Warn("failed to encode relayed ledger_data", "error", err)
		return
	}
	var sendErr error
	if sender, ok := r.serve.(relayedLedgerDataSender); ok {
		sendErr = sender.SendRelayedToPeer(target, frame, ld.InfoType)
	} else {
		sendErr = r.serve.SendToPeer(target, frame)
	}
	if sendErr != nil {
		r.logger.Info("unable to route ledger_data reply to original requester",
			"error", sendErr, "cookie", target, "from", from)
		return
	}
	if hasAccounting {
		chargedBytes := min(len(frame), ledgerServeReplyBytes)
		if fee := resource.ReplyBytesFee(chargedBytes); fee.Cost() > 0 {
			accounting.ChargePeer(target, fee, "TMLedgerData: relayed reply")
		}
	}
}

const maxRelayedLedgerReplyBytes = ledgerServeReplyBytes + (2 << 20)
