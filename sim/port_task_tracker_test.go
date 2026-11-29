package sim_test

import (
	"testing"

	"github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/messaging/twowaybuffered"
	"github.com/sarchlab/akita/v5/sim/tasks"
	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

// This owner deliberately has no tracker, clock, or ID-allocation methods.
type namedPortOwner struct{ name string }

func (o *namedPortOwner) Name() string { return o.name }
func (o *namedPortOwner) BindPort(slot string, p messaging.Port) {
	p.BindOwner(o, o.name+"."+slot)
}
func (*namedPortOwner) NotifyRecv(messaging.Port)     {}
func (*namedPortOwner) NotifyPortFree(messaging.Port) {}

type taskPortConnection struct{}

func (*taskPortConnection) Name() string                   { return "Link" }
func (c *taskPortConnection) BindPort(p messaging.Port)    { p.BindConnection(c) }
func (*taskPortConnection) NotifySend(messaging.Port)      {}
func (*taskPortConnection) NotifyAvailable(messaging.Port) {}

type portTaskEvents struct {
	tasks.NopObserver
	starts, ends []tasks.Task
}

func (r *portTaskEvents) TaskStarted(task tasks.Task) { r.starts = append(r.starts, task) }
func (r *portTaskEvents) TaskEnded(task tasks.Task)   { r.ends = append(r.ends, task) }

func TestRegisteredPortTracksWithoutOwnerTrackerMethod(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			builder := sim.MakeBuilder()
			if enabled {
				builder = builder.WithTaskTracking()
			}
			s := builder.Build()
			owner := &namedPortOwner{name: "Agent"}
			s.RegisterComponent(owner)
			p := twowaybuffered.MakeBuilder().
				WithSimulation(s).
				WithSpec(twowaybuffered.Spec{IncomingCapacity: 2, OutgoingCapacity: 2}).
				Build()
			owner.BindPort("Port", p)
			s.RegisterPort(p)
			(&taskPortConnection{}).BindPort(p)
			componentEvents, portEvents := &portTaskEvents{}, &portTaskEvents{}
			if enabled {
				s.TaskTracker().Subscribe(componentEvents, owner)
				s.TaskTracker().Subscribe(portEvents, p)
			}
			require.NoError(t, s.Initialize())
			advanceTaskClock(t, s, 10)
			ids := []uint64{s.NewID(), s.NewID(), s.NewID(), s.NewID()}
			for i := 0; i < len(ids); i += 2 {
				p.Send(messaging.Msg{ID: ids[i], Src: p.AsRemote(), Dst: "Peer.Port"})
				p.Deliver(messaging.Msg{ID: ids[i+1], Src: "Peer.Port", Dst: p.AsRemote()})
			}
			nextID := s.NewID()
			if enabled {
				require.Equal(t, ids[3]+5, nextID, "exactly four buffer tasks use the simulation allocator")
			} else {
				require.Equal(t, ids[3]+1, nextID, "disabled port tracking allocates no IDs")
			}
			advanceTaskClock(t, s, 20)
			for range 2 {
				_, ok := p.RetrieveOutgoing()
				require.True(t, ok)
				_, ok = p.RetrieveIncoming()
				require.True(t, ok)
			}
			if enabled {
				require.Len(t, portEvents.starts, len(ids))
				require.Len(t, portEvents.ends, len(ids))
				require.Equal(t, portEvents.starts, componentEvents.starts)
				require.Equal(t, portEvents.ends, componentEvents.ends)
				for i, direction := range []string{"outgoing", "incoming", "outgoing", "incoming"} {
					ended := portEvents.ends[i]
					require.Equal(t, "Agent.Port."+direction, portEvents.starts[i].Location)
					require.Equal(t, "Agent.Port."+direction, ended.Location)
					require.Equal(t, timing.VTimeInPicoSec(10), ended.StartTime)
					require.Equal(t, timing.VTimeInPicoSec(20), ended.EndTime)
					require.Equal(t, ids[i], ended.MsgID)
				}
				t.Log("A custom owner without a tracker getter produced four port buffer tasks over [10,20], " +
					"visible to port and component subscribers")
			}
			require.NoError(t, s.Terminate())
		})
	}
}

func TestSelectionSkipsTasksBeforeAllocatingIDs(t *testing.T) {
	owner := &namedPortOwner{name: "Agent"}
	var startsConsidered []string
	s := sim.MakeBuilder().WithTaskSelection(tasks.Selection{
		PortBuffer: func(_ messaging.Port, msg messaging.Msg, incoming bool) bool {
			return incoming && msg.Src == "Agent.Port"
		},
		Start: func(_ tasks.Owner, info tasks.StartInfo) bool {
			startsConsidered = append(startsConsidered, info.Kind)
			return info.Kind != tasks.KindReqOut
		},
	}).Build()
	s.RegisterComponent(owner)
	p := twowaybuffered.MakeBuilder().WithSimulation(s).Build()
	owner.BindPort("Port", p)
	s.RegisterPort(p)
	(&taskPortConnection{}).BindPort(p)
	events := &portTaskEvents{}
	tracker := s.TaskTracker()
	tracker.Subscribe(events)
	require.NoError(t, s.Initialize())
	defer func() { require.NoError(t, s.Terminate()) }()

	msg := messaging.Msg{ID: s.NewID(), Src: p.AsRemote(), Dst: "Peer.Port"}
	require.Zero(t, tracker.StartReqOut(owner, msg, 0))
	p.Send(msg)
	_, ok := p.RetrieveOutgoing()
	require.True(t, ok)
	p.Deliver(msg)
	p.AddIncomingMilestone(messaging.WaitReason{})
	_, ok = p.RetrieveIncoming()
	require.True(t, ok)
	req := tracker.StartReqIn(owner, msg)
	tracker.EndReqIn(req)
	require.Equal(t, msg.ID+3, s.NewID())
	require.Equal(t, []string{tasks.KindReqOut, tasks.KindIncomingBuffer, tasks.KindReqIn}, startsConsidered)
	require.Len(t, events.ends, 2)
	require.Equal(t, tasks.KindIncomingBuffer, events.ends[0].Kind)
	require.Equal(t, tasks.KindReqIn, events.ends[1].Kind)
	require.Zero(t, events.ends[1].ParentID)
}

func TestPortTrackerCannotBeReboundAcrossSimulations(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			builder := sim.MakeBuilder()
			if enabled {
				builder = builder.WithTaskTracking()
			}
			first, second := builder.Build(), sim.MakeBuilder().WithTaskTracking().Build()
			p := twowaybuffered.MakeBuilder().WithSimulation(first).Build()
			(&namedPortOwner{name: "Agent"}).BindPort("Port", p)
			first.RegisterPort(p)
			require.PanicsWithValue(t, "assembly: element belongs to another simulation", func() { second.RegisterPort(p) })
			require.Empty(t, second.Ports())
			own := twowaybuffered.MakeBuilder().WithSimulation(second).Build()
			(&namedPortOwner{name: "Agent"}).BindPort("Port", own)
			require.NotPanics(t, func() { second.RegisterPort(own) })
			require.NoError(t, first.Terminate())
			require.NoError(t, second.Terminate())
		})
	}
}

func TestDuplicatePortRegistrationLeavesInventoryUnchanged(t *testing.T) {
	s := sim.MakeBuilder().WithTaskTracking().Build()
	owner := &namedPortOwner{name: "Agent"}
	p := twowaybuffered.MakeBuilder().WithSimulation(s).Build()
	duplicate := twowaybuffered.MakeBuilder().WithSimulation(s).Build()
	owner.BindPort("Port", p)
	owner.BindPort("Port", duplicate)
	s.RegisterPort(p)
	require.Panics(t, func() { s.RegisterPort(duplicate) })
	require.Equal(t, []messaging.Port{p}, s.Ports())
	require.NoError(t, s.Terminate())
}
