package writethrough

import (
	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/sim/tasks"
)

// writeTransIsReady reports whether a write transaction has met every
// completion dependency it has (bank pipeline work, fetch-and-write fill,
// lower-memory ack, MSHR fill) and can be returned to the requester.
//
// The result depends only on per-transaction flags so it works uniformly
// across write-through, write-around, and write-evict — including the
// MSHR-coalesced case where the write never visits the bank stage but
// still depends on the fetcher's merged-line write reaching storage.
func writeTransIsReady(trans *transactionState) bool {
	if trans.HasWriteToBottom && !trans.BottomWriteDone {
		return false
	}

	needsBank := trans.FetchAndWrite ||
		trans.BankAction == bankActionWrite ||
		trans.BankAction == bankActionWriteFetched
	if needsBank && !trans.BankDone {
		return false
	}

	if trans.WaitForMSHRFill && !trans.MSHRFillDone {
		return false
	}

	return true
}

// handleWriteHit dispatches to the correct write-hit handler based on
// the write policy of the request's source.
func (d *directory) handleWriteHit(
	trans *transactionState,
	setID, wayID int,
	postCoalesceIdx int,
) bool {
	policy := d.cache.comp.Spec.writePolicyOf(trans.WriteMeta.Src)
	switch policy {
	case WritePolicyWriteAround:
		return d.writearoundWriteHit(trans, setID, wayID, postCoalesceIdx)
	case WritePolicyWriteEvict:
		return d.writeevictWriteHit(trans, setID, wayID, postCoalesceIdx)
	case WritePolicyWriteThrough:
		return d.writethroughWriteHit(trans, setID, wayID, postCoalesceIdx)
	default:
		panic("unknown write policy type: " + policy)
	}
}

// handleWriteMiss dispatches to the correct write-miss handler based on
// the write policy of the request's source.
func (d *directory) handleWriteMiss(
	trans *transactionState,
	postCoalesceIdx int,
) issueOutcome {
	policy := d.cache.comp.Spec.writePolicyOf(trans.WriteMeta.Src)
	switch policy {
	case WritePolicyWriteAround:
		return issuedIf(d.writearoundWriteMiss(trans, postCoalesceIdx))
	case WritePolicyWriteEvict:
		return issuedIf(d.writeevictWriteMiss(trans, postCoalesceIdx))
	case WritePolicyWriteThrough:
		return d.writethroughWriteMiss(trans, postCoalesceIdx)
	default:
		panic("unknown write policy type: " + policy)
	}
}

// --- write-around policy ---

func (d *directory) writearoundWriteHit(
	trans *transactionState,
	setID, wayID int,
	postCoalesceIdx int,
) bool {
	next := &d.cache.comp.State
	block := &next.DirectoryState.Sets[setID].Blocks[wayID]
	if block.IsLocked || block.ReadCount > 0 {
		return false
	}

	bankBuf := d.getBankBuf(setID, wayID)
	if !bankBuf.CanPush() {
		return false
	}

	if !trans.HasWriteToBottom {
		ok := d.writeBottom(trans)
		if !ok {
			return false
		}
	}

	addr := trans.WriteAddress
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize

	nextBlock := &next.DirectoryState.Sets[setID].Blocks[wayID]
	nextBlock.IsLocked = true
	nextBlock.IsValid = true
	nextBlock.Tag = cacheLineID
	cache.DirectoryVisit(&next.DirectoryState, setID, wayID)

	trans.BankAction = bankActionWrite
	trans.BlockSetID = setID
	trans.BlockWayID = wayID
	trans.HasBlock = true

	bankBuf.Push(postCoalesceIdx)

	d.cache.comp.TaskTracker().AddTag(tasks.Tag{
		TaskID: trans.RecvTaskID,
		What:   "write-hit",
	})

	return true
}

func (d *directory) writearoundWriteMiss(
	trans *transactionState,
	postCoalesceIdx int,
) bool {
	if ok := d.writeBottom(trans); ok {
		d.cache.comp.TaskTracker().AddTag(tasks.Tag{
			TaskID: trans.RecvTaskID,
			What:   "write-miss",
		})

		return true
	}

	return false
}

// --- write-evict policy ---

func (d *directory) writeevictWriteHit(
	trans *transactionState,
	setID, wayID int,
	postCoalesceIdx int,
) bool {
	next := &d.cache.comp.State
	block := &next.DirectoryState.Sets[setID].Blocks[wayID]
	if block.IsLocked || block.ReadCount > 0 {
		return false
	}

	bankBuf := d.getBankBuf(setID, wayID)
	if !bankBuf.CanPush() {
		return false
	}

	if !trans.HasWriteToBottom {
		ok := d.writeBottom(trans)
		if !ok {
			return false
		}
	}

	nextBlock := &next.DirectoryState.Sets[setID].Blocks[wayID]
	nextBlock.IsValid = false

	d.cache.comp.TaskTracker().AddTag(tasks.Tag{
		TaskID: trans.RecvTaskID,
		What:   "write-hit",
	})

	return true
}

func (d *directory) writeevictWriteMiss(
	trans *transactionState,
	postCoalesceIdx int,
) bool {
	if ok := d.writeBottom(trans); ok {
		d.cache.comp.TaskTracker().AddTag(tasks.Tag{
			TaskID: trans.RecvTaskID,
			What:   "write-miss",
		})

		return true
	}

	return false
}

// --- write-through policy ---

func (d *directory) writethroughWriteHit(
	trans *transactionState,
	setID, wayID int,
	postCoalesceIdx int,
) bool {
	if !d.writethroughInstallLine(trans, setID, wayID, postCoalesceIdx) {
		return false
	}

	d.cache.comp.TaskTracker().AddTag(tasks.Tag{
		TaskID: trans.RecvTaskID,
		What:   "write-hit",
	})

	return true
}

// writethroughInstallLine installs the write's line into (setID, wayID) and
// dispatches the bank write. It emits no hit/miss tag: the caller owns that, because the same install backs
// both a genuine write hit and the full-line write-miss fast path (which
// allocates a victim way and writes it as if hit). Returns false without
// mutating state when the block is busy, the bank buffer is full, or the
// write-through to lower memory cannot be issued.
func (d *directory) writethroughInstallLine(
	trans *transactionState,
	setID, wayID int,
	postCoalesceIdx int,
) bool {
	next := &d.cache.comp.State
	block := &next.DirectoryState.Sets[setID].Blocks[wayID]
	if block.IsLocked || block.ReadCount > 0 {
		return false
	}

	bankBuf := d.getBankBuf(setID, wayID)
	if !bankBuf.CanPush() {
		return false
	}

	if !trans.HasWriteToBottom {
		ok := d.writeBottom(trans)
		if !ok {
			return false
		}
	}

	addr := trans.WriteAddress
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize

	nextBlock := &next.DirectoryState.Sets[setID].Blocks[wayID]
	nextBlock.IsLocked = true
	nextBlock.IsValid = true
	nextBlock.Tag = cacheLineID
	cache.DirectoryVisit(&next.DirectoryState, setID, wayID)

	trans.BankAction = bankActionWrite
	trans.BlockSetID = setID
	trans.BlockWayID = wayID
	trans.HasBlock = true

	bankBuf.Push(postCoalesceIdx)

	return true
}

func (d *directory) writethroughWriteMiss(
	trans *transactionState,
	postCoalesceIdx int,
) issueOutcome {
	if d.writethroughIsPartialWrite(trans) {
		return d.writethroughPartialWriteMiss(trans, postCoalesceIdx)
	}

	ok := d.writethroughFullLineWriteMiss(trans, postCoalesceIdx)
	if ok {
		d.cache.comp.TaskTracker().AddTag(tasks.Tag{
			TaskID: trans.RecvTaskID,
			What:   "write-miss",
		})
	}

	return issuedIf(ok)
}

func (d *directory) writethroughIsPartialWrite(
	trans *transactionState,
) bool {
	spec := d.cache.comp.Spec
	if len(trans.WriteData) < (1 << spec.Log2BlockSize) {
		return true
	}

	if trans.WriteDirtyMask != nil {
		for _, byteDirty := range trans.WriteDirtyMask {
			if !byteDirty {
				return true
			}
		}
	}

	return false
}

// writethroughPartialWriteMiss writes a partial line through to lower memory
// and fetches the line to merge the write into. The two requests need a slot
// of the Bottom port each. When only the write-through finds one, the
// transaction has started but stays in the directory stage for its fetch.
func (d *directory) writethroughPartialWriteMiss(
	trans *transactionState,
	postCoalesceIdx int,
) issueOutcome {
	addr := trans.WriteAddress
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize
	trans.FetchAndWrite = true

	next := &d.cache.comp.State

	if cache.MSHRIsFull(&next.MSHRState, spec.NumMSHREntries) {
		return issueBlocked
	}

	victimSetID, victimWayID := spec.SetIndexing.FindVictim(
		&next.DirectoryState, spec.NumSets, int(blockSize), cacheLineID)
	victim := &next.DirectoryState.Sets[victimSetID].Blocks[victimWayID]
	if victim.ReadCount > 0 || victim.IsLocked {
		return issueBlocked
	}

	onFetchFailure := issueBlocked

	if !trans.HasWriteToBottom {
		ok := d.writeBottom(trans)
		if !ok {
			return issueBlocked
		}

		onFetchFailure = issueStarted
	}

	ok := d.fetchFromBottom(trans, victimSetID, victimWayID, postCoalesceIdx)
	if !ok {
		return onFetchFailure
	}

	d.cache.comp.TaskTracker().AddTag(tasks.Tag{
		TaskID: trans.RecvTaskID,
		What:   "write-miss",
	})

	return issueDone
}

func (d *directory) writethroughFullLineWriteMiss(
	trans *transactionState,
	postCoalesceIdx int,
) bool {
	addr := trans.WriteAddress
	spec := d.cache.comp.Spec
	blockSize := uint64(1 << spec.Log2BlockSize)
	cacheLineID := addr / blockSize * blockSize
	next := &d.cache.comp.State

	victimSetID, victimWayID := spec.SetIndexing.FindVictim(
		&next.DirectoryState, spec.NumSets, int(blockSize), cacheLineID)

	// Install the line via the shared core, not writethroughWriteHit: this is a
	// miss, so writethroughWriteMiss owns the write-miss tag. Calling the hit
	// handler here would also stamp a contradictory write-hit tag on the same
	// transaction.
	return d.writethroughInstallLine(
		trans, victimSetID, victimWayID, postCoalesceIdx)
}
