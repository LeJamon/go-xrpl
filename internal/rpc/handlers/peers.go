package handlers

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
)

// PeersMethod returns peers from ctx.PeerSource (rippled Peers.cpp).
// Empty list when no source is wired (standalone mode). The "cluster"
// field mirrors rippled's doPeers (Peers.cpp:59-80) which always emits
// an object — empty when no [cluster_nodes] are configured.
type PeersMethod struct{ adminHandler }

func (m *PeersMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	var (
		peers   []map[string]any
		cluster map[string]any
	)
	if ctx.PeerSource != nil {
		peers = ctx.PeerSource.PeersJSON()
		cluster = ctx.PeerSource.ClusterJSON()
	}
	if peers == nil {
		peers = []map[string]any{}
	}
	if cluster == nil {
		cluster = map[string]any{}
	}
	if ctx.ApiVersion == types.ApiVersion1 {
		peers = slices.Clone(peers)
		for i, peer := range peers {
			var sanity string
			switch peer["track"] {
			case "diverged":
				sanity = "insane"
			case "unknown":
				sanity = "unknown"
			default:
				continue
			}
			peers[i] = maps.Clone(peer)
			peers[i]["sanity"] = sanity
		}
	}
	return map[string]any{
		"peers":   peers,
		"cluster": cluster,
	}, nil
}

// PeerReservationsAddMethod handles the peer_reservations_add RPC method.
// Mirrors rippled Reservations.cpp doPeerReservationsAdd: inserts or replaces a
// reservation for a base58 NodePublic key, returning the previous reservation
// (if any) under "previous". Empty result when no overlay is wired.
type PeerReservationsAddMethod struct{ adminHandler }

func (m *PeerReservationsAddMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	fields, rpcErr := objectParams(params)
	if rpcErr != nil {
		return nil, rpcErr
	}

	pkStr, rpcErr := requiredStringField(fields, "public_key")
	if rpcErr != nil {
		return nil, rpcErr
	}
	desc, rpcErr := optionalStringField(fields, "description")
	if rpcErr != nil {
		return nil, rpcErr
	}

	key, rpcErr := parseNodePublic(pkStr)
	if rpcErr != nil {
		return nil, rpcErr
	}

	result := map[string]any{}
	if ctx.Services != nil && ctx.Services.PeerReservationAdd() != nil {
		prevDesc, replaced, err := ctx.Services.PeerReservationAdd()(key, desc)
		if err != nil {
			return nil, rpcInternalError("peer_reservations_add: persisting reservation failed", err)
		}
		if replaced {
			result["previous"] = reservationJSON(key, prevDesc)
		}
	}
	return result, nil
}

// PeerReservationsDelMethod handles the peer_reservations_del RPC method.
// Mirrors rippled doPeerReservationsDel: removes a reservation by base58
// NodePublic key, returning the erased reservation (if any) under "previous".
type PeerReservationsDelMethod struct{ adminHandler }

func (m *PeerReservationsDelMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	fields, rpcErr := objectParams(params)
	if rpcErr != nil {
		return nil, rpcErr
	}

	pkStr, rpcErr := requiredStringField(fields, "public_key")
	if rpcErr != nil {
		return nil, rpcErr
	}

	key, rpcErr := parseNodePublic(pkStr)
	if rpcErr != nil {
		return nil, rpcErr
	}

	result := map[string]any{}
	if ctx.Services != nil && ctx.Services.PeerReservationDel() != nil {
		prevDesc, existed, err := ctx.Services.PeerReservationDel()(key)
		if err != nil {
			return nil, rpcInternalError("peer_reservations_del: persisting reservation failed", err)
		}
		if existed {
			result["previous"] = reservationJSON(key, prevDesc)
		}
	}
	return result, nil
}

// PeerReservationsListMethod handles the peer_reservations_list RPC method.
// Mirrors rippled doPeerReservationsList: returns all reservations under
// "reservations". Empty when no overlay is wired.
type PeerReservationsListMethod struct{ adminHandler }

func (m *PeerReservationsListMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	reservations := make([]any, 0)
	if ctx.Services != nil && ctx.Services.PeerReservationList() != nil {
		entries := ctx.Services.PeerReservationList()()
		// Rippled's PeerReservationTable::list() sorts ascending by nodeId
		// (PeerReservationTable.cpp:57) so the wire order is deterministic.
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].NodePublic < entries[j].NodePublic
		})
		for _, r := range entries {
			reservations = append(reservations, reservationJSON(r.NodePublic, r.Description))
		}
	}
	return map[string]any{
		"reservations": reservations,
	}, nil
}

// objectParams decodes the request params into a field map. Absent params are
// treated as an empty object so that missing required fields are diagnosed by
// requiredStringField rather than here.
func objectParams(params json.RawMessage) (map[string]json.RawMessage, *rpcerrors.RpcError) {
	fields := map[string]json.RawMessage{}
	if len(params) == 0 {
		return fields, nil
	}
	if err := json.Unmarshal(params, &fields); err != nil {
		return nil, rpcerrors.RpcErrorInvalidParams(fmt.Sprintf("Invalid parameters: %v", err))
	}
	return fields, nil
}

// requiredStringField mirrors rippled's missing_field_error / expected_field_error
// pattern: absent field → missing_field_error, present-but-not-string →
// expected_field_error(name, "a string").
func requiredStringField(fields map[string]json.RawMessage, name string) (string, *rpcerrors.RpcError) {
	raw, ok := fields[name]
	if !ok {
		return "", rpcerrors.RpcErrorMissingField(name)
	}
	s, isString := strictJsonCppString(raw)
	if !isString {
		return "", rpcerrors.RpcErrorExpectedField(name, "a string")
	}
	return s, nil
}

// optionalStringField returns "" when the field is absent and an
// expected_field_error when present but not a string, matching rippled's
// "if field F is present, make sure it has type T" handling.
func optionalStringField(fields map[string]json.RawMessage, name string) (string, *rpcerrors.RpcError) {
	raw, ok := fields[name]
	if !ok {
		return "", nil
	}
	s, isString := strictJsonCppString(raw)
	if !isString {
		return "", rpcerrors.RpcErrorExpectedField(name, "a string")
	}
	return s, nil
}

// parseNodePublic validates a base58 NodePublic key and returns its canonical
// encoding (matching what the overlay stores), mirroring rippled's
// parseBase58<PublicKey>(TokenType::NodePublic, ...): a key that fails to decode,
// has the wrong length, or carries an invalid key-type byte yields
// rpcPUBLIC_MALFORMED (Reservations.cpp:73-74).
func parseNodePublic(publicKey string) (string, *rpcerrors.RpcError) {
	raw, err := addresscodec.DecodeNodePublicKey(publicKey)
	if err != nil || !validPublicKeyType(raw) {
		return "", rpcerrors.RpcErrorPublicMalformed()
	}
	canonical, err := addresscodec.EncodeNodePublicKey(raw)
	if err != nil {
		return "", rpcerrors.RpcErrorPublicMalformed()
	}
	return canonical, nil
}

// validPublicKeyType mirrors rippled's publicKeyType (PublicKey.cpp:224-236):
// 33 bytes with a leading byte of 0xED (ed25519) or 0x02/0x03 (secp256k1).
func validPublicKeyType(raw []byte) bool {
	return len(raw) == 33 && (raw[0] == 0xED || raw[0] == 0x02 || raw[0] == 0x03)
}

// reservationJSON renders a reservation the way rippled's PeerReservation::toJson
// does: a "node" key plus an optional "description".
func reservationJSON(nodePublic, description string) map[string]any {
	entry := map[string]any{"node": nodePublic}
	if description != "" {
		entry["description"] = description
	}
	return entry
}
