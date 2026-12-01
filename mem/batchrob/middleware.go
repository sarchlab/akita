package batchrob

import (
	"github.com/sarchlab/akita/v5/mem/batchmemprotocol"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/modeling/ticking"
	"github.com/sarchlab/akita/v5/sim/tasks"
	"github.com/sarchlab/akita/v5/sim/timing"
)

type middleware struct {
	comp *Comp
}

// Handle advances the reorder buffer by one cycle on every tick. The control
// port is serviced first so Reset or Pause can quiesce the pipeline before
// any new traffic moves. While paused the pipeline is frozen entirely. Drain
// completion is handled inside processControlMsg.
func (m *middleware) Handle(_ timing.Event) bool {
	madeProgress := m.processControlMsg()

	switch m.comp.State.ControlState {
	case controlStateEnabled, controlStateDraining:
		madeProgress = m.runPipeline() || madeProgress
	}

	return madeProgress
}

func (m *middleware) runPipeline() bool {
	madeProgress := false
	width := m.comp.Spec.NumReqPerCycle

	for remaining := width; remaining > 0; {
		retired := m.retire(remaining)
		if retired == 0 {
			break
		}
		remaining -= retired
		madeProgress = true
	}

	for i := 0; i < width; i++ {
		if !m.parseBottom() {
			break
		}
		madeProgress = true
	}

	return m.topDown() || madeProgress
}

// topDown spends separate per-cycle admission and downstream issue budgets.
// Already admitted work can issue during Drain; new admissions require Enable.
func (m *middleware) topDown() bool {
	width := m.comp.Spec.NumReqPerCycle
	issued := m.issuePending(width)
	admitted := 0
	for m.comp.State.ControlState == controlStateEnabled && admitted < width {
		n := m.admit(width - admitted)
		if n == 0 {
			break
		}
		admitted += n
		issued += m.issuePending(width - issued)
	}
	return issued > 0 || admitted > 0
}

func (m *middleware) admit(budget int) int {
	c := m.comp
	msg, ok := c.Ports.Top.PeekIncoming()
	if !ok {
		return 0
	}
	n := requestGroupSize(msg)
	if n == 0 || n > c.Spec.NumReqPerCycle || n > c.Spec.BufferSize {
		panic("batchrob: request group size must be positive and fit admission width and capacity")
	}
	state := &c.State
	if n > budget || n > c.Spec.BufferSize-len(state.Transactions) {
		return 0
	}
	c.Ports.Top.AddIncomingMilestone(tasks.Reason(tasks.MilestoneKindHardwareResource, c.Name()+".buffer"))
	first := len(state.Transactions)
	switch req := msg.Payload.(type) {
	case batchmemprotocol.BatchReadReq:
		for _, member := range req.Members {
			m.reserve(member.Message(msg.Src, msg.Dst))
		}
	case batchmemprotocol.BatchWriteReq:
		for _, member := range req.Members {
			m.reserve(member.Message(msg.Src, msg.Dst))
		}
	}
	state.Transactions[first].BatchID = msg.ID
	state.Transactions[first].BatchSize = n
	c.Ports.Top.RetrieveIncoming()
	return n
}

func requestGroupSize(msg messaging.Msg) int {
	switch req := msg.Payload.(type) {
	case batchmemprotocol.BatchReadReq:
		return len(req.Members)
	case batchmemprotocol.BatchWriteReq:
		return len(req.Members)
	default:
		panic("batchrob: unsupported top-port message type")
	}
}

func (m *middleware) reserve(req messaging.Msg) {
	c := m.comp
	state := &c.State
	recvTaskID := c.TaskTracker().StartReqIn(c, req)
	_, isRead := req.Payload.(memprotocol.ReadReq)
	access := "write"
	if isRead {
		access = "read"
	}
	c.TaskTracker().AddTag(tasks.Tag{TaskID: recvTaskID, What: access})
	state.Transactions = append(state.Transactions, transactionState{
		RecvTaskID: recvTaskID, ReqFromTopID: req.ID, ReqFromTopSrc: req.Src, IsRead: isRead,
	})
	state.Pending = append(state.Pending, messaging.Msg{
		ID: c.NewID(), Src: c.Ports.Bottom.AsRemote(), Dst: c.Spec.Bottom,
		TrafficBytes: req.TrafficBytes, Payload: req.Payload,
	})
}

func (m *middleware) issuePending(budget int) int {
	c := m.comp
	state := &c.State
	first := len(state.Transactions) - len(state.Pending)
	issued := 0
	for _, shadow := range state.Pending {
		if issued == budget || !c.Ports.Bottom.CanSend() {
			break
		}
		t := &state.Transactions[first+issued]
		t.ReqToBottomID = shadow.ID
		c.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: t.RecvTaskID, Kind: tasks.MilestoneKindNetworkBusy, What: c.Ports.Bottom.Name(),
		})
		t.SendTaskID = c.TaskTracker().StartReqOut(c, shadow, t.RecvTaskID)
		c.Ports.Bottom.Send(shadow)
		issued++
	}
	clear(state.Pending[:issued])
	if issued == len(state.Pending) {
		state.Pending = state.Pending[:0]
	} else {
		state.Pending = state.Pending[issued:]
	}
	return issued
}

// parseBottom records the response that came back from the bottom unit on its
// matching transaction. Unmatched responses (e.g. left over after a flush) are
// dropped.
func (m *middleware) parseBottom() bool {
	msg, ok := m.comp.Ports.Bottom.PeekIncoming()
	if !ok {
		return false
	}

	idx := m.findTransactionByBottomID(msg.RspTo)
	if idx < 0 {
		m.comp.Ports.Bottom.RetrieveIncoming()
		return true
	}
	trans := &m.comp.State.Transactions[idx]
	kind := tasks.MilestoneKindSubTask
	switch payload := msg.Payload.(type) {
	case memprotocol.DataReadyRsp:
		if !trans.IsRead {
			panic("batchrob: data-ready response for a write request")
		}
		trans.RspData = payload.Data
		kind = tasks.MilestoneKindData
	case memprotocol.WriteDoneRsp:
		if trans.IsRead {
			panic("batchrob: write-done response for a read request")
		}
	default:
		panic("batchrob: unsupported response to an outstanding request")
	}
	m.comp.Ports.Bottom.RetrieveIncoming()
	trans.HasRsp = true
	m.comp.TaskTracker().AddMilestone(tasks.Milestone{
		TaskID: trans.RecvTaskID, Kind: kind, What: m.comp.Ports.Bottom.Name(),
	})
	m.comp.TaskTracker().EndReqOut(trans.SendTaskID)
	return true
}

// retire returns the complete, ready head group. Width
// is measured in entries, even when several replies travel in one port slot.
func (m *middleware) retire(budget int) int {
	c := m.comp
	tx := c.State.Transactions
	if len(tx) == 0 {
		return 0
	}
	n := tx[0].BatchSize
	if n > budget {
		return 0
	}
	for _, t := range tx[:n] {
		if !t.HasRsp {
			return 0
		}
	}

	for _, t := range tx[:n] {
		c.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: t.RecvTaskID, Kind: tasks.MilestoneKindDependency, What: c.Name() + ".reorder",
		})
	}
	if !c.Ports.Top.CanSend() {
		return 0
	}
	src := c.Ports.Top.AsRemote()
	replies := make([]messaging.Msg, n)
	for i := range replies {
		replies[i] = m.buildTopRsp(tx[i], src)
	}
	if tx[0].IsRead {
		c.Ports.Top.Send(batchmemprotocol.NewDataReadyRsp(c.NewID(), tx[0].BatchID, replies))
	} else {
		c.Ports.Top.Send(batchmemprotocol.NewWriteDoneRsp(c.NewID(), tx[0].BatchID, replies))
	}
	for _, t := range tx[:n] {
		c.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: t.RecvTaskID, Kind: tasks.MilestoneKindNetworkBusy, What: c.Ports.Top.Name(),
		})
		c.TaskTracker().EndReqIn(t.RecvTaskID)
	}
	clear(tx[:n])
	c.State.Transactions = tx[n:]
	return n
}

func (m *middleware) findTransactionByBottomID(id uint64) int {
	issued := len(m.comp.State.Transactions) - len(m.comp.State.Pending)
	for i := 0; i < issued; i++ {
		if m.comp.State.Transactions[i].ReqToBottomID == id {
			return i
		}
	}
	return -1
}

func (m *middleware) buildTopRsp(t transactionState, src messaging.RemotePort) messaging.Msg {
	rsp := messaging.Msg{
		ID: m.comp.NewID(), Src: src, Dst: t.ReqFromTopSrc, RspTo: t.ReqFromTopID,
		Payload: memprotocol.WriteDoneRsp{}, TrafficBytes: 4,
	}
	if t.IsRead {
		rsp.Payload = memprotocol.DataReadyRsp{Data: t.RspData}
		rsp.TrafficBytes += len(t.RspData)
	}
	return rsp
}

// reset discards the data path and closes tasks belonging to discarded requests.
func (m *middleware) reset() {
	state := &m.comp.State
	m.endInflightTasks()
	clear(state.Transactions)
	state.Transactions = state.Transactions[:0]
	clear(state.Pending)
	state.Pending = state.Pending[:0]
	drainIncoming(m.comp.Ports.Top)
	drainIncoming(m.comp.Ports.Bottom)
}

func (m *middleware) endInflightTasks() {
	for _, trans := range m.comp.State.Transactions {
		m.comp.TaskTracker().EndReqIn(trans.RecvTaskID)
		if trans.SendTaskID != 0 {
			m.comp.TaskTracker().EndReqOut(trans.SendTaskID)
		}
	}
}

var _ ticking.Middleware = (*middleware)(nil)
