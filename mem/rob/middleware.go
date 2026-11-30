package rob

import (
	"github.com/sarchlab/akita/v5/mem/memcontrolprotocol"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/messaging/batchprotocol"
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
	madeProgress := false

	madeProgress = m.processControlMsg() || madeProgress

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
		n := m.admit(width-admitted, width-issued)
		if n == 0 {
			break
		}
		admitted += n
		issued += m.issuePending(width - issued)
	}
	return issued > 0 || admitted > 0
}

func (m *middleware) admit(budget, issueBudget int) int {
	c := m.comp
	msg, ok := c.Ports.Top.PeekIncoming()
	if !ok {
		return 0
	}
	batch, grouped := msg.Payload.(batchprotocol.BatchMessage)
	members := batch.Members
	if !grouped {
		members = []messaging.Msg{msg}
	}
	n := len(members)
	if n == 0 || n > c.Spec.NumReqPerCycle || n > c.Spec.BufferSize {
		panic("rob: request group size must be positive and fit admission width and capacity")
	}
	state := &c.State
	if state.AdmissionMsgID != msg.ID {
		state.AdmissionMsgID = msg.ID
		state.WaitingForBottom = false
	}
	if n > budget || n > c.Spec.BufferSize-len(state.Transactions) {
		return 0
	}
	if !state.WaitingForBottom {
		c.Ports.Top.AddIncomingMilestone(tasks.Reason(tasks.MilestoneKindHardwareResource, c.Name()+".buffer"))
		state.WaitingForBottom = true
	}

	// Ordinary traffic keeps its original coupled admission and issue timing.
	// A batch reserves all of its entries even when only some can issue.
	if !grouped {
		if issueBudget == 0 || len(state.Pending) != 0 || !c.Ports.Bottom.CanSend() {
			return 0
		}
		c.Ports.Top.AddIncomingMilestone(tasks.Reason(tasks.MilestoneKindNetworkBusy, c.Ports.Bottom.Name()))
	}
	first := len(state.Transactions)
	m.reserve(msg, members)
	if grouped && c.Spec.BatchResponses {
		state.Transactions[first].BatchID = msg.ID
		state.Transactions[first].BatchSize = n
	}
	c.Ports.Top.RetrieveIncoming()
	state.AdmissionMsgID = 0
	state.WaitingForBottom = false
	return n
}

// reserve checks all members before starting tasks or allocating ROB entries.
func (m *middleware) reserve(envelope messaging.Msg, members []messaging.Msg) {
	c := m.comp
	state := &c.State
	for _, req := range members {
		if req.Src != envelope.Src || req.Dst != envelope.Dst {
			panic("rob: member route must match its envelope")
		}
		switch req.Payload.(type) {
		case memprotocol.ReadReq, memprotocol.WriteReq:
		default:
			panic("rob: unsupported top-port message type")
		}
	}
	for _, req := range members {
		recvTaskID := c.TaskTracker().StartReqIn(c, req)
		m.tagReadWrite(req, recvTaskID)
		_, isRead := req.Payload.(memprotocol.ReadReq)
		state.Transactions = append(state.Transactions, transactionState{
			RecvTaskID: recvTaskID, ReqFromTopID: req.ID, ReqFromTopSrc: req.Src, IsRead: isRead,
		})
		state.Pending = append(state.Pending, messaging.Msg{
			ID: c.NewID(), Src: c.Ports.Bottom.AsRemote(), Dst: c.Spec.Bottom,
			TrafficBytes: req.TrafficBytes, Payload: req.Payload,
		})
	}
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

	switch content := msg.Payload.(type) {
	case memprotocol.DataReadyRsp:
		dataRsp := msg

		idx := m.findTransactionByBottomID(dataRsp.RspTo)
		m.comp.Ports.Bottom.RetrieveIncoming()

		if idx < 0 {
			return true
		}

		trans := &m.comp.State.Transactions[idx]
		trans.HasRsp = true
		trans.RspData = content.Data
		// The bottom unit returned the data this transaction was waiting on.

		m.comp.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: trans.RecvTaskID,
			Kind:   tasks.MilestoneKindData,
			What:   m.comp.Ports.Bottom.Name(),
		})
		m.comp.TaskTracker().EndReqOut(trans.SendTaskID)
		return true
	case memprotocol.WriteDoneRsp:
		dataRsp := msg

		idx := m.findTransactionByBottomID(dataRsp.RspTo)
		m.comp.Ports.Bottom.RetrieveIncoming()

		if idx < 0 {
			return true
		}

		trans := &m.comp.State.Transactions[idx]
		trans.HasRsp = true
		// The bottom unit acknowledged the write subtask this transaction
		// dispatched.
		m.comp.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: trans.RecvTaskID,
			Kind:   tasks.MilestoneKindSubTask,
			What:   m.comp.Ports.Bottom.Name(),
		})
		m.comp.TaskTracker().EndReqOut(trans.SendTaskID)
		return true
	default:
		m.comp.Ports.Bottom.RetrieveIncoming()
		return true
	}
}

// retire returns one ordinary reply or the complete, ready head group. Width
// is measured in entries, even when several replies travel in one port slot.
func (m *middleware) retire(budget int) int {
	c := m.comp
	tx := c.State.Transactions
	if len(tx) == 0 {
		return 0
	}
	n := max(1, tx[0].BatchSize)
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
	if tx[0].BatchSize > 0 {
		replies := make([]messaging.Msg, n)
		for i := range replies {
			replies[i] = m.buildTopRsp(tx[i], src)
		}
		reply := batchprotocol.New(c.NewID(), replies)
		reply.RspTo = tx[0].BatchID
		c.Ports.Top.Send(reply)
	} else {
		c.Ports.Top.Send(m.buildTopRsp(tx[0], src))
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

func (m *middleware) buildTopRsp(
	trans transactionState, src messaging.RemotePort,
) messaging.Msg {
	if trans.IsRead {
		rsp := messaging.Msg{Payload: memprotocol.DataReadyRsp{Data: trans.RspData},
			ID:           m.comp.NewID(),
			Src:          src,
			Dst:          trans.ReqFromTopSrc,
			RspTo:        trans.ReqFromTopID,
			TrafficBytes: len(trans.RspData) + 4,
		}

		return rsp
	}

	rsp := messaging.Msg{Payload: memprotocol.WriteDoneRsp{},
		ID:           m.comp.NewID(),
		Src:          src,
		Dst:          trans.ReqFromTopSrc,
		RspTo:        trans.ReqFromTopID,
		TrafficBytes: 4,
	}

	return rsp
}

// tagReadWrite labels the req_in task as a "read" or a "write" so traces can be
// filtered by access type. Called once, when the request is admitted (retrieved)
// and its req_in task opens.
func (m *middleware) tagReadWrite(req messaging.Msg, taskID uint64) {
	what := "write"
	if _, ok := req.Payload.(memprotocol.ReadReq); ok {
		what = "read"
	}

	m.comp.TaskTracker().AddTag(tasks.Tag{
		TaskID: taskID,
		What:   what,
	})
}

// processControlMsg handles the universal control verbs and finalizes
// a pending Drain when in-flight transactions have settled.
func (m *middleware) processControlMsg() bool {
	if m.completePendingDrain() {
		return true
	}

	// Control commands are processed serially: while an async verb (Drain) is
	// in progress, the next command is not dequeued — it stays queued on the
	// Control port and is handled once the component settles.
	if m.comp.State.ControlState == controlStateDraining {
		return false
	}

	msg, ok := m.comp.Ports.Control.PeekIncoming()
	if !ok {
		return false
	}
	_, ok = msg.Payload.(memcontrolprotocol.Req)
	req := msg
	if !ok {
		m.comp.Ports.Control.RetrieveIncoming()
		return true
	}

	switch req.Payload.(memcontrolprotocol.Req).Command {
	case memcontrolprotocol.CmdPause:
		return m.handlePause(req)
	case memcontrolprotocol.CmdDrain:
		return m.handleDrain(req)
	case memcontrolprotocol.CmdEnable:
		return m.handleEnable(req)
	case memcontrolprotocol.CmdReset:
		return m.handleReset(req)
	default:
		return m.handleUnsupported(req)
	}
}

// completePendingDrain notices Drain has reached quiescence (no
// in-flight transactions) and acks. The component transitions to
// Paused.
func (m *middleware) completePendingDrain() bool {
	state := &m.comp.State
	if state.ControlState != controlStateDraining {
		return false
	}
	if len(state.Transactions) != 0 {
		return false
	}
	if !m.comp.Ports.Control.CanSend() {
		return false
	}

	m.comp.Ports.Control.Send(makeCtrlRsp(m.comp, memcontrolprotocol.CmdDrain,
		state.CurrentCmdSrc, state.CurrentCmdID, true, ""))
	state.ControlState = controlStatePaused
	return true
}

func (m *middleware) handlePause(req messaging.Msg) bool {
	if !m.comp.Ports.Control.CanSend() {
		return false
	}
	m.comp.State.ControlState = controlStatePaused
	m.comp.Ports.Control.Send(makeCtrlRsp(m.comp, memcontrolprotocol.CmdPause,
		req.Src, req.ID, true, ""))
	m.comp.Ports.Control.RetrieveIncoming()
	return true
}

func (m *middleware) handleDrain(req messaging.Msg) bool {
	state := &m.comp.State
	state.ControlState = controlStateDraining
	state.CurrentCmdID = req.ID
	state.CurrentCmdSrc = req.Src
	m.comp.Ports.Control.RetrieveIncoming()
	return true
}

func (m *middleware) handleEnable(req messaging.Msg) bool {
	if !m.comp.Ports.Control.CanSend() {
		return false
	}

	m.comp.Ports.Control.Send(makeCtrlRsp(m.comp, memcontrolprotocol.CmdEnable,
		req.Src, req.ID, true, ""))

	state := &m.comp.State
	state.ControlState = controlStateEnabled

	// Enable resumes from Paused; it must not discard traffic queued while
	// paused (e.g. bottom responses that retire frozen in-flight
	// transactions). They are processed once the pipeline runs again.
	m.comp.Ports.Control.RetrieveIncoming()
	return true
}

// handleReset drops every in-flight transaction, drains stale port
// traffic, and lands the ROB back in Enabled. The req_in/req_out tracing tasks
// that topDown opened for each in-flight transaction are ended (and their
// owned task IDs discarded) so they do not outlive the transactions.
func (m *middleware) handleReset(req messaging.Msg) bool {
	if !m.comp.Ports.Control.CanSend() {
		return false
	}

	m.comp.Ports.Control.Send(makeCtrlRsp(m.comp, memcontrolprotocol.CmdReset,
		req.Src, req.ID, true, ""))

	state := &m.comp.State
	m.endInflightTasks()
	clear(state.Transactions)
	state.Transactions = state.Transactions[:0]
	clear(state.Pending)
	state.Pending = state.Pending[:0]
	state.AdmissionMsgID = 0
	state.WaitingForBottom = false
	state.CurrentCmdID = 0
	state.CurrentCmdSrc = ""
	state.ControlState = controlStateEnabled

	// Buffer tasks for messages still queued on the Top/Bottom ports are closed
	// by the drains below: each RetrieveIncoming ends the buffer task. No pre-admission req_in exists to clean up — req_in
	// now opens only at retrieve.
	drainIncoming(m.comp.Ports.Top)
	drainIncoming(m.comp.Ports.Bottom)

	m.comp.Ports.Control.RetrieveIncoming()
	return true
}

func (m *middleware) handleUnsupported(req messaging.Msg) bool {
	if !m.comp.Ports.Control.CanSend() {
		return false
	}
	m.comp.Ports.Control.Send(makeCtrlRsp(m.comp, req.Payload.(memcontrolprotocol.Req).Command,
		req.Src, req.ID, false, memcontrolprotocol.ErrUnsupported))
	m.comp.Ports.Control.RetrieveIncoming()
	return true
}

func makeCtrlRsp(
	c *Comp,
	cmd memcontrolprotocol.Command,
	dst messaging.RemotePort,
	rspTo uint64,
	success bool,
	errStr string,
) messaging.Msg {
	rsp := messaging.Msg{Payload: memcontrolprotocol.Rsp{
		Command: cmd,
		Success: success,
		Error:   errStr,
	},
		ID:    c.NewID(),
		Src:   c.Ports.Control.AsRemote(),
		Dst:   dst,
		RspTo: rspTo,
	}

	return rsp
}

func drainIncoming(p messaging.Port) {
	for {
		if _, ok := p.RetrieveIncoming(); !ok {
			break
		}
	}
}

// Reset ends each admitted member's req_in and any shadow req_out it issued.
// A pending shadow has no req_out yet. Already completed tasks may be ended again.
func (m *middleware) endInflightTasks() {
	for _, trans := range m.comp.State.Transactions {
		m.comp.TaskTracker().EndReqIn(trans.RecvTaskID)
		if trans.SendTaskID != 0 {
			m.comp.TaskTracker().EndReqOut(trans.SendTaskID)
		}
	}
}

var _ ticking.Middleware = (*middleware)(nil)
