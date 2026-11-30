// Package batchprotocol carries a sender-defined group of messages in one port slot.
package batchprotocol

import (
	"math"
	"slices"

	"github.com/sarchlab/akita/v5/sim/messaging"
)

var (
	Protocol = messaging.DefineProtocol(
		messaging.RoleDef{Name: "requester", Sends: []any{BatchMessage{}}},
		messaging.RoleDef{Name: "responder", Sends: []any{BatchMessage{}}},
	)
	Requester = Protocol.Role("requester")
	Responder = Protocol.Role("responder")
)

// BatchMessage preserves the order and identity of all messages issued together.
// Use New to set the envelope's route and traffic size from its members.
type BatchMessage struct {
	Members []messaging.Msg `json:"members"`
}

// New wraps a nonempty group addressed to the same hop. Supply a unique message ID
// for every member and a distinct, fresh ID for the envelope.
// The first member supplies the route and default response correlation. A receiver
// returning a grouped reply can set RspTo to the original envelope's ID.
func New(id uint64, members []messaging.Msg) messaging.Msg {
	if len(members) == 0 || id == 0 {
		panic("batchprotocol: a batch requires members and a fresh nonzero ID")
	}
	first := members[0]
	size := 0
	for _, member := range members {
		if member.Src != first.Src || member.Dst != first.Dst {
			panic("batchprotocol: all members must have the same source and destination")
		}
		if member.ID == 0 || member.ID == id || !messaging.PayloadRegistered(member.Payload) {
			panic("batchprotocol: invalid member ID or unregistered payload")
		}
		if member.TrafficBytes < 0 || member.TrafficBytes > math.MaxInt-size {
			panic("batchprotocol: invalid aggregate traffic size")
		}
		size += member.TrafficBytes
	}

	return messaging.Msg{
		ID: id, Src: first.Src, Dst: first.Dst, RspTo: first.RspTo,
		TrafficBytes: size, Payload: BatchMessage{Members: slices.Clone(members)},
	}
}
