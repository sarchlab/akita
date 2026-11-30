package rob

import (
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/modeling"
	"github.com/sarchlab/akita/v5/sim/modeling/ticking"
	"github.com/sarchlab/akita/v5/sim/timing"
)

// Spec contains immutable configuration for a reorder buffer.
type Spec struct {
	Freq           timing.Freq `json:"freq"`
	BufferSize     int         `json:"buffer_size"`
	NumReqPerCycle int         `json:"num_req_per_cycle"`

	// BatchResponses returns replies to a batched request in one envelope.
	// Ordinary requests always receive ordinary responses.
	BatchResponses bool `json:"batch_responses"`

	// Bottom is the remote port of the unit that the reorder buffer
	// forwards requests to. The reorder buffer rewrites the Dst of every
	// shadow request to this value.
	Bottom messaging.RemotePort `json:"bottom"`
}

// transactionState captures everything the reorder buffer needs to remember
// between forwarding a request to the bottom unit and releasing the matching
// response back to the top.
type transactionState struct {
	RecvTaskID uint64 `json:"recv_task_id"`
	SendTaskID uint64 `json:"send_task_id"`

	// ReqFromTopID is the ID of the original request received on the Top port.
	// The response sent back to the top sets RspTo to this value so it can be
	// matched with the original requester's bookkeeping.
	ReqFromTopID uint64 `json:"req_from_top_id"`

	// ReqFromTopSrc is the source port of the original request, used as the
	// destination of the response.
	ReqFromTopSrc messaging.RemotePort `json:"req_from_top_src"`

	// ReqToBottomID is the ID of the shadow request the reorder buffer sent to
	// the bottom unit. The response from the bottom unit references it as
	// RspTo, which lets the reorder buffer locate the transaction.
	ReqToBottomID uint64 `json:"req_to_bottom_id"`

	// On the first entry of an explicitly grouped reply, keep its original
	// envelope ID and member count. Zero size means individual retirement.
	BatchID   uint64 `json:"batch_id,omitempty"`
	BatchSize int    `json:"batch_size,omitempty"`

	// IsRead distinguishes read transactions (which return data) from write
	// transactions (which return only an acknowledgment).
	IsRead bool `json:"is_read"`

	// HasRsp is true once the bottom unit's response has been recorded. The
	// reorder buffer releases the head-of-line transaction only after this
	// flag flips.
	HasRsp bool `json:"has_rsp"`

	// RspData carries the payload of a read response from the bottom unit
	// through to the response forwarded to the top.
	RspData []byte `json:"rsp_data,omitempty"`
}

// state contains mutable runtime data for a reorder buffer.
type state struct {
	// Admission stage belongs to the current message, not its private port task ID.
	AdmissionMsgID   uint64 `json:"admission_msg_id"`
	WaitingForBottom bool   `json:"waiting_for_bottom"`

	// Pending holds the unsent shadows for the suffix of Transactions.
	Pending []messaging.Msg `json:"pending,omitempty"`

	Transactions  []transactionState   `json:"transactions"`
	ControlState  controlState         `json:"control_state"`
	CurrentCmdID  uint64               `json:"current_cmd_id"`
	CurrentCmdSrc messaging.RemotePort `json:"current_cmd_src"`
}

// Ports holds the reorder buffer's ports.
type Ports struct {
	// Top receives memory requests and returns their responses in request
	// order.
	//nolint:lll // The inspector requires full protocol paths in a single struct tag.
	Top messaging.Port `akita:"role=github.com/sarchlab/akita/v5/mem/memprotocol.responder,role=github.com/sarchlab/akita/v5/sim/messaging/batchprotocol.responder"`

	// Bottom forwards the requests to the bottom unit and receives its
	// responses in any order.
	Bottom messaging.Port `akita:"role=github.com/sarchlab/akita/v5/mem/memprotocol.requester"`

	// Control receives enable, pause, drain, and reset commands.
	Control messaging.Port `akita:"role=github.com/sarchlab/akita/v5/mem/memcontrolprotocol.responder"`
}

// middlewares holds the reorder buffer's behavior.
type middlewares struct {
	// Pipeline handles control commands, forwards requests, and releases
	// responses in order.
	Pipeline *middleware
}

// Comp is a reorder buffer component.
type Comp = ticking.Component[Spec, state, modeling.None, Ports, middlewares]
