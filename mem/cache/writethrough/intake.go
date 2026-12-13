package writethrough

import (
	"log"
	"reflect"

	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/tasks"
)

type intake struct {
	cache *pipelineMW
}

func (s *intake) Tick() bool {
	next := &s.cache.comp.State
	if next.IsDraining {
		// A draining cache admits no new traffic so its in-flight work can
		// quiesce; requests queued on Top resume after the cache is Enabled.
		return false
	}

	if next.Maintenance.Resume(&next.DirBuf) {
		return true
	}
	return next.Maintenance.Admit(s.acceptTop, s.issueMaintenanceLookup)
}

func (s *intake) acceptTop() bool {
	next := &s.cache.comp.State
	msg, ok := s.cache.topPort().PeekIncoming()
	if !ok {
		return false
	}

	if next.AdmissionMsgID != msg.ID {
		next.AdmissionMsgID = msg.ID
		next.WaitingForDir = false
	}
	if s.countActive(next) >= s.cache.comp.Spec.MaxInFlightRequests {
		return false
	}

	// A concurrent-transaction slot is free: the hardware-resource wait the
	// request spent at the head of the Top buffer is over. This admission wait
	// belongs to the incoming-buffer task; req_in (opened at retrieve, below)
	// covers only the processing that follows.
	if !next.WaitingForDir {
		s.cache.topPort().AddIncomingMilestone(
			tasks.Reason(tasks.MilestoneKindHardwareResource, s.cache.comp.Name()+".trans"))
		next.WaitingForDir = true
	}

	dirBuf := &next.DirBuf
	blocked := next.Maintenance.Blocks(msg, s.cache.comp.Spec.Log2BlockSize)
	if blocked && len(next.Maintenance.Deferred) >= s.cache.comp.Spec.NumReqPerCycle ||
		!blocked && !dirBuf.CanPush() {
		return false
	}

	// The directory buffer has room: the at-head wait for a free dirBuf slot is
	// over (also on the incoming-buffer task).
	s.cache.topPort().AddIncomingMilestone(
		tasks.Reason(tasks.MilestoneKindHardwareResource, s.cache.comp.Name()+".dir_buf"))

	transIdx := s.createTransaction(msg)

	if blocked {
		next.Maintenance.Deferred = append(next.Maintenance.Deferred, transIdx)
	} else {
		dirBuf.Push(transIdx)
	}

	s.cache.topPort().RetrieveIncoming()
	next.AdmissionMsgID = 0
	next.WaitingForDir = false

	next.Transactions[transIdx].RecvTaskID = s.cache.comp.TaskTracker().StartReqIn(s.cache.comp, msg)

	return true
}

func (s *intake) countActive(state *state) int {
	count := 0
	for i := range state.Transactions {
		if !state.Transactions[i].Removed {
			count++
		}
	}
	return count
}

func (s *intake) createTransaction(msg messaging.Msg) int {
	next := &s.cache.comp.State

	var t transactionState
	switch content := msg.Payload.(type) {
	case memprotocol.ReadReq:
		m := msg

		t = transactionState{
			ID:                 s.cache.comp.NewID(),
			HasRead:            true,
			ReadMeta:           m,
			ReadAddress:        content.Address,
			ReadNonTemporal:    content.NonTemporal,
			ReadAccessByteSize: content.AccessByteSize,
			ReadPID:            content.PID,
		}
	case memprotocol.WriteReq:
		m := msg

		t = transactionState{
			ID:             s.cache.comp.NewID(),
			HasWrite:       true,
			WriteMeta:      m,
			WriteAddress:   content.Address,
			WriteData:      content.Data,
			WriteDirtyMask: content.DirtyMask,
			WritePID:       content.PID,
		}

		if t.WriteDirtyMask == nil {
			t.WriteDirtyMask = make([]bool, len(content.Data))
			for i := range t.WriteDirtyMask {
				t.WriteDirtyMask[i] = true
			}
		}
	default:
		log.Panicf("cannot process request of type %s\n",
			reflect.TypeOf(msg.Payload))
		return -1
	}

	return s.allocTransaction(next, t)
}

// allocTransaction stores t in the Transactions slice and returns its index.
// Completed transactions are marked Removed but their slots are never deleted
// (other stages hold indices into the slice via DirBuf/BankBufs/MSHR, so
// indices must stay stable). Reuse a Removed slot when one is available so the
// slice stays bounded by the number of active transactions instead of growing
// with every request ever issued.
func (s *intake) allocTransaction(next *state, t transactionState) int {
	for i := range next.Transactions {
		if next.Transactions[i].Removed {
			next.Transactions[i] = t
			return i
		}
	}

	next.Transactions = append(next.Transactions, t)
	return len(next.Transactions) - 1
}
