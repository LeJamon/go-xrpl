package peermanagement

import "github.com/LeJamon/go-xrpl/internal/peermanagement/message"

// inboundLane is the per-peer queue a received frame enters before the
// overlay event loops consume it. Every lane but laneGeneral applies
// backpressure to the peer read loop; laneGeneral drops and counts when
// full. A lane whose channel is not wired falls back to laneGeneral.
type inboundLane uint8

const (
	laneGeneral inboundLane = iota
	laneManifests
	laneConsensus
	laneConsensusControl
	laneAcquisition
)

// overlayRoute is where the overlay forwards a message after its own
// handler, if any, has run.
type overlayRoute uint8

const (
	// routeGeneral is the best-effort o.messages lane.
	routeGeneral overlayRoute = iota
	// routeNone means the overlay's own handler consumes the message.
	routeNone
	routeTransaction
	routeLedgerData
	routeConsensus
	routeConsensusControl
)

// featureGate refuses a message from a peer that did not negotiate feature
// (and, when localTxReduceRelay is set, also when tx reduce-relay is off
// locally). A refused message is dropped and charged FeeMalformedRequest
// under reason before any handler runs.
type featureGate struct {
	feature            Feature
	localTxReduceRelay bool
	reason             string
}

// messageDescriptor declares the per-type dispatch policy of one wire
// message type. The wire codec, payload cap and collection limits live in
// the message package's codec table.
type messageDescriptor struct {
	lane  inboundLane
	route overlayRoute
	gate  *featureGate
	// handle is the overlay's own handler, run before forwarding to route.
	handle   func(*Overlay, Event)
	outbound OutboundSendClass
	traffic  TrafficCategory
}

// unlistedMessage is the policy for a type code without a descriptor. The
// peer read loop already discards frames of types the codec table does not
// know, so this only applies to events injected past that check.
var unlistedMessage = messageDescriptor{
	lane:     laneGeneral,
	route:    routeGeneral,
	outbound: OutboundClassOrdinary,
	traffic:  CategoryUnknown,
}

func ledgerReplayGate(reason string) *featureGate {
	return &featureGate{feature: FeatureLedgerReplay, reason: reason}
}

// messageDescriptors is indexed by message type; a nil slot is unlisted.
var messageDescriptors []*messageDescriptor

// The handlers reach describeMessage through the send path, so a
// package-level initializer would be an initialization cycle.
func init() {
	messageDescriptors = []*messageDescriptor{
		message.TypeManifests: {
			lane:     laneManifests,
			route:    routeGeneral,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryManifests,
		},
		message.TypePing: {
			lane:     laneGeneral,
			route:    routeNone,
			handle:   (*Overlay).handlePingMessage,
			outbound: OutboundClassControl,
			traffic:  CategoryBase,
		},
		message.TypeCluster: {
			lane:     laneGeneral,
			route:    routeNone,
			handle:   (*Overlay).handleClusterMessage,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryCluster,
		},
		message.TypeEndpoints: {
			lane:     laneGeneral,
			route:    routeNone,
			handle:   (*Overlay).handleEndpointsMessage,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryOverlay,
		},
		message.TypeTransaction: {
			lane:     laneGeneral,
			route:    routeTransaction,
			handle:   (*Overlay).handleTransactionMessage,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryTransaction,
		},
		message.TypeGetLedger: {
			lane:     laneGeneral,
			route:    routeGeneral,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryUnknown,
		},
		message.TypeLedgerData: {
			lane:     laneAcquisition,
			route:    routeLedgerData,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryUnknown,
		},
		message.TypeProposeLedger: {
			lane:     laneConsensus,
			route:    routeConsensus,
			outbound: OutboundClassConsensus,
			traffic:  CategoryProposal,
		},
		// The overlay refreshes per-peer ledger state and peer_status before the
		// router sees the same frame.
		message.TypeStatusChange: {
			lane:     laneConsensusControl,
			route:    routeConsensusControl,
			handle:   (*Overlay).handleStatusChange,
			outbound: OutboundClassControl,
			traffic:  CategoryBase,
		},
		message.TypeHaveSet: {
			lane:     laneConsensusControl,
			route:    routeConsensusControl,
			outbound: OutboundClassControl,
			traffic:  CategoryUnknown,
		},
		message.TypeValidation: {
			lane:     laneConsensus,
			route:    routeConsensus,
			outbound: OutboundClassConsensus,
			traffic:  CategoryValidation,
		},
		message.TypeGetObjects: {
			lane:     laneAcquisition,
			route:    routeNone,
			handle:   (*Overlay).handleGetObjectsMessage,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryUnknown,
		},
		// Accepted without a vpReduceRelay gate, as rippled does: the feature
		// governs what we send, and applying a squelch only suppresses our own
		// relaying.
		message.TypeSquelch: {
			lane:     laneGeneral,
			route:    routeNone,
			handle:   (*Overlay).handleSquelchMessage,
			outbound: OutboundClassControl,
			traffic:  CategorySquelch,
		},
		message.TypeValidatorListCollection: {
			lane:     laneConsensus,
			route:    routeConsensus,
			outbound: OutboundClassConsensus,
			traffic:  CategoryValidatorList,
		},
		message.TypeProofPathReq: {
			lane:     laneGeneral,
			route:    routeNone,
			gate:     ledgerReplayGate("proof path request disabled"),
			handle:   (*Overlay).dispatchProofPathRequest,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryProofPathRequest,
		},
		message.TypeProofPathResponse: {
			lane:     laneAcquisition,
			route:    routeLedgerData,
			gate:     ledgerReplayGate("proof path response disabled"),
			outbound: OutboundClassOrdinary,
			traffic:  CategoryProofPathResponse,
		},
		message.TypeReplayDeltaReq: {
			lane:     laneGeneral,
			route:    routeNone,
			gate:     ledgerReplayGate("replay delta request disabled"),
			handle:   (*Overlay).dispatchReplayDeltaRequest,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryReplayDeltaRequest,
		},
		message.TypeReplayDeltaResponse: {
			lane:     laneAcquisition,
			route:    routeLedgerData,
			gate:     ledgerReplayGate("replay delta response disabled"),
			outbound: OutboundClassOrdinary,
			traffic:  CategoryReplayDeltaResponse,
		},
		message.TypeHaveTransactions: {
			lane:  laneGeneral,
			route: routeNone,
			gate: &featureGate{
				feature:            FeatureTxReduceRelay,
				localTxReduceRelay: true,
				reason:             "have-transactions-unnegotiated",
			},
			handle:   (*Overlay).handleHaveTransactionsMessage,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryHaveTransactions,
		},
		message.TypeTransactions: {
			lane:  laneGeneral,
			route: routeNone,
			gate: &featureGate{
				feature:            FeatureTxReduceRelay,
				localTxReduceRelay: true,
				reason:             "transactions-batch-unnegotiated",
			},
			handle:   (*Overlay).handleTransactionsBatchMessage,
			outbound: OutboundClassOrdinary,
			traffic:  CategoryRequestedTransactions,
		},
	}
}

func describeMessage(t message.MessageType) *messageDescriptor {
	if int(t) < len(messageDescriptors) {
		if d := messageDescriptors[t]; d != nil {
			return d
		}
	}
	return &unlistedMessage
}
