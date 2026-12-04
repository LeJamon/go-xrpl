package message

import (
	"iter"

	"github.com/LeJamon/go-xrpl/internal/peermanagement/proto"
	"google.golang.org/protobuf/encoding/protowire"
)

// ReplayDeltaView borrows the wire frame until processing admission permits
// transaction decoding. The caller must retain the frame while using the view.
type ReplayDeltaView struct {
	Response         ReplayDeltaResponse
	TransactionCount int
	TransactionBytes int
	payload          []byte
}

func InspectReplayDelta(payload []byte) (*ReplayDeltaView, error) {
	if err := ValidatePayload(TypeReplayDeltaResponse, payload); err != nil {
		return nil, err
	}
	view := &ReplayDeltaView{payload: payload}
	for field, raw := range replayFields(payload) {
		switch {
		case field.number == 1 && field.typ == protowire.BytesType:
			view.Response.LedgerHash, _ = protowire.ConsumeBytes(raw)
		case field.number == 2 && field.typ == protowire.BytesType:
			view.Response.LedgerHeader, _ = protowire.ConsumeBytes(raw)
		case field.number == 3 && field.typ == protowire.BytesType:
			leaf, _ := protowire.ConsumeBytes(raw)
			view.TransactionCount++
			view.TransactionBytes += len(leaf)
		case field.number == 4 && field.typ == protowire.VarintType:
			value, _ := protowire.ConsumeVarint(raw)
			if _, known := proto.TMReplyError_name[int32(value)]; known {
				view.Response.Error = ReplyError(value)
				view.Response.ErrorSet = true
			}
		}
	}
	return view, nil
}

func (v *ReplayDeltaView) Transactions(yield func([]byte) bool) {
	for field, raw := range replayFields(v.payload) {
		if field.number == 3 && field.typ == protowire.BytesType {
			leaf, _ := protowire.ConsumeBytes(raw)
			if !yield(leaf) {
				return
			}
		}
	}
}

type replayField struct {
	number protowire.Number
	typ    protowire.Type
}

// replayFields walks a frame that has passed ValidatePayload.
func replayFields(payload []byte) iter.Seq2[replayField, []byte] {
	return func(yield func(replayField, []byte) bool) {
		for len(payload) > 0 {
			n, typ, tagLen := protowire.ConsumeTag(payload)
			value := payload[tagLen:]
			size := protowire.ConsumeFieldValue(n, typ, value)
			if !yield(replayField{n, typ}, value[:size]) {
				return
			}
			payload = value[size:]
		}
	}
}
