// Package batchmemprotocol defines homogeneous batches of memory reads, writes
// and their replies. Each envelope occupies one transport slot.
package batchmemprotocol

import (
	"fmt"
	"math"

	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"
)

var (
	Protocol = messaging.DefineProtocol(
		messaging.RoleDef{Name: "requester", Sends: []any{BatchReadReq{}, BatchWriteReq{}}},
		messaging.RoleDef{Name: "responder", Sends: []any{
			memprotocol.DataReadyRsp{}, memprotocol.WriteDoneRsp{}, BatchDataReadyRsp{}, BatchWriteDoneRsp{},
		}},
	)
	Requester = Protocol.Role("requester")
	Responder = Protocol.Role("responder")
)

type memoryPayload interface {
	memprotocol.ReadReq | memprotocol.WriteReq | memprotocol.DataReadyRsp | memprotocol.WriteDoneRsp
}

// Member holds one scalar memory operation. The enclosing message owns the route.
type Member[T memoryPayload] struct {
	ID           uint64
	RspTo        uint64
	TrafficBytes int
	Payload      T
}

// Message restores the scalar message with the envelope's routing fields.
func (m Member[T]) Message(src, dst messaging.RemotePort) messaging.Msg {
	return messaging.Msg{
		ID: m.ID, Src: src, Dst: dst, RspTo: m.RspTo, TrafficBytes: m.TrafficBytes, Payload: m.Payload,
	}
}

// MarshalJSON uses the scalar protocol's registered type tag for each member.
func (m Member[T]) MarshalJSON() ([]byte, error) {
	return m.Message("", "").MarshalJSON()
}

// UnmarshalJSON checks the member's concrete tag before restoring its payload.
// For example, an empty write acknowledgment cannot decode as a data-ready reply.
func (m *Member[T]) UnmarshalJSON(data []byte) error {
	var msg messaging.Msg
	if err := msg.UnmarshalJSON(data); err != nil {
		return err
	}
	payload, ok := msg.Payload.(T)
	if !ok {
		return fmt.Errorf("batchmemprotocol: decoded member %T, expected %T", msg.Payload, m.Payload)
	}
	*m = Member[T]{ID: msg.ID, RspTo: msg.RspTo, TrafficBytes: msg.TrafficBytes, Payload: payload}
	return nil
}

type BatchReadReq struct {
	Members []Member[memprotocol.ReadReq] `json:"members"`
}

type BatchWriteReq struct {
	Members []Member[memprotocol.WriteReq] `json:"members"`
}

type BatchDataReadyRsp struct {
	Members []Member[memprotocol.DataReadyRsp] `json:"members"`
}

type BatchWriteDoneRsp struct {
	Members []Member[memprotocol.WriteDoneRsp] `json:"members"`
}

// NewReadReq packs ordinary reads to the same hop. Allocate a distinct message
// ID for each member and a fresh ID for the envelope.
func NewReadReq(id uint64, reads []messaging.Msg) messaging.Msg {
	envelope, members := pack[memprotocol.ReadReq](id, 0, reads)
	envelope.Payload = BatchReadReq{Members: members}
	return envelope
}

// NewWriteReq packs ordinary writes to the same hop.
func NewWriteReq(id uint64, writes []messaging.Msg) messaging.Msg {
	envelope, members := pack[memprotocol.WriteReq](id, 0, writes)
	envelope.Payload = BatchWriteReq{Members: members}
	return envelope
}

// NewDataReadyRsp packs data-ready replies. rspTo identifies the original read batch.
func NewDataReadyRsp(id, rspTo uint64, replies []messaging.Msg) messaging.Msg {
	if rspTo == 0 {
		panic("batchmemprotocol: a reply must identify its original batch")
	}
	envelope, members := pack[memprotocol.DataReadyRsp](id, rspTo, replies)
	envelope.Payload = BatchDataReadyRsp{Members: members}
	return envelope
}

// NewWriteDoneRsp packs write acknowledgments. rspTo identifies the original write batch.
func NewWriteDoneRsp(id, rspTo uint64, replies []messaging.Msg) messaging.Msg {
	if rspTo == 0 {
		panic("batchmemprotocol: a reply must identify its original batch")
	}
	envelope, members := pack[memprotocol.WriteDoneRsp](id, rspTo, replies)
	envelope.Payload = BatchWriteDoneRsp{Members: members}
	return envelope
}

func pack[T memoryPayload](id, rspTo uint64, msgs []messaging.Msg) (messaging.Msg, []Member[T]) {
	if len(msgs) == 0 || id == 0 {
		panic("batchmemprotocol: batch requires members and a nonzero ID")
	}
	src, dst := msgs[0].Src, msgs[0].Dst
	if src == "" || dst == "" || src == dst {
		panic("batchmemprotocol: invalid source or destination")
	}
	members := make([]Member[T], len(msgs))
	total := 0
	for i, msg := range msgs {
		payload, ok := msg.Payload.(T)
		if !ok {
			panic(fmt.Sprintf("batchmemprotocol: member %d has payload %T, expected %T", i, msg.Payload, payload))
		}
		if msg.Src != src || msg.Dst != dst {
			panic("batchmemprotocol: all members must share the envelope's route")
		}
		if msg.ID == 0 || msg.ID == id || msg.IsRsp() != (rspTo != 0) {
			panic("batchmemprotocol: invalid member ID or response correlation")
		}
		if msg.TrafficBytes < 0 || msg.TrafficBytes > math.MaxInt-total {
			panic("batchmemprotocol: invalid aggregate traffic size")
		}
		members[i] = Member[T]{ID: msg.ID, RspTo: msg.RspTo, TrafficBytes: msg.TrafficBytes, Payload: payload}
		total += msg.TrafficBytes
	}
	return messaging.Msg{ID: id, Src: src, Dst: dst, RspTo: rspTo, TrafficBytes: total}, members
}
