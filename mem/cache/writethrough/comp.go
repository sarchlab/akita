package writethrough

import (
	"github.com/sarchlab/akita/v5/mem"
	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/mem/cache/internal/maintenance"
	"github.com/sarchlab/akita/v5/mem/vm"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/modeling/ticking"
	"github.com/sarchlab/akita/v5/sim/queueing"
	"github.com/sarchlab/akita/v5/sim/timing"
)

type WritePolicy string

const (
	WritePolicyWriteAround  WritePolicy = "write-around"
	WritePolicyWriteEvict   WritePolicy = "write-evict"
	WritePolicyWriteThrough WritePolicy = "write-through"
)

// SourceWritePolicy gives the writes of one requester a write policy of their
// own.
type SourceWritePolicy struct {
	// Source is the port the write requests come from.
	Source messaging.RemotePort `json:"source"`
	// Policy is "write-around", "write-evict" or "write-through".
	Policy WritePolicy `json:"policy"`
}

// Spec contains immutable configuration for the writethrough.
type Spec struct {
	// Lower memory routing configuration.
	Bottom mem.AddressMapper `json:"bottom"`

	Freq                timing.Freq `json:"freq"`
	NumReqPerCycle      int         `json:"num_req_per_cycle"`
	Log2BlockSize       uint64      `json:"log2_block_size"`
	BankLatency         int         `json:"bank_latency"`
	NumWays             int         `json:"num_ways"`
	MaxInFlightRequests int         `json:"max_in_flight_requests"`
	NumBanks            int         `json:"num_banks"`
	NumMSHREntries      int         `json:"num_mshr_entries"`
	NumSets             int         `json:"num_sets"`
	DirLatency          int         `json:"dir_latency"`

	// WritePolicy selects the write-policy strategy.
	// Valid values: "write-around" (default, also used when empty),
	// "write-evict", "write-through".
	WritePolicy WritePolicy `json:"write_policy"`

	// SourceWritePolicies replaces WritePolicy for the writes that arrive from
	// the listed ports. Every other write, and every read, is handled as
	// without it. A write to a line that is being fetched is merged into the
	// fetched line under every policy.
	SourceWritePolicies []SourceWritePolicy `json:"source_write_policies"`
	// Pipeline widths are entries per cycle. Internal output queues hold one
	// cycle of their pipeline width; other stage queues use NumReqPerCycle.
	DirectoryWidth int `json:"directory_width"`
	BankWidth      int `json:"bank_width"`

	// SetIndexing selects the directory set for each line. An omitted mapping uses the default hash.
	SetIndexing cache.SetIndexing `json:"set_indexing"`

	// TagBanks limits the tag lookups that start per cycle, per tag bank. The
	// zero value disables it.
	TagBanks cache.TagBanks `json:"tag_banks"`

	// DirAdmitWindow is the number of entries at the front of the directory
	// input queue that may start their lookup out of order: a request passes
	// older requests that wait for a tag lookup port. Zero and one are FIFO.
	DirAdmitWindow int `json:"dir_admit_window"`

	// DirIssueWindow is the number of entries at the front of the directory
	// output queue that may be issued out of order: a request passes older
	// requests that wait for an earlier access to their own cache line. Zero
	// and one are FIFO.
	DirIssueWindow int `json:"dir_issue_window"`

	// BankAdmitWindow is accepted for symmetry with the write-back cache. No
	// bank entry of this cache waits on its own, so it does not change timing.
	BankAdmitWindow int `json:"bank_admit_window"`

	// BankIssueWindow is accepted for symmetry with the write-back cache. No
	// bank entry of this cache waits on its own, so it does not change timing.
	BankIssueWindow int `json:"bank_issue_window"`

	// DirAdmitQueueCapacity is the capacity of the directory input queue.
	// Zero uses NumReqPerCycle.
	DirAdmitQueueCapacity int `json:"dir_admit_queue_capacity"`

	// DirIssueQueueCapacity is the capacity of the directory output queue.
	// Zero uses DirectoryWidth.
	DirIssueQueueCapacity int `json:"dir_issue_queue_capacity"`

	// BankAdmitQueueCapacity is the capacity of each bank's input queue. Zero
	// uses NumReqPerCycle.
	BankAdmitQueueCapacity int `json:"bank_admit_queue_capacity"`

	// BankIssueQueueCapacity is the capacity of each bank's output queue.
	// Zero uses BankWidth.
	BankIssueQueueCapacity int `json:"bank_issue_queue_capacity"`

	// DirPipelineStall selects what the directory pipeline does when the
	// directory output queue has no room: "lane-independent" (default, also
	// used when empty), "last-stage-blocking", or "global-stall". With
	// independent lanes two requests can leave the pipeline in the opposite
	// order; the other two keep the order in which lookups started. It has no
	// effect when DirLatency is zero.
	DirPipelineStall queueing.PipelineStall `json:"dir_pipeline_stall"`

	// BankPipelineStall selects what each bank pipeline does when the bank
	// output queue has no room: "lane-independent" (default, also used when
	// empty), "last-stage-blocking", or "global-stall". It has no effect when
	// BankLatency is zero.
	BankPipelineStall queueing.PipelineStall `json:"bank_pipeline_stall"`
}

// blockSize returns the size of a cache line, 2^Log2BlockSize bytes.
func (s Spec) blockSize() int {
	return 1 << s.Log2BlockSize
}

// ByteSize reports the capacity implied by the configured geometry.
// It is an observation, not a second configurable capacity.
func (s Spec) ByteSize() uint64 {
	return uint64(s.NumSets) * uint64(s.NumWays) * (uint64(1) << s.Log2BlockSize)
}

// writePolicy returns the write policy, WritePolicy, or "write-around" if
// it is empty.
func (s Spec) writePolicy() WritePolicy {
	if s.WritePolicy == "" {
		return WritePolicyWriteAround
	}

	return s.WritePolicy
}

// writePolicyOf returns the write policy for a write from src: the policy
// that SourceWritePolicies lists for the port, or else writePolicy.
func (s Spec) writePolicyOf(src messaging.RemotePort) WritePolicy {
	for _, p := range s.SourceWritePolicies {
		if p.Source == src {
			return p.Policy
		}
	}

	return s.writePolicy()
}

// Ports holds the writethrough's ports.
type Ports struct {
	// Top receives read and write requests from the upper level and returns
	// their responses.
	Top messaging.Port `akita:"role=github.com/sarchlab/akita/v5/mem/memprotocol.responder"`

	// Bottom sends line fetches and written-through data to lower memory and
	// receives their responses.
	Bottom messaging.Port `akita:"role=github.com/sarchlab/akita/v5/mem/memprotocol.requester"`

	// Control receives pause, drain, enable, reset, invalidate, and flush
	// commands.
	Control messaging.Port `akita:"role=github.com/sarchlab/akita/v5/mem/memcontrolprotocol.responder"`
}

// middlewares holds the writethrough's behavior, run in field order every
// cycle. Control runs before the data pipeline so that a Pause, Drain, or
// Reset takes effect in the same cycle, before any Top or Bottom traffic
// advances.
type middlewares struct {
	// Ctrl handles every control command: Pause, Drain, Enable, Reset,
	// Invalidate, and Flush.
	Ctrl *ctrlMiddleware

	// Pipeline runs the data pipeline: the intake, the directory, the banks,
	// the bottom parser, and the respond stage.
	Pipeline *pipelineMW
}

// state contains mutable runtime data for the writethrough.
type state struct {
	Maintenance maintenance.State `json:"maintenance"`
	// Admission stage belongs to the current message, not its private port task ID.
	AdmissionMsgID uint64 `json:"admission_msg_id"`
	WaitingForDir  bool   `json:"waiting_for_dir"`

	DirectoryState cache.DirectoryState `json:"directory_state"`
	MSHRState      cache.MSHRState      `json:"mshr_state"`

	// Transactions stores all transaction states as a flat list.
	Transactions []transactionState `json:"transactions"`

	DirBuf        queueing.Buffer[int]         `json:"dir_buf"`
	BankBufs      []queueing.Buffer[int]       `json:"bank_bufs"`
	DirPipeline   queueing.FastPipeline[int]   `json:"dir_pipeline"`
	DirPostBuf    queueing.Buffer[int]         `json:"dir_post_buf"`
	BankPipelines []queueing.FastPipeline[int] `json:"bank_pipelines"`
	BankPostBufs  []queueing.Buffer[int]       `json:"bank_post_bufs"`

	// DirStep is the directory pipeline's clock, in directory steps.
	DirStep uint64 `json:"dir_step"`

	// TagPorts counts the tag lookups started in the current cycle.
	TagPorts cache.TagPortState `json:"tag_ports"`

	IsPaused      bool                 `json:"is_paused"`
	IsDraining    bool                 `json:"is_draining"`
	CurrentCmdID  uint64               `json:"current_cmd_id"`
	CurrentCmdSrc messaging.RemotePort `json:"current_cmd_src"`
}

type bankActionType int

const (
	bankActionInvalid bankActionType = iota
	bankActionReadHit
	bankActionWrite
	bankActionWriteFetched
)

// transactionState is the canonical transaction type for the writethrough.
// All fields are directly JSON-serializable (no pointers to message types).
type transactionState struct {
	MaintenanceLookup bool   `json:"maintenance_lookup"`
	LookupAddress     uint64 `json:"lookup_address"`
	RecvTaskID        uint64 `json:"recv_task_id"`
	ReadTaskID        uint64 `json:"read_task_id"`
	WriteTaskID       uint64 `json:"write_task_id"`

	ID uint64 `json:"id"`

	// Read request fields (flattened from memprotocol.ReadReq)
	HasRead            bool          `json:"has_read"`
	ReadMeta           messaging.Msg `json:"read_meta"`
	ReadAddress        uint64        `json:"read_address"`
	ReadAccessByteSize uint64        `json:"read_access_byte_size"`
	ReadPID            vm.PID        `json:"read_pid"`

	// ReadToBottom fields (flattened from memprotocol.ReadReq)
	HasReadToBottom  bool          `json:"has_read_to_bottom"`
	ReadToBottomMeta messaging.Msg `json:"read_to_bottom_meta"`
	ReadToBottomPID  vm.PID        `json:"read_to_bottom_pid"`

	// Write request fields (flattened from memprotocol.WriteReq)
	HasWrite       bool          `json:"has_write"`
	WriteMeta      messaging.Msg `json:"write_meta"`
	WriteAddress   uint64        `json:"write_address"`
	WriteData      []byte        `json:"write_data"`
	WriteDirtyMask []bool        `json:"write_dirty_mask"`
	WritePID       vm.PID        `json:"write_pid"`

	// WriteToBottom fields (flattened from memprotocol.WriteReq)
	HasWriteToBottom       bool          `json:"has_write_to_bottom"`
	WriteToBottomMeta      messaging.Msg `json:"write_to_bottom_meta"`
	WriteToBottomPID       vm.PID        `json:"write_to_bottom_pid"`
	WriteToBottomData      []byte        `json:"write_to_bottom_data"`
	WriteToBottomDirtyMask []bool        `json:"write_to_bottom_dirty_mask"`

	BankAction            bankActionType `json:"bank_action"`
	BlockSetID            int            `json:"block_set_id"`
	BlockWayID            int            `json:"block_way_id"`
	HasBlock              bool           `json:"has_block"`
	Data                  []byte         `json:"data"`
	WriteFetchedDirtyMask []bool         `json:"write_fetched_dirty_mask"`

	FetchAndWrite   bool `json:"fetch_and_write"`
	Done            bool `json:"done"`
	BottomWriteDone bool `json:"bottom_write_done"`
	BankDone        bool `json:"bank_done"`

	// DirPipelineTaskID is the ID of the pipeline subtask that records the
	// transaction's traversal of the directory latency pipeline. It is a child
	// of the request's req_in task, opened when the transaction enters the
	// directory pipeline and closed when it leaves the post-pipeline buffer.
	DirPipelineTaskID uint64 `json:"dir_pipeline_task_id"`

	// TagPortWaited records that the transaction has waited for a tag lookup
	// port, so that the wait is reported once when its lookup starts.
	TagPortWaited bool `json:"tag_port_waited"`

	// BankTaskID is the ID of the pipeline subtask that records the
	// transaction's traversal of the bank (data-array) pipeline — the bank
	// read/write work. Like DirPipelineTaskID it is a child of the request's
	// req_in task, opened when the transaction is accepted into the bank
	// pipeline and closed when the bank finalizes the access.
	BankTaskID uint64 `json:"bank_task_id"`

	// WaitForMSHRFill / MSHRFillDone / MSHRFillFetcherIdx track an
	// MSHR-coalesced write whose data is merged into another transaction's
	// fetched line. The coalesced write never visits the bank itself, so
	// completion must wait until the fetcher's bankActionWriteFetched stage
	// has written the merged line into storage.
	WaitForMSHRFill    bool `json:"wait_for_mshr_fill"`
	MSHRFillDone       bool `json:"mshr_fill_done"`
	MSHRFillFetcherIdx int  `json:"mshr_fill_fetcher_idx"`

	// Removed marks a transaction that has been completed
	// and removed from active processing.
	Removed bool `json:"removed"`
}

func (t *transactionState) Address() uint64 {
	if t.HasRead {
		return t.ReadAddress
	}

	return t.WriteAddress
}

func (t *transactionState) PID() vm.PID {
	if t.HasRead {
		return t.ReadPID
	}

	return t.WritePID
}

// Resources holds live shared storage; routing configuration belongs to Spec.
type Resources struct{ Storage *mem.Storage }

// Comp is the writethrough component, a ticking component.
type Comp = ticking.Component[Spec, state, Resources, Ports, middlewares]
