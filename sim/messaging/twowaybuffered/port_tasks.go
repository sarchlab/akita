package twowaybuffered

import (
	"reflect"

	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/queueing"
	"github.com/sarchlab/akita/v5/sim/tasks"
	"github.com/sarchlab/akita/v5/sim/timing"
)

// bufferEntry keeps lifecycle state beside the message and checkpoints both.
type bufferEntry struct {
	Message           messaging.Msg         `json:"message"`
	TaskID            uint64                `json:"task_id"`
	LastMilestoneTime timing.VTimeInPicoSec `json:"last_milestone_time"`
}

var _ tasks.Owner = (*Port)(nil)

// AddIncomingMilestone records a resolved wait on the current incoming head.
func (p *Port) AddIncomingMilestone(reason messaging.WaitReason) {
	if p.simulation.TaskTracker() == nil {
		return
	}
	p.lock.Lock()
	defer p.lock.Unlock()
	p.headMilestone(&p.incomingBuf, reason, true)
}

// AddOutgoingMilestone records a resolved wait on the current outgoing head.
func (p *Port) AddOutgoingMilestone(reason messaging.WaitReason) {
	if p.simulation.TaskTracker() == nil {
		return
	}
	p.lock.Lock()
	defer p.lock.Unlock()
	p.headMilestone(&p.outgoingBuf, reason, false)
}

func (p *Port) startBufferTask(msg messaging.Msg, incoming bool) bufferEntry {
	entry := bufferEntry{Message: msg}
	tracker := p.simulation.TaskTracker()
	if !tracker.TracksPortBuffer(p, msg, incoming) {
		return entry
	}
	kind, suffix, location := tasks.KindOutgoingBuffer, ".outgoing", &p.outgoingTaskLocation
	if incoming {
		kind, suffix, location = tasks.KindIncomingBuffer, ".incoming", &p.incomingTaskLocation
	}
	if *location == "" {
		*location = p.name + suffix
	}
	what := "metadata"
	if typ := reflect.TypeOf(msg.Payload); typ != nil {
		what = typ.Name()
		if what == "" {
			what = typ.String()
		}
	}
	entry.TaskID = tracker.StartTask(p, tasks.StartInfo{MsgID: msg.ID, Kind: kind,
		What: what, Location: *location, Detail: msg})
	if entry.TaskID != 0 {
		entry.LastMilestoneTime = tracker.CurrentTime()
	}
	return entry
}

func (p *Port) waitReason(reason messaging.WaitReason, incoming bool) messaging.WaitReason {
	if reason.Kind != "" {
		return reason
	}
	if incoming {
		name := ""
		if owner := p.owner; owner != nil {
			name = owner.Name()
		}
		return tasks.Reason(tasks.MilestoneKindConsumer, name)
	}
	name := ""
	if p.conn != nil {
		name = p.conn.Name()
	}
	return tasks.Reason(tasks.MilestoneKindNetworkBusy, name)
}

func (p *Port) headMilestone(buf *queueing.Buffer[bufferEntry], reason messaging.WaitReason, incoming bool) {
	entry, ok := buf.Peek()
	if !ok || entry.TaskID == 0 {
		return
	}
	p.bufferMilestone(&entry, p.waitReason(reason, incoming))
	buf.UpdateFront(entry)
}

func (p *Port) bufferMilestone(entry *bufferEntry, reason messaging.WaitReason) {
	if entry.TaskID == 0 {
		return
	}
	tracker := p.simulation.TaskTracker()
	if tracker == nil {
		return
	}
	now := tracker.CurrentTime()
	if now <= entry.LastMilestoneTime {
		return
	}
	tracker.AddMilestone(tasks.Milestone{TaskID: entry.TaskID,
		Kind: tasks.MilestoneKind(reason.Kind), What: reason.What})
	entry.LastMilestoneTime = now
}

func (p *Port) endBufferTask(entry *bufferEntry, incoming bool) {
	if entry.TaskID == 0 {
		return
	}
	tracker := p.simulation.TaskTracker()
	if tracker == nil {
		return
	}
	p.bufferMilestone(entry, p.waitReason(messaging.WaitReason{}, incoming))
	tracker.EndTask(entry.TaskID)
}
