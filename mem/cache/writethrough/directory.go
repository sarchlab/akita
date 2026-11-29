package writethrough

import (
	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/mem/cache/internal/maintenance"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"

	"github.com/sarchlab/akita/v5/sim/queueing"
	"github.com/sarchlab/akita/v5/sim/tasks"
)

type directory struct {
	cache *pipelineMW
}

func (d *directory) Tick() (madeProgress bool) {
	next := &d.cache.comp.State

	// A transaction is admitted before the step of the same tick, so the
	// directory clock reads cycle at admission and cycle+1 at the drain.
	cycle := d.cache.currentCycle()
	next.DirStep = cycle
	madeProgress = d.acceptIntoPipeline() || madeProgress
	next.DirStep = cycle + 1
	madeProgress = next.DirPipeline.DrainReady(&next.DirPostBuf) || madeProgress
	madeProgress = d.processPostPipeline() || madeProgress

	return madeProgress
}

// acceptIntoPipeline moves transactions from the directory buffer into the
// directory pipeline, up to NumReqPerCycle per cycle and while the pipeline has
// room.
func (d *directory) acceptIntoPipeline() bool {
	spec := d.cache.comp.Spec
	next := &d.cache.comp.State
	admitted := 0

	cache.ScanWindow(&next.DirBuf, 1, func(_, transIdx int) cache.ScanVerdict {
		if admitted >= spec.NumReqPerCycle || !d.pipelineHasRoom() {
			return cache.ScanStop
		}

		d.admit(transIdx)
		admitted++

		return cache.ScanTake
	})

	return admitted > 0
}

// pipelineHasRoom reports whether the directory pipeline, or the post-pipeline
// buffer that a zero-latency directory enters directly, can take a transaction.
func (d *directory) pipelineHasRoom() bool {
	next := &d.cache.comp.State
	if d.cache.comp.Spec.DirLatency == 0 {
		return next.DirPostBuf.CanPush()
	}

	return next.DirPipeline.CanPush()
}

// admit starts the directory lookup of a transaction. It opens a pipeline
// subtask (child of the req_in) so the directory latency is attributed rather
// than left as a gap between the buffer task and the post-lookup milestones.
// The subtask is closed when the transaction leaves the post-pipeline buffer.
func (d *directory) admit(transIdx int) {
	next := &d.cache.comp.State
	trans := &next.Transactions[transIdx]
	trans.DirPipelineTaskID = d.cache.comp.TaskTracker().StartTask(d.cache.comp, tasks.StartInfo{
		ParentID: trans.RecvTaskID,
		Kind:     tasks.KindPipeline,
		What:     d.cache.comp.Name() + ".dir_pipeline",
	})

	if d.cache.comp.Spec.DirLatency == 0 {
		next.DirPostBuf.Push(transIdx)
	} else {
		next.DirPipeline.Push(transIdx)
	}
}

// processPostPipeline issues transactions that have left the directory
// pipeline, up to NumReqPerCycle per cycle. The pipeline traversal is marked as
// work on the req_in before lookup (so it is not absorbed by a same-tick
// hardware-resource/data milestone emitted inside the lookup; emitted before a
// failed attempt so a retry still records it and the (Kind, What) dedup keeps
// the first), and the pipeline subtask is closed once the transaction is issued.
func (d *directory) processPostPipeline() (madeProgress bool) {
	spec := d.cache.comp.Spec
	next := &d.cache.comp.State
	issued := 0

	cache.ScanWindow(&next.DirPostBuf, 1, func(_, transIdx int) cache.ScanVerdict {
		if issued >= spec.NumReqPerCycle {
			return cache.ScanStop
		}

		trans := &next.Transactions[transIdx]
		d.cache.comp.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: trans.RecvTaskID,
			Kind:   tasks.MilestoneKindWork,
			What:   d.cache.comp.Name() + ".dir_pipeline",
		})

		sentWrite := trans.HasWriteToBottom
		if !d.issue(trans, transIdx) {
			// A partial-line write miss can send its write-through and then
			// find no room for its fetch. It stays queued for the fetch.
			if trans.HasWriteToBottom && !sentWrite {
				d.cache.comp.TaskTracker().EndTask(trans.DirPipelineTaskID)
				madeProgress = true
			}

			return cache.ScanStop
		}

		d.cache.comp.TaskTracker().EndTask(trans.DirPipelineTaskID)
		issued++

		return cache.ScanTake
	})

	return madeProgress || issued > 0
}

// issue performs the directory lookup of a transaction and sends it on. It
// reports whether the transaction left the directory stage.
func (d *directory) issue(trans *transactionState, transIdx int) bool {
	if trans.MaintenanceLookup {
		spec := d.cache.comp.Spec
		next := &d.cache.comp.State
		next.Maintenance.VisitLine(&next.DirectoryState, spec.blockSize(), trans.LookupAddress, maintenance.Invalidate)
		next.Maintenance.LookupsInFlight--
		trans.Removed = true

		return true
	}

	if trans.HasRead {
		return d.processRead(trans, transIdx)
	}

	return d.processWrite(trans, transIdx)
}

func (d *directory) processRead(trans *transactionState, transIdx int) bool {
	addr := trans.ReadAddress
	pid := trans.ReadPID
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize
	next := &d.cache.comp.State

	entryIdx, mshrFound := cache.MSHRQuery(
		&next.MSHRState, pid, cacheLineID)
	if mshrFound {
		return d.processMSHRHit(trans, entryIdx, transIdx)
	}

	setID, wayID, found := cache.DirectoryLookup(
		&next.DirectoryState, spec.NumSets, int(blockSize),
		pid, cacheLineID)
	if found && next.DirectoryState.Sets[setID].Blocks[wayID].IsValid {
		return d.processReadHit(trans, setID, wayID, transIdx)
	}

	return d.processReadMiss(trans, transIdx)
}

func (d *directory) processMSHRHit(
	trans *transactionState,
	entryIdx int,
	transIdx int,
) bool {
	next := &d.cache.comp.State

	next.MSHRState.Entries[entryIdx].TransactionIndices =
		append(next.MSHRState.Entries[entryIdx].TransactionIndices,
			transIdx)

	if trans.HasRead {
		d.cache.comp.TaskTracker().AddTag(tasks.Tag{
			TaskID: trans.RecvTaskID,
			What:   "read-mshr-hit",
		})
	} else {
		d.cache.comp.TaskTracker().AddTag(tasks.Tag{
			TaskID: trans.RecvTaskID,
			What:   "write-mshr-hit",
		})
	}

	return true
}

func (d *directory) processReadHit(
	trans *transactionState,
	setID, wayID int,
	transIdx int,
) bool {
	next := &d.cache.comp.State
	block := &next.DirectoryState.Sets[setID].Blocks[wayID]
	if block.IsLocked {
		return false
	}

	bankBuf := d.getBankBuf(setID, wayID)
	if !bankBuf.CanPush() {
		return false
	}

	trans.BlockSetID = setID
	trans.BlockWayID = wayID
	trans.HasBlock = true
	trans.BankAction = bankActionReadHit

	nextBlock := &next.DirectoryState.Sets[setID].Blocks[wayID]
	nextBlock.ReadCount++
	cache.DirectoryVisit(&next.DirectoryState, setID, wayID)

	bankBuf.Push(transIdx)

	d.cache.comp.TaskTracker().AddTag(tasks.Tag{
		TaskID: trans.RecvTaskID,
		What:   "read-hit",
	})

	return true
}

func (d *directory) processReadMiss(trans *transactionState, transIdx int) bool {
	addr := trans.ReadAddress
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize
	next := &d.cache.comp.State

	victimSetID, victimWayID := cache.DirectoryFindVictim(
		&next.DirectoryState, spec.NumSets, int(blockSize), cacheLineID)
	victim := &next.DirectoryState.Sets[victimSetID].Blocks[victimWayID]
	if victim.IsLocked || victim.ReadCount > 0 {
		return false
	}

	if cache.MSHRIsFull(&next.MSHRState, spec.NumMSHREntries) {
		return false
	}

	if !d.fetchFromBottom(trans, victimSetID, victimWayID, transIdx) {
		return false
	}

	d.cache.comp.TaskTracker().AddTag(tasks.Tag{
		TaskID: trans.RecvTaskID,
		What:   "read-miss",
	})

	return true
}

func (d *directory) processWrite(trans *transactionState, transIdx int) bool {
	addr := trans.WriteAddress
	pid := trans.WritePID
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize
	next := &d.cache.comp.State

	entryIdx, mshrFound := cache.MSHRQuery(
		&next.MSHRState, pid, cacheLineID)
	if mshrFound {
		ok := d.writeBottom(trans)
		if ok {
			// The coalesced write's data is merged into the fetcher's
			// fill data (see mergeMSHRData) and reaches storage only when
			// the fetcher's bankActionWriteFetched stage runs. Record the
			// fetcher so writeTransIsReady can gate completion on that.
			entry := &next.MSHRState.Entries[entryIdx]
			trans.WaitForMSHRFill = true
			trans.MSHRFillFetcherIdx = entry.TransactionIndices[0]

			return d.processMSHRHit(trans, entryIdx, transIdx)
		}

		return false
	}

	setID, wayID, found := cache.DirectoryLookup(
		&next.DirectoryState, spec.NumSets, int(blockSize),
		pid, cacheLineID)
	if found && next.DirectoryState.Sets[setID].Blocks[wayID].IsValid {
		return d.handleWriteHit(trans, setID, wayID, transIdx)
	}

	return d.handleWriteMiss(trans, transIdx)
}

func (d *directory) writeBottom(trans *transactionState) bool {
	addr := trans.WriteAddress
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize

	writeToBottom := messaging.Msg{Payload: memprotocol.WriteReq{
		// Route by cache-line ID so the write-through write and the
		// corresponding read-fill always target the same lower-memory port,
		// preserving per-line ordering.

		Address:   addr,
		PID:       trans.WritePID,
		Data:      trans.WriteData,
		DirtyMask: trans.WriteDirtyMask},
		ID:  d.cache.comp.NewID(),
		Src: d.cache.bottomPort().AsRemote(),

		Dst: d.cache.findPort(cacheLineID),

		TrafficBytes: len(trans.WriteData) + 12,
	}

	if !d.cache.bottomPort().CanSend() {
		return false
	}

	trans.WriteTaskID = d.cache.comp.TaskTracker().StartReqOut(d.cache.comp, writeToBottom, trans.RecvTaskID)
	d.cache.bottomPort().Send(writeToBottom)

	trans.HasWriteToBottom = true
	trans.WriteToBottomMeta = writeToBottom
	trans.WriteToBottomPID = trans.WritePID
	trans.WriteToBottomData = trans.WriteData
	trans.WriteToBottomDirtyMask = trans.WriteDirtyMask

	return true
}

func (d *directory) fetchFromBottom(
	trans *transactionState,
	victimSetID, victimWayID int,
	transIdx int,
) bool {
	addr := trans.Address()
	pid := trans.PID()
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize
	next := &d.cache.comp.State

	bottomModule := d.cache.findPort(cacheLineID)
	readToBottom := messaging.Msg{Payload: memprotocol.ReadReq{
		Address:        cacheLineID,
		PID:            pid,
		AccessByteSize: blockSize,
	},
		ID:  d.cache.comp.NewID(),
		Src: d.cache.bottomPort().AsRemote(),
		Dst: bottomModule}

	readToBottom.TrafficBytes = 12

	if !d.cache.bottomPort().CanSend() {
		return false
	}

	trans.ReadTaskID = d.cache.comp.TaskTracker().StartReqOut(d.cache.comp, readToBottom, trans.RecvTaskID)
	d.cache.bottomPort().Send(readToBottom)

	trans.HasReadToBottom = true
	trans.ReadToBottomMeta = readToBottom
	trans.ReadToBottomPID = pid
	trans.BlockSetID = victimSetID
	trans.BlockWayID = victimWayID
	trans.HasBlock = true

	entryIdx := cache.MSHRAdd(
		&next.MSHRState, spec.NumMSHREntries, pid, cacheLineID)
	entry := &next.MSHRState.Entries[entryIdx]
	entry.TransactionIndices = append(entry.TransactionIndices,
		transIdx)
	entry.HasReadReq = true
	entry.ReadReq = readToBottom
	entry.HasBlock = true
	entry.BlockSetID = victimSetID
	entry.BlockWayID = victimWayID

	victim := &next.DirectoryState.Sets[victimSetID].Blocks[victimWayID]
	victim.Tag = cacheLineID
	victim.PID = uint32(pid)
	victim.IsValid = true
	victim.IsLocked = true
	cache.DirectoryVisit(&next.DirectoryState, victimSetID, victimWayID)

	return true
}

func (d *directory) getBankBuf(setID, wayID int) *queueing.Buffer[int] {
	next := &d.cache.comp.State
	numWaysPerSet := d.cache.comp.Spec.NumWays
	blockID := setID*numWaysPerSet + wayID
	bankID := blockID % len(next.BankBufs)

	return &next.BankBufs[bankID]
}
