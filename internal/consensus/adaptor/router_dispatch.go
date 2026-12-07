package adaptor

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/rcl"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	ledgerservice "github.com/LeJamon/go-xrpl/internal/ledger/service"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/peermanagement"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/message"
	"github.com/LeJamon/go-xrpl/internal/peermanagement/resource"
	"github.com/LeJamon/go-xrpl/internal/tx"
	txengine "github.com/LeJamon/go-xrpl/internal/tx/engine"
	"github.com/LeJamon/go-xrpl/protocol"
	"google.golang.org/protobuf/encoding/protowire"
)

type gossipNetwork interface {
	IncPeerBadData(peerID uint64, reason string)
	RecordMessageSource(suppressionHash [32]byte, peerID uint64)
	MessageRelayedRecently(suppressionHash [32]byte) bool
	UpdateRelaySlot(validatorKey []byte, originPeer uint64, seenPeers []uint64)
	RelayValidation(validation *consensus.Validation, exceptPeer uint64) error
}

// A handler returning true has taken ownership of the inbound frame.
type inboundHandler func(*Router, *peermanagement.InboundMessage) bool

func inlineHandler(handle func(*Router, *peermanagement.InboundMessage)) inboundHandler {
	return func(r *Router, msg *peermanagement.InboundMessage) bool {
		handle(r, msg)
		return false
	}
}

var inboundHandlers = [...]inboundHandler{
	message.TypeProposeLedger:           inlineHandler((*Router).handleProposal),
	message.TypeValidation:              inlineHandler((*Router).handleValidation),
	message.TypeHaveSet:                 inlineHandler((*Router).handleHaveSet),
	message.TypeStatusChange:            inlineHandler((*Router).handleStatusChange),
	message.TypeLedgerData:              (*Router).handleLedgerData,
	message.TypeGetObjects:              inlineHandler((*Router).handleFetchPackReply),
	message.TypeReplayDeltaResponse:     inlineHandler((*Router).handleReplayDeltaResponse),
	message.TypeManifests:               inlineHandler((*Router).submitManifestJob),
	message.TypeValidatorListCollection: inlineHandler((*Router).handleValidatorListCollection),
	message.TypeProofPathResponse:       inlineHandler((*Router).handleProofPathResponse),
	message.TypeTransaction: func(r *Router, msg *peermanagement.InboundMessage) bool {
		r.submitTxJob(msg)
		return true
	},
	message.TypeGetLedger: func(r *Router, msg *peermanagement.InboundMessage) bool {
		if reason := r.validateGetLedgerMessage(msg); reason != "" {
			r.chargeGetLedgerAdmission(msg, reason)
			return false
		}
		if !r.admitRelayedGetLedger(msg.PeerID, msg.GetLedger) {
			return false
		}
		r.submitServeJob(msg)
		return true
	},
}

func (r *Router) handleMessage(msg *peermanagement.InboundMessage) bool {
	defer r.recoverFrame(msg, "dispatch")

	msgType := msg.Type
	if r.peerSessions != nil && !r.peerSessions.IsPeerConnected(msg.PeerID) &&
		msgType != message.TypeManifests {
		return false
	}
	defer func() {
		if r.peerSessions != nil && !r.peerSessions.IsPeerConnected(msg.PeerID) {
			r.HandlePeerDisconnect(msg.PeerID)
		}
	}()

	if int(msgType) >= len(inboundHandlers) || inboundHandlers[msgType] == nil {
		return false
	}
	return inboundHandlers[msgType](r, msg)
}

func (r *Router) handleInboundMessage(msg *peermanagement.InboundMessage) {
	if msg == nil {
		return
	}
	if !r.handleMessage(msg) {
		_ = msg.Close()
	}
}

func (r *Router) handleManifests(msg *peermanagement.InboundMessage) bool {
	if r.manifests == nil {
		// Cache not wired (tests or minimal configs) — silently drop.
		return false
	}

	count, err := message.WalkManifests(msg.Payload, nil)
	if err != nil {
		r.logger.Warn("failed to decode manifests frame", "error", err, "peer", msg.PeerID)
		reason := "manifests-decode"
		if errors.Is(err, message.ErrWireLimit) {
			reason = "wire-invalid"
		}
		if !msg.SelectPeerCharge(resource.FeeInvalidData(), reason) {
			r.gossip.IncPeerBadData(uint64(msg.PeerID), reason)
		}
		return false
	}
	if count == 0 {
		msg.SelectPeerCharge(resource.FeeUselessData(), "empty")
		return true
	}
	if count > manifestFrameMaxEntries && !msg.SelectPeerCharge(resource.FeeModerateBurdenPeer(), "oversize") {
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "manifests-oversize")
	}

	accepted := make([][]byte, 0, min(count, manifestFrameMaxEntries))
	valid := false
	untrusted := 0
	skippedUntrusted := false
	stop := false
	_, _ = message.WalkManifests(msg.Payload, func(wire []byte) {
		if stop {
			return
		}
		parsed, err := manifest.Deserialize(wire)
		if err != nil {
			r.logger.Debug("manifest parse failed",
				"error", err, "peer", msg.PeerID)
			return
		}
		hash := parsed.Hash()
		policy := manifest.Uncapped
		if r.manifestClassify != nil {
			policy = r.manifestClassify(parsed.MasterKey())
		}
		if policy != manifest.Uncapped {
			if untrusted >= r.manifestUntrustedLimit {
				skippedUntrusted = true
				valid = true
				return
			}
			untrusted++
			policy = manifest.Capped
		}
		switch d := r.manifests.ApplyManifest(parsed, policy); d {
		case manifest.Accepted:
			valid = true
			if r.manifests.RelayEligible(parsed.MasterKey()) {
				accepted = append(accepted, wire)
			}
			if r.messageSeen != nil {
				r.messageSeen.observe(hash)
			}
		case manifest.AcceptedProbation, manifest.UntrustedThrottled:
			valid = true
			if r.messageSeen != nil {
				r.messageSeen.observe(hash)
			}
		case manifest.Stale:
			valid = true
			if r.messageSeen != nil {
				r.messageSeen.observe(hash)
			}
		case manifest.UntrustedCapacity:
			valid = true
		case manifest.Invalid:
			msg.SelectPeerCharge(resource.FeeInvalidSignature(), "invalid manifest")
			stop = true
		}
	})
	if skippedUntrusted && !msg.ChargePeer(resource.FeeMalformedRequest(), "too many untrusted manifests") {
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "manifests-untrusted-limit")
	}
	r.relayManifests(accepted)
	return valid
}

func (r *Router) relayManifests(serialized [][]byte) {
	if len(serialized) == 0 {
		return
	}
	frames, err := encodeManifestFrames(serialized...)
	if err != nil {
		r.logger.Warn("failed to encode manifest relay frame", "error", err)
		return
	}
	sender := r.manifestEmitter()
	if sender == nil {
		return
	}
	if err := sender.BroadcastManifestFrames(frames); err != nil {
		r.logger.Warn("failed to broadcast manifest relay frame", "error", err)
	}
}

func (r *Router) handleProposal(msg *peermanagement.InboundMessage) {
	handlerStarted := time.Now()
	admissionElapsed := time.Duration(0)
	engineElapsed := time.Duration(0)
	engineStarted := time.Time{}
	var proposal *consensus.Proposal
	outcome := "unprocessed"
	defer func() {
		if engineStarted.IsZero() {
			admissionElapsed = time.Since(handlerStarted)
		}
		r.logSlowProposalIngress(msg, proposal, handlerStarted, time.Now(), admissionElapsed, engineElapsed, outcome)
	}()

	decoded, err := message.Decode(message.TypeProposeLedger, msg.Payload)
	if err != nil {
		outcome = "decode-rejected"
		r.logger.Warn("failed to decode proposal", "error", err, "peer", msg.PeerID)
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "proposal-decode")
		return
	}
	proposeSet, ok := decoded.(*message.ProposeSet)
	if !ok {
		outcome = "type-rejected"
		return
	}

	// Bounds checks BEFORE the engine sees the frame, so a peer can't
	// cost-free spam oversized or implausibly-hoppy consensus traffic.
	if badField, ok := validateProposeBounds(proposeSet); !ok {
		outcome = "bounds-rejected"
		r.logger.Debug("dropping malformed proposal",
			"peer", msg.PeerID, "bad_field", badField)
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "proposal-malformed-"+badField)
		return
	}

	proposal = proposalFromMessage(proposeSet)
	r.resolveMasterNodeID(&proposal.NodeID, proposal.SigningPubKey)
	proposal.OriginCluster = r.isClusterPeer(msg.PeerID)
	originPeer := uint64(msg.PeerID)

	// Operator opt-out ([relay_proposals] = drop_untrusted): shed proposals
	// signed outside our UNL before duplicate bookkeeping and signature
	// verification. This keeps the ingress path aligned with rippled's
	// RELAY_UNTRUSTED_PROPOSALS == -1 behavior.
	if r.adaptor != nil && r.adaptor.DropUntrustedProposals() && !r.adaptor.IsTrusted(proposal.NodeID) {
		outcome = "untrusted-dropped"
		return
	}

	// Check duplicate-status before OnProposal, but do not admit a new hash to
	// durable suppression until signature verification and engine acceptance.
	// Hash the DECODED fields via hashProposalSuppression. Hashing
	// the raw protobuf envelope would desync dedup from peers
	// that see the same message with different optional-field framing
	// (e.g., deprecated `hops` included or omitted) — same semantic
	// proposal, but different byte payload.
	//
	// Stash the hash on the Proposal so the downstream relay path
	// can thread it to Overlay's reverse index without recomputing.
	suppressionHash, err := hashProposalSuppressionChecked(proposal)
	if err != nil {
		outcome = "hash-rejected"
		r.logger.Debug("dropping malformed proposal", "error", err, "peer", msg.PeerID)
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "proposal-malformed-vl-length")
		return
	}
	proposal.SuppressionHash = suppressionHash
	r.gossip.RecordMessageSource(suppressionHash, originPeer)
	// Drop duplicates before the engine path (re-running OnProposal
	// just re-verifies ECDSA). Still feed the IDLED-gated relay slot
	// on dupes for squelch accounting.
	//
	// Rippled counts a duplicate for reduce-relay only after the first copy
	// was relayed. Sources received before that point are accumulated and
	// counted atomically by RelayFromValidator.
	if r.messageSeen.seenRecently(suppressionHash) {
		outcome = "duplicate"
		if r.gossip.MessageRelayedRecently(suppressionHash) {
			r.gossip.UpdateRelaySlot(proposal.SigningPubKey[:], originPeer, nil)
		}
		return
	}

	engineStarted = time.Now()
	admissionElapsed = time.Since(handlerStarted)
	if err := r.engine.OnProposal(proposal, originPeer); err != nil {
		engineElapsed = time.Since(engineStarted)
		outcome = "engine-rejected"
		r.logger.Debug("engine rejected proposal", "error", err, "peer", msg.PeerID)
		return
	}
	engineElapsed = time.Since(engineStarted)
	outcome = "accepted"
	r.messageSeen.observe(suppressionHash)
}

func (r *Router) handleValidation(msg *peermanagement.InboundMessage) {
	handlerStarted := time.Now()
	timing := validationIngressTiming{
		receivedAt:       msg.ReceivedAt,
		handlerStartedAt: handlerStarted,
	}
	var validation *consensus.Validation
	origin := consensus.ValidationOrigin{PeerID: uint64(msg.PeerID)}
	trusted := false
	trustChecked := false
	suppressionHash := [32]byte{}
	suppressionObserved := false
	outcome := "unprocessed"
	defer func() {
		completedAt := time.Now()
		if timing.enqueuedAt.IsZero() {
			timing.enqueuedAt = completedAt
		}
		r.logSlowValidationIngress(validationWorkResult{
			validation:   validation,
			origin:       origin,
			trusted:      trusted,
			trustChecked: trustChecked,
			ingress:      timing,
		}, handlerStarted, completedAt, 0, outcome)
	}()

	// The raw TMValidation.validation field is the suppression identity. Read
	// and suppress it before protobuf/STValidation decoding so duplicate gossip
	// cannot repeatedly pay the expensive signed-object parse and verification
	// cost. If the envelope is malformed, fall through to normal decoding so
	// the peer still receives the ordinary malformed-data charge.
	if inner, ok := rawValidationPayload(msg.Payload); ok {
		suppressionHash = hashValidationSuppression(inner)
		r.gossip.RecordMessageSource(suppressionHash, uint64(msg.PeerID))
		firstSeen, _ := r.messageSeen.observe(suppressionHash)
		if !firstSeen {
			outcome = "duplicate"
			return
		}
		suppressionObserved = true
	}

	decoded, err := message.Decode(message.TypeValidation, msg.Payload)
	if err != nil {
		outcome = "decode-rejected"
		r.logger.Warn("failed to decode validation", "error", err, "peer", msg.PeerID)
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "validation-decode")
		return
	}
	val, ok := decoded.(*message.Validation)
	if !ok {
		outcome = "type-rejected"
		return
	}

	validation, err = validationFromMessage(val, r.adaptor.Now())
	if err != nil {
		outcome = "parse-rejected"
		r.logger.Warn("failed to parse validation", "error", err, "peer", msg.PeerID)
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "validation-parse")
		return
	}
	r.resolveMasterNodeID(&validation.NodeID, validation.SigningPubKey)

	// Post-parse bounds: the validation struct must carry sane hash
	// and signature sizes. Same rationale as in handleProposal.
	if badField, ok := validateValidationBounds(validation); !ok {
		outcome = "bounds-rejected"
		r.logger.Debug("dropping malformed validation",
			"peer", msg.PeerID, "bad_field", badField)
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "validation-malformed-"+badField)
		return
	}

	// Ingress freshness gate: charge and drop a stale or future-dated
	// validation before suppression/relay, mirroring rippled's PeerImp
	// isCurrent check right after deserialization. The tracker applies
	// the same window for quorum/trie accounting, but by the time it
	// runs the engine has already relayed the validation.
	if !rcl.IsCurrent(r.adaptor.Now(), validation.SignTime, validation.SeenTime) {
		outcome = "not-current"
		r.logger.Debug("dropping non-current validation",
			"peer", msg.PeerID,
			"seq", validation.LedgerSeq,
			"sign_time", validation.SignTime)
		if !msg.SelectPeerCharge(resource.FeeUselessData(), "validation-not-current") {
			r.gossip.IncPeerBadData(uint64(msg.PeerID), "validation-not-current")
		}
		return
	}

	// Operator opt-out ([relay_validations] = drop_untrusted): shed
	// validations signed outside our UNL here, before the engine spends
	// CPU verifying the signature. rippled's PeerImp does the same under
	// RELAY_UNTRUSTED_VALIDATIONS == -1.
	trusted = r.adaptor.IsTrusted(validation.NodeID)
	trustChecked = true
	if r.adaptor.DropUntrustedValidations() && !trusted {
		outcome = "untrusted-dropped"
		return
	}

	originPeer := uint64(msg.PeerID)

	// Observe-before-engine for consistent duplicate accounting. Hash
	// the INNER STValidation blob carried in TMValidation.validation.
	// Hashing the TMValidation envelope instead would desync dedup the
	// same way handleProposal would if it hashed the TMProposeSet
	// envelope: deprecated outer fields vary, inner canonical blob does
	// not. We use the raw inbound bytes here — NOT a re-serialized copy
	// — so a lossy or reordered round-trip can't silently diverge the
	// hash. Stash the hash on the Validation so the downstream relay
	// path can thread it to Overlay's reverse index without recomputing.
	if !suppressionObserved {
		suppressionHash = hashValidationSuppression(val.Validation)
		r.gossip.RecordMessageSource(suppressionHash, originPeer)
		firstSeen, _ := r.messageSeen.observe(suppressionHash)
		if !firstSeen {
			outcome = "duplicate"
			if r.gossip.MessageRelayedRecently(suppressionHash) {
				r.gossip.UpdateRelaySlot(validation.SigningPubKey[:], originPeer, nil)
			}
			return
		}
	}
	validation.SuppressionHash = suppressionHash

	// Drop duplicates before the engine path (re-running OnValidation
	// just re-verifies ECDSA, dominating CPU under gossip fan-out).
	// Still update the relay slot for squelch accounting.
	//
	// Sources received before the verified first relay are accumulated by the
	// overlay. Later duplicates feed only their current origin into the slot.
	origin, tracking := r.validationPeerContext(msg.PeerID)
	if !trusted && (tracking == peermanagement.PeerTrackingDiverged || r.isLoadedLocal()) {
		outcome = "tracking-rejected"
		return
	}

	if _, ok := r.engine.(consensus.VerifiedValidationProcessor); !ok {
		outcome = "legacy"
		r.handleLegacyValidation(validation, originPeer, msg.PeerID)
		return
	}

	timing.enqueuedAt = time.Now()
	work := validationWork{
		validation: validation,
		origin:     origin,
		trusted:    trusted,
		ingress:    timing,
	}
	admissionOutcome := r.submitValidationWork(work)
	switch admissionOutcome {
	case validationWorkQueued:
		outcome = "queued"
	case validationWorkProcessedSynchronously:
		outcome = "processed-synchronously"
	case validationWorkShedUntrusted:
		outcome = "shed-untrusted"
	case validationWorkShedTrusted:
		outcome = "shed-trusted"
	case validationWorkStopped:
		outcome = "stopped"
	}
	if admissionOutcome != validationWorkQueued && admissionOutcome != validationWorkProcessedSynchronously {
		r.messageSeen.allowRetry(suppressionHash)
	}
}

func rawValidationPayload(payload []byte) ([]byte, bool) {
	for len(payload) != 0 {
		number, typ, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return nil, false
		}
		payload = payload[n:]
		if number == 1 {
			if typ != protowire.BytesType {
				return nil, false
			}
			value, n := protowire.ConsumeBytes(payload)
			if n < 0 {
				return nil, false
			}
			if !validationPayloadShapeValid(value) {
				return nil, false
			}
			return value, true
		}
		n = protowire.ConsumeFieldValue(number, typ, payload)
		if n < 0 {
			return nil, false
		}
		payload = payload[n:]
	}
	return nil, false
}

// validationPayloadShapeValid performs the inexpensive structural checks
// needed before using a raw STValidation blob as a suppression key. Full
// parsing and signature verification still happen in handleValidation; this
// guard prevents malformed variable-length fields from poisoning suppression
// state while preserving duplicate suppression before the expensive path.
func validationPayloadShapeValid(data []byte) bool {
	if len(data) < 50 {
		return false
	}
	var present uint32
	var previousKey uint32
	havePrevious := false
	seen := make(map[uint32]struct{}, len(validationTemplate))
	for pos := 0; pos < len(data); {
		typeCode, fieldCode, err := readFieldHeader(data, &pos)
		if err != nil {
			return false
		}
		key := validationFieldKey(typeCode, fieldCode)
		spec, allowed := validationTemplate[key]
		if !allowed {
			return false
		}
		if _, duplicate := seen[key]; duplicate || (havePrevious && key <= previousKey) {
			return false
		}
		dataLen, err := skipFieldData(typeCode, data, &pos)
		if err != nil {
			return false
		}
		fieldData := data[pos-dataLen : pos]
		if spec.defaultZero && binary.BigEndian.Uint64(fieldData) == 0 {
			return false
		}
		if typeCode == typeAmount && validateAmount(fieldData) != nil {
			return false
		}
		if typeCode == typeVector256 && len(fieldData)%32 != 0 {
			return false
		}
		if typeCode == typeBlob && fieldCode == fieldSigningPubKey &&
			(len(fieldData) != 33 || (fieldData[0] != 0x02 && fieldData[0] != 0x03)) {
			return false
		}
		seen[key] = struct{}{}
		present |= spec.requiredBit
		previousKey = key
		havePrevious = true
	}
	return present&allRequiredValidationFields == allRequiredValidationFields
}

type validationWorkAdmissionOutcome uint8

const (
	validationWorkQueued validationWorkAdmissionOutcome = iota
	validationWorkProcessedSynchronously
	validationWorkShedUntrusted
	validationWorkShedTrusted
	validationWorkStopped
)

const validationSaturationLogInterval = 64

func (r *Router) submitValidationWork(work validationWork) validationWorkAdmissionOutcome {
	if r.validationWork != nil && r.validationWork.running() {
		switch r.validationWork.submit(work) {
		case validationQueueAccepted:
			return validationWorkQueued
		case validationQueueStopped:
			return validationWorkStopped
		}
		if !work.trusted {
			count := r.validationShedUntrusted.Add(1)
			r.logUntrustedValidationSaturation("job", count)
			return validationWorkShedUntrusted
		}

		count := r.validationShedTrusted.Add(1)
		r.logTrustedValidationSaturation(work.origin.PeerID, count)
		return validationWorkShedTrusted
	}

	dequeuedAt := time.Now()
	result := validationWorkResult{
		validation:   work.validation,
		origin:       work.origin,
		trusted:      work.trusted,
		trustChecked: true,
		ingress: validationIngressTiming{
			receivedAt:       work.ingress.receivedAt,
			handlerStartedAt: work.ingress.handlerStartedAt,
			enqueuedAt:       work.ingress.enqueuedAt,
			dequeuedAt:       dequeuedAt,
		},
	}
	result.err = r.adaptor.VerifyValidation(work.validation)
	result.ingress.verifiedAt = time.Now()
	r.handleValidationWorkResult(result)
	return validationWorkProcessedSynchronously
}

func (r *Router) logUntrustedValidationSaturation(stage string, count uint64) {
	if count != 1 && count%validationSaturationLogInterval != 0 {
		return
	}
	r.logger.Warn("untrusted validation verifier saturated",
		"stage", stage,
		"dropped", count)
}

func (r *Router) logTrustedValidationSaturation(peerID, count uint64) {
	if count != 1 && count%validationSaturationLogInterval != 0 {
		return
	}
	r.logger.Warn("trusted validation verifier saturated",
		"peer", peerID,
		"dropped", count)
}

func (r *Router) handleValidationWorkResult(result validationWorkResult) {
	handlerStarted := time.Now()
	engineElapsed := time.Duration(0)
	outcome := "unprocessed"
	defer func() {
		r.logSlowValidationIngress(result, handlerStarted, time.Now(), engineElapsed, outcome)
	}()
	defer result.permit.release()
	if result.err != nil {
		outcome = "invalid-signature"
		r.logger.Info("invalid validation signature",
			"t", "consensus",
			"event", "validation-invalid-signature",
			"error", result.err,
			"peer", result.origin.PeerID)
		r.gossip.IncPeerBadData(result.origin.PeerID, "validation-invalid-signature")
		return
	}

	processor, ok := r.engine.(consensus.VerifiedValidationProcessor)
	if !ok {
		outcome = "unsupported"
		return
	}
	engineStarted := time.Now()
	disposition, err := processor.ProcessVerifiedValidation(result.validation, result.origin)
	engineElapsed = time.Since(engineStarted)
	if err != nil {
		outcome = "engine-rejected"
		r.logger.Info("engine rejected verified validation",
			"t", "consensus",
			"event", "validation-rejected",
			"error", err,
			"peer", result.origin.PeerID)
		return
	}
	if r.manifests != nil {
		if wire := r.manifests.NoteKeyUse([33]byte(result.validation.SigningPubKey)); len(wire) != 0 {
			r.relayManifests([][]byte{wire})
		}
	}
	outcome = disposition.Status.String()

	if disposition.Status == consensus.ValidationMultiple ||
		disposition.Status == consensus.ValidationConflicting {
		level := slog.LevelError
		if !disposition.Trusted {
			level = slog.LevelInfo
		}
		r.logger.Log(context.Background(), level, "byzantine validation detected",
			"t", "consensus",
			"event", "byzantine-validation",
			"reason", disposition.Status.String(),
			"trusted", disposition.Trusted,
			"peer", result.origin.PeerID)
	}

	r.logger.Debug("inbound validation processed",
		"t", "consensus",
		"event", "validation-recv",
		"peer", result.origin.PeerID,
		"seq", result.validation.LedgerSeq,
		"status", disposition.Status.String(),
		"hash_short", fmt.Sprintf("%x", result.validation.LedgerID[:8]))

	if disposition.AcquireEligible() {
		r.catchupReplay.maybeAcquireFromValidation(result.validation, result.origin.PeerID)
	}
	if disposition.Relay {
		if err := r.gossip.RelayValidation(result.validation, result.origin.PeerID); err != nil {
			r.logger.Debug("failed to relay validation",
				"error", err,
				"peer", result.origin.PeerID)
		}
	}
}

func (r *Router) handleLegacyValidation(
	validation *consensus.Validation,
	originPeer uint64,
	peerID peermanagement.PeerID,
) {
	if err := r.engine.OnValidation(validation, originPeer); err != nil {
		var bv *consensus.ByzantineValidationError
		if errors.As(err, &bv) {
			level := slog.LevelError
			if !bv.Trusted {
				level = slog.LevelInfo
			}
			r.logger.Log(context.Background(), level, "byzantine validation detected",
				"t", "consensus",
				"event", "byzantine-validation",
				"reason", bv.Reason,
				"trusted", bv.Trusted,
				"peer", peerID)
			return
		}
		r.logger.Info("engine rejected validation",
			"t", "consensus",
			"event", "validation-rejected",
			"error", err.Error(),
			"peer", peerID)
		return
	}
	r.catchupReplay.maybeAcquireFromValidation(validation, originPeer)
}

func (r *Router) validationPeerContext(
	peerID peermanagement.PeerID,
) (consensus.ValidationOrigin, peermanagement.PeerTracking) {
	origin := consensus.ValidationOrigin{PeerID: uint64(peerID)}
	tracking := peermanagement.PeerTrackingUnknown
	view, ok := r.peerSessions.(interface {
		Peers() []peermanagement.PeerInfo
	})
	if !ok {
		return origin, tracking
	}
	for _, peer := range view.Peers() {
		if peer.ID != peerID {
			continue
		}
		tracking = peer.Tracking
		origin.Cluster = r.isClusterPeer(peerID)
		break
	}
	return origin, tracking
}

func (r *Router) isClusterPeer(peerID peermanagement.PeerID) bool {
	if r == nil || r.overlay == nil || r.overlay.Cluster() == nil {
		return false
	}
	view, ok := r.peerSessions.(interface {
		Peers() []peermanagement.PeerInfo
	})
	if !ok {
		return false
	}
	for _, peer := range view.Peers() {
		if peer.ID != peerID || len(peer.PublicKeyBytes) == 0 {
			continue
		}
		_, ok := r.overlay.Cluster().Member(peer.PublicKeyBytes)
		return ok
	}
	return false
}

func (r *Router) isLoadedLocal() bool {
	if r.adaptor == nil || r.adaptor.LedgerService() == nil {
		return false
	}
	feeTrack := r.adaptor.LedgerService().FeeTrack()
	return feeTrack != nil && feeTrack.IsLoadedLocal()
}

// resolveMasterNodeID looks the inbound signing pubkey up in the
// manifest cache and, when a manifest binds it to a master pubkey,
// rewrites *nid to CalcNodeID(masterKey). In the absence of a manifest
// mapping the parser's initial CalcNodeID(signingKey) value is
// preserved untouched, so non-rotated validators still round-trip
// through the engine on the signing-derived NodeID.
//
// Without a manifest cache, the signing-derived NodeID is retained.
func (r *Router) resolveMasterNodeID(nid *consensus.NodeID, signing consensus.SigningPubKey) {
	if r.manifests == nil {
		return
	}
	master := r.manifests.GetMasterKey([33]byte(signing))
	// GetMasterKey returns the input unchanged when no manifest has
	// bound this signing key to a master — leave nid alone in that
	// case so we don't redundantly rehash.
	if master == [33]byte(signing) {
		return
	}
	*nid = consensus.CalcNodeID(master)
}

// validateProposeBounds returns ("", true) when the decoded ProposeSet
// is within bounds; returns (field_label, false) on the first violation
// so the caller can attribute the charge with a specific reason.
func validateProposeBounds(p *message.ProposeSet) (string, bool) {
	if p == nil {
		return "nil", false
	}
	if len(p.PreviousLedger) != 32 {
		return "prev-ledger-size", false
	}
	if len(p.CurrentTxHash) != 32 {
		return "txset-size", false
	}
	if n := len(p.Signature); n < signatureMinLen || n > signatureMaxLen {
		return "sig-size", false
	}
	// Proposal pubkeys must be compressed secp256k1 (0x02/0x03 prefix).
	// ed25519 validators (0xED prefix) are not allowed in propose-set.
	// The length-only check would pass a 33-byte ed25519 key (0xED || 32
	// bytes), letting the peer slip through without attribution, so the
	// prefix gate runs alongside the size gate.
	if len(p.NodePubKey) != 33 {
		return "pubkey-size", false
	}
	if p.NodePubKey[0] != 0x02 && p.NodePubKey[0] != 0x03 {
		return "pubkey-type", false
	}
	return "", true
}

// validateValidationBounds returns ("", true) when the parsed
// Validation has sane lengths on the post-decode struct fields. Same
// attribution contract as validateProposeBounds.
func validateValidationBounds(v *consensus.Validation) (string, bool) {
	if v == nil {
		return "nil", false
	}
	if v.LedgerID == (consensus.LedgerID{}) {
		return "ledger-hash-zero", false
	}
	if v.SigningPubKey == (consensus.SigningPubKey{}) {
		return "signing-pubkey-zero", false
	}
	if n := len(v.Signature); n < signatureMinLen || n > signatureMaxLen {
		return "sig-size", false
	}
	return "", true
}

type transactionDispatchResult struct {
	charge        resource.Charge
	chargeContext string
	submitResult  openledger.Result
	submitError   error
	deferred      bool
	relayed       bool
}

func (r *Router) handleTransaction(msg *peermanagement.InboundMessage) (dispatch transactionDispatchResult) {
	jobPhase := false
	var jobHash [32]byte
	defer r.recoverTransactionFrame(msg, &jobPhase, &jobHash)
	r.noteTransactionFrame(msg.ReceivedAt)

	// Frames fanned out from a TMTransactions batch arrive already
	// decoded in Tx; only wire-sourced frames need decoding from Payload.
	txMsg := msg.Tx
	if txMsg == nil {
		decoded, err := message.Decode(message.TypeTransaction, msg.Payload)
		if err != nil {
			r.logger.Warn("failed to decode transaction", "error", err, "peer", msg.PeerID)
			dispatch.submitResult = openledger.ResultFailure
			dispatch.submitError = err
			dispatch.charge = resource.FeeInvalidData()
			dispatch.chargeContext = "transaction-decode"
			msg.SelectPeerCharge(dispatch.charge, dispatch.chargeContext)
			return dispatch
		}
		var ok bool
		txMsg, ok = decoded.(*message.Transaction)
		if !ok {
			r.logger.Warn("decoded transaction has unexpected type",
				"peer", msg.PeerID,
				"got", fmt.Sprintf("%T", decoded))
			dispatch.submitResult = openledger.ResultFailure
			dispatch.submitError = fmt.Errorf("decoded transaction has unexpected type %T", decoded)
			dispatch.charge = resource.FeeInvalidData()
			dispatch.chargeContext = "transaction-type"
			msg.SelectPeerCharge(dispatch.charge, dispatch.chargeContext)
			return dispatch
		}
	}

	blob := transactionFromMessage(txMsg)
	if len(blob) == 0 {
		r.logger.Warn("inbound transaction has empty blob",
			"peer", msg.PeerID,
			"status", txMsg.Status)
		dispatch.submitResult = openledger.ResultFailure
		dispatch.submitError = errors.New("inbound transaction has empty blob")
		dispatch.charge = resource.FeeInvalidData()
		dispatch.chargeContext = "transaction-empty"
		msg.SelectPeerCharge(dispatch.charge, dispatch.chargeContext)
		return dispatch
	}
	prepared := r.prepareTransaction(blob)
	if prepared.err != nil {
		dispatch.submitResult = openledger.ResultFailure
		dispatch.submitError = prepared.err
		dispatch.charge = resource.FeeInvalidData()
		dispatch.chargeContext = "transaction-invalid-data"
		msg.SelectPeerCharge(dispatch.charge, dispatch.chargeContext)
		return dispatch
	}
	admission := prepared.admission
	jobHash = admission.hash
	if admission.innerBatch {
		dispatch.charge = resource.FeeModerateBurdenPeer()
		dispatch.chargeContext = "inner batch txn"
		msg.SelectPeerCharge(dispatch.charge, dispatch.chargeContext)
		return dispatch
	}
	var validatedRules, openRules *amendment.Rules
	validatedAdmission := false
	if r.adaptor != nil {
		validatedRules, openRules, validatedAdmission = r.adaptor.peerSignatureSnapshot()
	}
	roleBearing := admission.roleBearing
	admittedBad := false
	if r.txSeen != nil {
		shouldProcess, bad := r.txSeen.claimWithSignatureContexts(
			admission.hash,
			uint64(msg.PeerID),
			roleBearing,
			validatedRules,
			openRules,
			validatedAdmission,
		)
		if !shouldProcess {
			r.txIngressStats.deduped.Add(1)
			if bad {
				dispatch.charge = resource.FeeUselessData()
				dispatch.chargeContext = "transaction-known-bad"
				msg.SelectPeerCharge(dispatch.charge, dispatch.chargeContext)
			}
			return dispatch
		}
		admittedBad = bad
	}
	if admission.hasLastLedgerSequence &&
		r.adaptor != nil && r.adaptor.ledgerService != nil &&
		admission.lastLedgerSequence < r.adaptor.ledgerService.GetValidatedLedgerIndex() {
		if r.txSeen != nil {
			r.txSeen.markBad(admission.hash)
		}
		dispatch.charge = resource.FeeUselessData()
		dispatch.chargeContext = "transaction-expired"
		msg.ChargePeer(dispatch.charge, dispatch.chargeContext)
		return dispatch
	}
	if admittedBad {
		dispatch.charge = resource.FeeInvalidSignature()
		dispatch.chargeContext = "transaction-known-bad-signature"
		msg.ChargePeer(dispatch.charge, dispatch.chargeContext)
		return dispatch
	}
	pending, pendingErr := r.parseAdmittedTransaction(prepared)
	if pendingErr != nil {
		dispatch.submitResult = openledger.ResultFailure
		dispatch.submitError = pendingErr
		dispatch.charge = resource.FeeInvalidData()
		dispatch.chargeContext = "transaction-invalid-data"
		msg.SelectPeerCharge(dispatch.charge, dispatch.chargeContext)
		return dispatch
	}
	jobPhase = true
	canonicalBlob := pending.Blob
	if validatedAdmission {
		if err := r.adaptor.validatePeerSignature(pending, validatedRules); err != nil {
			dispatch.submitResult = openledger.ResultFailure
			dispatch.submitError = err
			if r.txSeen != nil {
				if errors.Is(err, txengine.ErrInvalidSignature) {
					if roleBearing {
						r.txSeen.markBadSignature(pending.Hash, validatedRules)
					} else {
						r.txSeen.markBad(pending.Hash)
					}
				}
			}
			dispatch.charge = resource.FeeInvalidSignature()
			dispatch.chargeContext = "transaction-invalid-signature"
			msg.ChargePeer(dispatch.charge, dispatch.chargeContext)
			return dispatch
		}
		if reason := tx.TransactionLocalChecksFailureReason(pending.Parsed); reason != "" {
			dispatch.submitResult = openledger.ResultFailure
			dispatch.submitError = fmt.Errorf("%w: %s", ledgerservice.ErrInvalidLocalTransaction, reason)
			if r.txSeen != nil && (!roleBearing || signatureCleanupEra(validatedRules)) {
				r.txSeen.markBad(pending.Hash)
			}
			dispatch.charge = resource.FeeInvalidSignature()
			dispatch.chargeContext = "transaction-local-checks"
			msg.ChargePeer(dispatch.charge, dispatch.chargeContext)
			return dispatch
		}
	}

	// Peer-relay path — the originating peer manages its own resends,
	// so we don't pin the blob in our LocalTxs held pool.
	outcome, err := r.adaptor.SubmitPendingTxOwned(pending, false)
	dispatch.submitResult = outcome.Class
	dispatch.submitError = err
	dispatch.deferred = outcome.Queued
	if errors.Is(err, txengine.ErrInvalidSignature) {
		if r.txSeen != nil {
			if roleBearing {
				var verificationErr *ledgerservice.SignatureVerificationError
				if errors.As(err, &verificationErr) {
					r.txSeen.markBadSignature(pending.Hash, verificationErr.Rules)
				}
			} else {
				r.txSeen.markBad(pending.Hash)
			}
		}
		dispatch.charge = resource.FeeInvalidSignature()
		dispatch.chargeContext = "transaction-invalid-signature"
		msg.ChargePeer(dispatch.charge, dispatch.chargeContext)
	} else if errors.Is(err, ledgerservice.ErrInvalidLocalTransaction) {
		if r.txSeen != nil &&
			(!roleBearing || signatureCleanupEra(validatedRules)) {
			r.txSeen.markBad(pending.Hash)
		}
		dispatch.charge = resource.FeeInvalidSignature()
		dispatch.chargeContext = "transaction-local-checks"
		msg.ChargePeer(dispatch.charge, dispatch.chargeContext)
	}
	// Relay immediately on the inbound job, not one ledger later via
	// OpenLedger.Accept's once-per-LCL callback; that one-ledger lag is a
	// direct contributor to tx-propagation latency.
	//
	// Gate: relay only for the applied-or-terQUEUED case. openledger.Submit
	// folds both terQUEUED and tec into ResultSuccess, so ResultSuccess is
	// the exact superset that should relay. ResultRetry (non-queued ter*)
	// and ResultFailure (tef/tem/tel) do NOT relay.
	if err == nil && outcome.Class == openledger.ResultSuccess {
		// Debug, not Info: at thousands of tx/s an unconditional Info write here
		// is a per-transaction blocking syscall on the submit hot path.
		r.logger.Debug("inbound tx accepted into pending pool",
			"t", "consensus",
			"event", "tx-inbound",
			"peer", msg.PeerID,
			"blob_size", len(canonicalBlob),
			"status", txMsg.Status,
		)
		r.relayTransaction(r.transactionRelaySkip(pending.Hash, msg.PeerID), canonicalBlob, outcome.Queued)
		dispatch.relayed = true
	} else {
		r.logger.Debug("inbound tx rejected by pending pool",
			"t", "consensus",
			"event", "tx-inbound-rejected",
			"peer", msg.PeerID,
			"blob_size", len(canonicalBlob),
			"status", txMsg.Status,
			"result", outcome.Class,
			"error", err,
		)
	}
	return dispatch
}

func transactionHasRoleSignature(transaction tx.Transaction) bool {
	if transaction == nil || transaction.GetCommon() == nil {
		return false
	}
	common := transaction.GetCommon()
	return common.FieldPresent("CounterpartySignature", common.CounterpartySignature != nil) ||
		common.FieldPresent("SponsorSignature", common.SponsorSignature != nil)
}

func (r *Router) transactionRelaySkip(
	hash [32]byte,
	origin peermanagement.PeerID,
) map[peermanagement.PeerID]struct{} {
	toSkip := map[peermanagement.PeerID]struct{}{origin: {}}
	if r.txSeen == nil {
		return toSkip
	}
	for peerID := range r.txSeen.releasePeers(hash) {
		toSkip[peermanagement.PeerID(peerID)] = struct{}{}
	}
	return toSkip
}

// relayTransaction rebroadcasts an accepted peer-originated TMTransaction,
// excluding peers known to already hold it.
//
// The outbound wire shape: status normalized to tsCURRENT (the inbound
// peer's claimed status is informational only) and receivetimestamp
// freshly stamped from the local Ripple clock.
//
// Overlay.RelayTransactionSkipping applies reduce-relay peer selection: the
// full frame goes to a subset of peers and the rest learn of the tx via the
// TMHaveTransactions announce.
func (r *Router) relayTransaction(toSkip map[peermanagement.PeerID]struct{}, blob []byte, deferred bool) {
	if r.overlay == nil {
		return
	}
	out := relayTransactionMessage(blob, deferred)
	frame, err := message.EncodeFrame(out)
	if err != nil {
		r.logger.Warn("relay transaction encode failed", "error", err)
		return
	}
	// Reduce-relay peer selection derives the transaction ID from the wire
	// frame itself. If the frame cannot be decoded, the overlay falls back to
	// full relay rather than announcing an unfulfillable hash.
	r.overlay.RelayTransactionSkipping(toSkip, frame)
}

func relayTransactionMessage(blob []byte, deferred bool) *message.Transaction {
	return &message.Transaction{
		RawTransaction:   blob,
		Status:           message.TxStatusCurrent,
		ReceiveTimestamp: uint64(protocol.RippleSeconds(time.Now())),
		Deferred:         deferred,
	}
}

func (r *Router) handleHaveSet(msg *peermanagement.InboundMessage) {
	decoded, err := message.Decode(message.TypeHaveSet, msg.Payload)
	if err != nil {
		r.logger.Warn("failed to decode have_set", "error", err, "peer", msg.PeerID)
		return
	}
	hts, ok := decoded.(*message.HaveTransactionSet)
	if !ok {
		return
	}

	txSetID, status, err := haveSetFromMessage(hts)
	if err != nil {
		r.gossip.IncPeerBadData(uint64(msg.PeerID), "have-set-hashsize")
		return
	}

	if status == message.TxSetStatusHave {
		// Record the advertisement so an inbound GetLedger we can't satisfy
		// can be relayed to this peer (rippled getPeerWithTree).
		if !r.txSetNet.NotePeerHasTxSet(uint64(msg.PeerID), [32]byte(txSetID)) {
			r.gossip.IncPeerBadData(uint64(msg.PeerID), "have-set-duplicate")
			return
		}
		r.logger.Debug("peer has txset", "txset", txSetID, "peer", msg.PeerID)
	}
}
