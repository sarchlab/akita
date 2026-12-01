package rob

import (
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/internal/tracingtest"
	"github.com/sarchlab/akita/v5/mem/batchmemprotocol"
	"github.com/sarchlab/akita/v5/mem/memcontrolprotocol"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/messaging/twowaybuffered"
	"github.com/sarchlab/akita/v5/sim/modeling"
	"github.com/sarchlab/akita/v5/sim/modeling/modelingtest"
	"github.com/sarchlab/akita/v5/sim/tasks"
	"github.com/stretchr/testify/require"
)

func batchROB(t *testing.T, capacity, bottomWidth int, groupedReplies bool) (*sim.Simulation, *Comp) {
	t.Helper()
	s := sim.MakeBuilder().WithTaskTracking().Build()
	t.Cleanup(func() { require.NoError(t, s.Terminate()) })
	spec := DefaultSpec()
	spec.BufferSize = capacity
	spec.Bottom = "Memory"
	spec.BatchResponses = groupedReplies
	c := modeling.MakeBuilder[*Comp](spec).WithSimulation(s).Build("ROB")
	for _, name := range []string{"Top", "Bottom", "Control"} {
		out := 8
		if name == "Bottom" {
			out = bottomWidth
		}
		p := twowaybuffered.MakeBuilder().WithSimulation(s).
			WithSpec(twowaybuffered.Spec{IncomingCapacity: 8, OutgoingCapacity: out}).Build()
		c.BindPort(name, p)
		(&noopConn{}).BindPort(p)
	}
	require.NoError(t, s.Initialize())
	return s, c
}

func read(c *Comp, addr uint64) messaging.Msg {
	return messaging.Msg{ID: c.NewID(), Src: "CU", Dst: c.Ports.Top.AsRemote(), TrafficBytes: 12,
		Payload: memprotocol.ReadReq{Address: addr, AccessByteSize: 4}}
}

func batch(c *Comp, addresses ...uint64) messaging.Msg {
	reqs := make([]messaging.Msg, len(addresses))
	for i, addr := range addresses {
		reqs[i] = read(c, addr)
	}
	return batchmemprotocol.NewReadReq(c.NewID(), reqs)
}

func take(t *testing.T, p messaging.Port) messaging.Msg {
	t.Helper()
	msg, ok := p.RetrieveOutgoing()
	require.True(t, ok)
	return msg
}

func answer(c *Comp, lower messaging.Msg) {
	result := byte(lower.Payload.(memprotocol.ReadReq).Address)
	c.Ports.Bottom.Deliver(messaging.Msg{ID: c.NewID(), Src: c.Spec.Bottom,
		Dst: c.Ports.Bottom.AsRemote(), RspTo: lower.ID, Payload: memprotocol.DataReadyRsp{Data: []byte{result}}})
}

func TestBatchAdmission(t *testing.T) {
	_, c := batchROB(t, 6, 2, false)
	first, second, third := batch(c, 1, 2), batch(c, 3, 4), batch(c, 5, 6, 7)
	for _, msg := range []messaging.Msg{first, second, third} {
		c.Ports.Top.Deliver(msg)
	}
	modelingtest.Tick(c)
	require.Len(t, c.State.Transactions, 4)
	require.Equal(t, 1, c.Ports.Top.IncomingBuf().Size())
	for _, addr := range []uint64{1, 2} {
		msg := take(t, c.Ports.Bottom)
		require.Equal(t, addr, msg.Payload.(memprotocol.ReadReq).Address)
		answer(c, msg)
	}
	modelingtest.Tick(c)
	require.Len(t, c.State.Transactions, 4, "with two free entries a group of three waits intact")
	require.Equal(t, 1, c.Ports.Top.IncomingBuf().Size())
	for _, addr := range []uint64{3, 4} {
		msg := take(t, c.Ports.Bottom)
		require.Equal(t, addr, msg.Payload.(memprotocol.ReadReq).Address)
	}
	modelingtest.Tick(c) // release two and admit the group of three
	require.Zero(t, c.Ports.Top.IncomingBuf().Size())
	require.Len(t, c.State.Transactions, 5)
	for _, member := range first.Payload.(batchmemprotocol.BatchReadReq).Members {
		require.Equal(t, member.ID, take(t, c.Ports.Top).RspTo)
	}
}

func TestBatchKeepsIssueAndAdmissionBudgetsSeparate(t *testing.T) {
	_, c := batchROB(t, 12, 4, false)
	c.Ports.Top.Deliver(batch(c, 1, 2))
	c.Ports.Top.Deliver(batch(c, 3, 4, 5))
	c.Ports.Top.Deliver(read(c, 6))
	modelingtest.Tick(c)
	require.Len(t, c.State.Transactions, 2, "the following group of three exceeds this tick's two remaining slots")
	require.Equal(t, 2, c.Ports.Top.IncomingBuf().Size())
	modelingtest.Tick(c) // two outgoing slots left: issue two of the three shadow reads
	require.Len(t, c.State.Transactions, 5)
	for _, addr := range []uint64{1, 2, 3, 4} {
		require.Equal(t, addr, take(t, c.Ports.Bottom).Payload.(memprotocol.ReadReq).Address)
	}
	modelingtest.Tick(c)
	for _, addr := range []uint64{5, 6} {
		require.Equal(t, addr, take(t, c.Ports.Bottom).Payload.(memprotocol.ReadReq).Address)
	}
}

func TestPermanentlyOversizedBatchFailsBeforeAdmission(t *testing.T) {
	for _, capacity := range []int{2, 8} {
		_, c := batchROB(t, capacity, 4, false)
		addresses := []uint64{1, 2, 3}
		if capacity == 8 {
			addresses = append(addresses, 4, 5)
		}
		c.Ports.Top.Deliver(batch(c, addresses...))
		require.Panics(t, func() { modelingtest.Tick(c) })
		require.Empty(t, c.State.Transactions)
		require.Equal(t, 1, c.Ports.Top.IncomingBuf().Size())
	}
}

func TestGroupedRetirementAfterCheckpoint(t *testing.T) {
	s, c := batchROB(t, 8, 2, true)
	group, one, ordinary := batch(c, 1, 2, 3), batch(c, 4), read(c, 5)
	for _, req := range []messaging.Msg{group, one, ordinary} {
		c.Ports.Top.Deliver(req)
	}
	modelingtest.Tick(c)
	head, next := take(t, c.Ports.Bottom), take(t, c.Ports.Bottom)
	answer(c, next)
	// Constrain issue to one slot, leaving a shadow in State at the snapshot.
	c.Ports.Bottom.Send(messaging.Msg{ID: c.NewID(), Src: c.Ports.Bottom.AsRemote(), Dst: c.Spec.Bottom})
	modelingtest.Tick(c)
	require.True(t, c.State.Transactions[1].HasRsp)
	require.Len(t, c.State.Pending, 1)
	checkpoint := filepath.Join(t.TempDir(), "partial.tar.gz")
	require.NoError(t, s.SaveCheckpoint(checkpoint))
	restored, c := batchROB(t, 8, 2, true)
	require.NoError(t, restored.LoadCheckpoint(checkpoint))
	take(t, c.Ports.Bottom) // filler
	answer(c, take(t, c.Ports.Bottom))
	modelingtest.Tick(c)
	// The singleton and ordinary request complete before the head.
	answer(c, take(t, c.Ports.Bottom))
	answer(c, take(t, c.Ports.Bottom))
	modelingtest.Tick(c)
	modelingtest.Tick(c)
	require.Zero(t, c.Ports.Top.OutgoingBuf().Size())
	answer(c, head)
	modelingtest.Tick(c)
	for c.Ports.Top.CanSend() {
		c.Ports.Top.Send(messaging.Msg{ID: c.NewID(), Src: c.Ports.Top.AsRemote(), Dst: "CU"})
	}
	modelingtest.Tick(c)
	require.Len(t, c.State.Transactions, 5)
	for c.Ports.Top.OutgoingBuf().Size() > 0 {
		take(t, c.Ports.Top)
	}
	modelingtest.Tick(c)
	for _, req := range []messaging.Msg{group, one} {
		reply := take(t, c.Ports.Top)
		require.Equal(t, req.ID, reply.RspTo)
		require.NotEqual(t, req.ID, reply.ID)
		replies := reply.Payload.(batchmemprotocol.BatchDataReadyRsp).Members
		members := req.Payload.(batchmemprotocol.BatchReadReq).Members
		require.Len(t, replies, len(members))
		for i, m := range members {
			require.Equal(t, m.ID, replies[i].RspTo)
			want := byte(m.Payload.Address)
			require.Equal(t, []byte{want}, replies[i].Payload.Data)
		}
	}
	require.Zero(t, c.Ports.Top.OutgoingBuf().Size(), "retirement budget spent on 3 + 1 entries")
	modelingtest.Tick(c)
	got := take(t, c.Ports.Top)
	require.Equal(t, ordinary.ID, got.RspTo)
	require.IsType(t, memprotocol.DataReadyRsp{}, got.Payload)
	require.Empty(t, c.State.Transactions)
	modelingtest.Tick(c)
	require.Zero(t, c.Ports.Top.OutgoingBuf().Size())
}

func TestDrainFinishesIssuingAdmittedBatch(t *testing.T) {
	_, c := batchROB(t, 4, 1, false)
	first := batch(c, 1, 2)
	c.Ports.Top.Deliver(first)
	modelingtest.Tick(c)
	drain := messaging.Msg{ID: c.NewID(), Src: "CP", Dst: c.Ports.Control.AsRemote(),
		Payload: memcontrolprotocol.Req{Command: memcontrolprotocol.CmdDrain}}
	c.Ports.Control.Deliver(drain)
	c.Ports.Top.Deliver(read(c, 3))
	for _, req := range first.Payload.(batchmemprotocol.BatchReadReq).Members {
		msg := take(t, c.Ports.Bottom)
		require.Equal(t, req.Payload, msg.Payload)
		answer(c, msg)
		modelingtest.Tick(c)
	}
	for range 3 {
		modelingtest.Tick(c)
	}
	require.Equal(t, drain.ID, take(t, c.Ports.Control).RspTo)
	require.Equal(t, 1, c.Ports.Top.IncomingBuf().Size())
	require.Zero(t, c.Ports.Bottom.OutgoingBuf().Size())
}

func TestDefaultRetiresReadyBatchPrefix(t *testing.T) {
	_, c := batchROB(t, 2, 2, false)
	first := read(c, 1)
	second := read(c, 2)
	require.False(t, c.Spec.BatchResponses)
	c.Ports.Top.Deliver(batchmemprotocol.NewReadReq(c.NewID(), []messaging.Msg{first, second}))
	modelingtest.Tick(c)
	answer(c, take(t, c.Ports.Bottom))
	shadow := take(t, c.Ports.Bottom)
	modelingtest.Tick(c)
	modelingtest.Tick(c)
	require.Equal(t, first.ID, take(t, c.Ports.Top).RspTo)
	require.Len(t, c.State.Transactions, 1)
	answer(c, shadow)
	modelingtest.Tick(c)
	modelingtest.Tick(c)
	got := take(t, c.Ports.Top)
	require.Equal(t, second.ID, got.RspTo)
	require.IsType(t, memprotocol.DataReadyRsp{}, got.Payload)
}

type batchSender struct{}

func (batchSender) Name() string { return "CU" }

func TestResetDropsUnissuedBatchMembers(t *testing.T) {
	_, c := batchROB(t, 4, 1, true)
	tracker := c.TaskTracker()
	rec := &tracingtest.LeakRecorder{}
	tracker.Subscribe(rec, c)
	group := batch(c, 1, 2, 3)
	members := group.Payload.(batchmemprotocol.BatchReadReq).Members
	sent := make(map[uint64]uint64)
	for _, member := range members {
		sent[member.ID] = tracker.StartReqOut(batchSender{}, member.Message(group.Src, group.Dst), 0)
	}
	c.Ports.Top.Deliver(group)
	modelingtest.Tick(c)
	issued := take(t, c.Ports.Bottom)
	require.Len(t, c.State.Pending, 2)
	open := rec.OpenTasks()
	require.Len(t, open, len(members)+1, "one req_in per member and one issued req_out")
	byMessage := make(map[uint64]tasks.Task)
	for _, task := range open {
		byMessage[task.MsgID] = task
	}
	for _, member := range members {
		task := byMessage[member.ID]
		require.Equal(t, tasks.KindReqIn, task.Kind)
		require.Equal(t, sent[member.ID], task.ParentID)
	}
	shadow := byMessage[issued.ID]
	require.Equal(t, tasks.KindReqOut, shadow.Kind)
	require.Equal(t, byMessage[members[0].ID].ID, shadow.ParentID)
	reset := messaging.Msg{ID: c.NewID(), Src: "CP", Dst: c.Ports.Control.AsRemote(),
		Payload: memcontrolprotocol.Req{Command: memcontrolprotocol.CmdReset}}
	c.Ports.Control.Deliver(reset)
	modelingtest.Tick(c)
	answer(c, issued)
	modelingtest.Tick(c)
	require.Equal(t, reset.ID, take(t, c.Ports.Control).RspTo)
	require.Empty(t, rec.OpenTasks(), "Reset must end all four ROB tasks")
	for _, taskID := range sent {
		tracker.EndReqOut(taskID)
	}
	require.Empty(t, c.State.Transactions)
	require.Empty(t, c.State.Pending)
	require.Zero(t, c.Ports.Bottom.OutgoingBuf().Size())
	require.Zero(t, c.Ports.Top.OutgoingBuf().Size())
}

func TestRejectInvalidROBCapacityOrWidth(t *testing.T) {
	for _, spec := range []Spec{{BufferSize: 1}, {NumReqPerCycle: 1}} {
		c := &Comp{}
		c.Spec = spec
		require.Panics(t, func() { c.Middlewares.Initialize(c) })
	}
}

func TestWriteBatchRetirement(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		_, c := batchROB(t, 4, 2, grouped)
		writes := []messaging.Msg{read(c, 1), read(c, 2)}
		for i := range writes {
			writes[i].Payload = memprotocol.WriteReq{PID: 3, Address: uint64(i * 4),
				Data: []byte{byte(i), 7}, DirtyMask: []bool{false, true}}
		}
		req := batchmemprotocol.NewWriteReq(c.NewID(), writes)
		c.Ports.Top.Deliver(req)
		modelingtest.Tick(c)
		shadows := []messaging.Msg{take(t, c.Ports.Bottom), take(t, c.Ports.Bottom)}
		for i := len(shadows) - 1; i >= 0; i-- {
			require.Equal(t, writes[i].Payload, shadows[i].Payload)
			c.Ports.Bottom.Deliver(messaging.Msg{ID: c.NewID(), Src: c.Spec.Bottom, Dst: c.Ports.Bottom.AsRemote(),
				RspTo: shadows[i].ID, Payload: memprotocol.WriteDoneRsp{}})
			modelingtest.Tick(c)
			require.Zero(t, c.Ports.Top.OutgoingBuf().Size())
		}
		modelingtest.Tick(c)
		if grouped {
			rsp := take(t, c.Ports.Top)
			require.Equal(t, req.ID, rsp.RspTo)
			acks := rsp.Payload.(batchmemprotocol.BatchWriteDoneRsp).Members
			require.Len(t, acks, len(writes))
			for i, ack := range acks {
				require.Equal(t, writes[i].ID, ack.RspTo)
				require.IsType(t, memprotocol.WriteDoneRsp{}, ack.Payload)
			}
		} else {
			for _, w := range writes {
				rsp := take(t, c.Ports.Top)
				require.Equal(t, w.ID, rsp.RspTo)
				require.IsType(t, memprotocol.WriteDoneRsp{}, rsp.Payload)
			}
		}
		require.Empty(t, c.State.Transactions)
	}
}

func TestMismatchedLowerReplyDoesNotCompleteRequest(t *testing.T) {
	for _, reqPayload := range []any{memprotocol.ReadReq{}, memprotocol.WriteReq{}} {
		_, c := batchROB(t, 4, 2, true)
		req := read(c, 0)
		req.Payload = reqPayload
		rsp := messaging.Msg{ID: c.NewID(), Src: c.Spec.Bottom, Dst: c.Ports.Bottom.AsRemote()}
		if _, isRead := reqPayload.(memprotocol.ReadReq); isRead {
			c.Ports.Top.Deliver(batchmemprotocol.NewReadReq(c.NewID(), []messaging.Msg{req}))
			rsp.Payload = memprotocol.WriteDoneRsp{}
		} else {
			c.Ports.Top.Deliver(batchmemprotocol.NewWriteReq(c.NewID(), []messaging.Msg{req}))
			rsp.Payload = memprotocol.DataReadyRsp{Data: []byte{3}}
		}
		modelingtest.Tick(c)
		rsp.RspTo = take(t, c.Ports.Bottom).ID
		c.Ports.Bottom.Deliver(rsp)
		require.Panics(t, func() { modelingtest.Tick(c) })
		require.False(t, c.State.Transactions[0].HasRsp)
		require.Empty(t, c.State.Transactions[0].RspData)
		require.Zero(t, c.Ports.Top.OutgoingBuf().Size())
	}
}
