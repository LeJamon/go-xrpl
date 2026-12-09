package message

import "fmt"

// DecodeEndpointsForPeer validates an inbound TMEndpoints frame, entry cap
// included, before decoding it, so an oversized frame never makes the
// protobuf runtime allocate a repeated list that will be discarded.
func DecodeEndpointsForPeer(data []byte) (*Endpoints, error) {
	if len(data) > endpointMsgMax {
		return nil, fmt.Errorf("endpoints payload exceeds %d bytes", endpointMsgMax)
	}
	if _, err := scanWirePayload(TypeEndpoints, data, true); err != nil {
		return nil, fmt.Errorf("failed to preflight endpoints: %w", err)
	}

	decoded, err := codecs[TypeEndpoints].decodePayload(data)
	if err != nil {
		return nil, err
	}
	endpoints, ok := decoded.(*Endpoints)
	if !ok {
		return nil, fmt.Errorf("decoded endpoints has type %T", decoded)
	}
	return endpoints, nil
}
