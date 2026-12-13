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
// room. A transaction whose tag bank has no lookup port left this cycle waits
// in the buffer; the transactions behind it within DirAdmitWindow may pass it.
// Transactions of one bank leave the buffer in the order they entered it,
// because a bank that turns one away has no port for a younger one either.
func (d *directory) acceptIntoPipeline() bool {
	spec := d.cache.comp.Spec
	next := &d.cache.comp.State
	cycle := d.cache.currentCycle()
	budget := d.admitBudget()
	admitted := 0

	cache.ScanWindow(&next.DirBuf, spec.DirAdmitWindow, func(pos, transIdx int) cache.ScanVerdict {
		if admitted >= budget || !d.pipelineHasRoom() {
			return cache.ScanStop
		}

		trans := &next.Transactions[transIdx]
		if trans.MaintenanceLookup {
			// A maintenance lookup takes no tag port and keeps its place in
			// the queue: it neither passes nor is passed.
			if pos != 0 {
				return cache.ScanStop
			}
		} else if !next.TagPorts.Acquire(spec.TagBanks, cycle, trans.Address()>>spec.Log2BlockSize) {
			trans.TagPortWaited = true

			return cache.ScanSkip
		}

		d.admit(transIdx)
		admitted++

		return cache.ScanTake
	})

	return admitted > 0
}

// admitBudget returns how many transactions may start their lookup in a
// cycle. The directory pipeline takes DirectoryWidth transactions per cycle. A
// zero-latency directory has no pipeline to enforce that, so the width bounds
// its admission here, whatever the capacity of the post-pipeline buffer.
func (d *directory) admitBudget() int {
	spec := d.cache.comp.Spec
	if spec.DirLatency == 0 {
		return min(spec.NumReqPerCycle, spec.DirectoryWidth)
	}

	return spec.NumReqPerCycle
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

	if trans.TagPortWaited {
		d.cache.comp.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: trans.RecvTaskID,
			Kind:   tasks.MilestoneKindHardwareResource,
			What:   d.cache.comp.Name() + ".tag_port",
		})
	}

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
// pipeline, up to NumReqPerCycle per cycle. A transaction that waits for an
// earlier access to its own cache line keeps its place; the transactions behind
// it within DirIssueWindow may pass it, except those for the same line. Any
// other reason to wait stalls the queue. This keeps same-line order among the
// entries of the post-pipeline buffer only: with independent lanes, the
// pipeline in front of it can already have delivered two transactions in the
// opposite order. DirPipelineStall selects a pipeline that keeps their order.
//
// The pipeline traversal is marked as work on the req_in before every attempt
// (so it is not absorbed by a same-tick hardware-resource/data milestone
// emitted inside the lookup; emitted before a failed attempt so a retry still
// records it and the (Kind, What) dedup keeps the first), and the pipeline
// subtask is closed once the transaction is issued.
func (d *directory) processPostPipeline() bool {
	spec := d.cache.comp.Spec
	next := &d.cache.comp.State
	slotsUsed := 0

	var blocked cache.BlockedLines

	cache.ScanWindow(&next.DirPostBuf, spec.DirIssueWindow, func(pos, transIdx int) cache.ScanVerdict {
		if slotsUsed >= spec.NumReqPerCycle {
			return cache.ScanStop
		}

		trans := &next.Transactions[transIdx]
		if trans.MaintenanceLookup && pos != 0 {
			return cache.ScanStop
		}

		d.markPipelineWork(trans)

		if d.waitsForLine(trans, &blocked) {
			return cache.ScanSkip
		}

		outcome := d.issue(trans, transIdx)
		if outcome == issueStarted {
			// The write-through went out, which used this issue slot. The
			// transaction stays queued and tries its fetch with the next
			// slot of the cycle, if there is one.
			d.cache.comp.TaskTracker().EndTask(trans.DirPipelineTaskID)
			slotsUsed++

			if slotsUsed >= spec.NumReqPerCycle {
				return cache.ScanStop
			}

			d.markPipelineWork(trans)
			outcome = d.issue(trans, transIdx)
		}

		if outcome != issueDone {
			return cache.ScanStop
		}

		d.cache.comp.TaskTracker().EndTask(trans.DirPipelineTaskID)
		slotsUsed++

		return cache.ScanTake
	})

	return slotsUsed > 0
}

// markPipelineWork marks the directory pipeline traversal as work on the
// transaction's req_in.
func (d *directory) markPipelineWork(trans *transactionState) {
	d.cache.comp.TaskTracker().AddMilestone(tasks.Milestone{
		TaskID: trans.RecvTaskID,
		Kind:   tasks.MilestoneKindWork,
		What:   d.cache.comp.Name() + ".dir_pipeline",
	})
}

// waitsForLine reports whether a transaction must stay behind an earlier
// access to its cache line: one that this scan has passed over, or one that
// holds the line's block. It lists the line of a transaction that waits. With
// a FIFO window the handlers find the same hazard and stall the queue, so the
// check is skipped.
func (d *directory) waitsForLine(trans *transactionState, blocked *cache.BlockedLines) bool {
	spec := d.cache.comp.Spec
	if spec.DirIssueWindow <= 1 || trans.MaintenanceLookup {
		return false
	}

	next := &d.cache.comp.State
	blockSize := uint64(spec.blockSize())
	pid, line := trans.PID(), trans.Address()/blockSize*blockSize

	if blocked.Has(pid, line) {
		return true
	}

	if !spec.SetSelector().LineHazard(&next.DirectoryState, &next.MSHRState,
		spec.NumSets, spec.blockSize(), pid, line, trans.HasWrite) {
		return false
	}

	blocked.Add(pid, line)

	return true
}

// issueOutcome is what an attempt to issue a transaction achieved.
type issueOutcome int

const (
	// issueBlocked leaves the transaction queued as it was.
	issueBlocked issueOutcome = iota
	// issueStarted means the transaction sent its write-through but found no
	// room for its fetch. It used an issue slot and stays queued for the fetch.
	issueStarted
	// issueDone means the transaction left the directory stage.
	issueDone
)

// issuedIf is issueDone when the transaction left the directory stage, and
// issueBlocked otherwise.
func issuedIf(left bool) issueOutcome {
	if left {
		return issueDone
	}

	return issueBlocked
}

// issue performs the directory lookup of a transaction and sends it on.
func (d *directory) issue(trans *transactionState, transIdx int) issueOutcome {
	if trans.MaintenanceLookup {
		spec := d.cache.comp.Spec
		next := &d.cache.comp.State
		next.Maintenance.VisitLine(&next.DirectoryState, spec.SetSelector(), spec.blockSize(),
			trans.LookupAddress, maintenance.Invalidate)
		next.Maintenance.LookupsInFlight--
		trans.Removed = true

		return issueDone
	}

	if trans.HasRead {
		return issuedIf(d.processRead(trans, transIdx))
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

	setID, wayID, found := spec.SetSelector().Lookup(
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

	victimSetID, victimWayID := spec.SetSelector().FindVictim(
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

func (d *directory) processWrite(trans *transactionState, transIdx int) issueOutcome {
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

			return issuedIf(d.processMSHRHit(trans, entryIdx, transIdx))
		}

		return issueBlocked
	}

	setID, wayID, found := spec.SetSelector().Lookup(
		&next.DirectoryState, spec.NumSets, int(blockSize),
		pid, cacheLineID)
	if found && next.DirectoryState.Sets[setID].Blocks[wayID].IsValid {
		return issuedIf(d.handleWriteHit(trans, setID, wayID, transIdx))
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
