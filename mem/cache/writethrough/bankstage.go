package writethrough

import (
	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/sim/tasks"
)

type bankStage struct {
	cache          *pipelineMW
	bankID         int
	numReqPerCycle int
}

func (s *bankStage) Reset() {
	next := &s.cache.comp.State
	next.BankPostBufs[s.bankID].Clear()
	next.BankPipelines[s.bankID].Clear()
}

func (s *bankStage) Tick() bool {
	madeProgress := false

	// Each phase fails only on an empty input or a full output, which a repeat
	// in this tick would find unchanged.
	for i := 0; i < s.numReqPerCycle; i++ {
		if !s.finalizeTrans() {
			break
		}
		madeProgress = true
	}

	madeProgress = s.tickPipeline() || madeProgress

	budget := s.extractBudget()
	for i := 0; i < budget; i++ {
		if !s.extractFromBuf() {
			break
		}
		madeProgress = true
	}

	return madeProgress
}

// extractBudget returns how many transactions may enter the bank in a cycle.
// The bank pipeline takes BankWidth transactions per cycle. A zero-latency
// bank has no pipeline to enforce that, so the width bounds its admission
// here, whatever the capacity of the post-pipeline buffer.
func (s *bankStage) extractBudget() int {
	spec := s.cache.comp.Spec
	if spec.BankLatency == 0 {
		return min(s.numReqPerCycle, spec.BankWidth)
	}

	return s.numReqPerCycle
}

func (s *bankStage) tickPipeline() bool {
	next := &s.cache.comp.State
	bankPipeline := &next.BankPipelines[s.bankID]
	bankPostBuf := &next.BankPostBufs[s.bankID]

	return bankPipeline.DrainReady(bankPostBuf)
}

// extractFromBuf moves one transaction from the bank buffer into the bank
// pipeline, and reports whether it did.
func (s *bankStage) extractFromBuf() bool {
	next := &s.cache.comp.State
	extracted := false

	window := s.cache.comp.Spec.BankAdmitWindow

	cache.ScanWindow(&next.BankBufs[s.bankID], window, func(_, transIdx int) cache.ScanVerdict {
		if extracted || !s.pipelineHasRoom() {
			return cache.ScanStop
		}

		s.enterPipeline(transIdx)
		extracted = true

		return cache.ScanTake
	})

	return extracted
}

// pipelineHasRoom reports whether the bank pipeline, or the post-pipeline
// buffer that a zero-latency bank enters directly, can take a transaction.
func (s *bankStage) pipelineHasRoom() bool {
	next := &s.cache.comp.State
	if s.cache.comp.Spec.BankLatency == 0 {
		return next.BankPostBufs[s.bankID].CanPush()
	}

	return next.BankPipelines[s.bankID].CanPush()
}

func (s *bankStage) enterPipeline(transIdx int) {
	next := &s.cache.comp.State
	trans := &next.Transactions[transIdx]

	// Open the bank subtask: the transaction is entering the bank (data-array)
	// pipeline, so its bank read/write gets its own child bar under the req_in,
	// mirroring the directory pipeline subtask. The bank latency then shows as
	// real work rather than an unexplained gap before completion.
	trans.BankTaskID = s.cache.comp.TaskTracker().StartTask(s.cache.comp, tasks.StartInfo{
		ParentID: trans.RecvTaskID,
		Kind:     tasks.KindPipeline,
		What:     s.cache.comp.Name() + ".bank",
	})

	if s.cache.comp.Spec.BankLatency == 0 {
		next.BankPostBufs[s.bankID].Push(transIdx)
	} else {
		next.BankPipelines[s.bankID].Push(transIdx)
	}
}

// finalizeTrans completes the bank access of one transaction that has left
// the bank pipeline, and reports whether it did. A bank access never waits
// for another resource once it has left the pipeline.
func (s *bankStage) finalizeTrans() bool {
	next := &s.cache.comp.State
	finalized := false

	window := s.cache.comp.Spec.BankIssueWindow

	cache.ScanWindow(&next.BankPostBufs[s.bankID], window, func(_, transIdx int) cache.ScanVerdict {
		if finalized {
			return cache.ScanStop
		}

		s.finalize(&next.Transactions[transIdx], transIdx)
		finalized = true

		return cache.ScanTake
	})

	return finalized
}

func (s *bankStage) finalize(trans *transactionState, transIdx int) {
	switch trans.BankAction {
	case bankActionReadHit:
		s.finalizeReadHitTrans(trans)
	case bankActionWrite:
		s.finalizeWriteTrans(trans)
	case bankActionWriteFetched:
		s.finalizeWriteFetchedTrans(trans, transIdx)
	default:
		panic("cannot handle trans bank action")
	}
}

func (s *bankStage) finalizeReadHitTrans(trans *transactionState) {
	next := &s.cache.comp.State
	nextBlock := &next.DirectoryState.Sets[trans.BlockSetID].Blocks[trans.BlockWayID]
	blockSize := uint64(1 << s.cache.comp.Spec.Log2BlockSize)

	data := s.cache.storage.Read(
		nextBlock.CacheAddress, blockSize)

	nextBlock.ReadCount--

	offset := trans.ReadAddress - nextBlock.Tag
	trans.Data = data[offset : offset+trans.ReadAccessByteSize]
	trans.Done = true

	s.finishBank(trans)
}

func (s *bankStage) finalizeWriteTrans(trans *transactionState) {
	next := &s.cache.comp.State
	nextBlock := &next.DirectoryState.Sets[trans.BlockSetID].Blocks[trans.BlockWayID]
	blockSize := 1 << s.cache.comp.Spec.Log2BlockSize

	data := s.cache.storage.Read(nextBlock.CacheAddress, uint64(blockSize))

	offset := trans.WriteAddress - nextBlock.Tag

	for i := 0; i < len(trans.WriteData); i++ {
		if trans.WriteDirtyMask[i] {
			data[offset+uint64(i)] = trans.WriteData[i]
		}
	}

	s.cache.storage.Write(nextBlock.CacheAddress, data)

	nextBlock.DirtyMask = trans.WriteDirtyMask
	nextBlock.IsLocked = false

	trans.BankDone = true
	s.finishBank(trans)

	if !trans.Done && writeTransIsReady(trans) {
		trans.Done = true
	}
}

func (s *bankStage) finalizeWriteFetchedTrans(
	trans *transactionState, transIdx int,
) {
	next := &s.cache.comp.State
	nextBlock := &next.DirectoryState.Sets[trans.BlockSetID].Blocks[trans.BlockWayID]

	s.cache.storage.Write(nextBlock.CacheAddress, trans.Data)

	nextBlock.DirtyMask = trans.WriteFetchedDirtyMask
	if trans.HasRead && trans.ReadNonTemporal && s.cache.comp.Spec.DiscardNonTemporalFills {
		// The fill still occupies the bank and returns its requested bytes.
		// A hit never reaches this path.
		nextBlock.IsValid = false
	}
	nextBlock.IsLocked = false

	s.finishBank(trans)

	// The merged line is now in storage. Any MSHR-coalesced write whose
	// data was folded into this fill can be considered "fill-done"; if
	// its bottom WriteDoneRsp has also arrived, finalize it here.
	s.completeMSHRFillWaiters(transIdx)

	if trans.HasRead {
		// Read fetcher — restore the correct read slice (Data was the
		// full block for writing to storage) and finalize.
		offset := trans.ReadAddress - nextBlock.Tag
		trans.Data = trans.Data[offset : offset+trans.ReadAccessByteSize]
		trans.Done = true

		return
	}

	// Write fetcher (partial-line write miss): wait for its own
	// bottom WriteDoneRsp before reporting completion upstream.
	trans.BankDone = true
	if !trans.Done && writeTransIsReady(trans) {
		trans.Done = true
	}
}

func (s *bankStage) completeMSHRFillWaiters(fetcherIdx int) {
	next := &s.cache.comp.State

	for i := range next.Transactions {
		waiter := &next.Transactions[i]
		if waiter.Removed || waiter.Done {
			continue
		}
		if !waiter.WaitForMSHRFill || waiter.MSHRFillDone {
			continue
		}
		if waiter.MSHRFillFetcherIdx != fetcherIdx {
			continue
		}

		waiter.MSHRFillDone = true

		// The waiter coalesced onto the fetcher and never visits the bank
		// itself; its merged data reached storage via the fetcher's bank
		// write. That is a dependency it was blocked on — not its own work —
		// so it gets a dependency milestone, not the bank subtask.
		s.cache.comp.TaskTracker().AddMilestone(tasks.Milestone{
			TaskID: waiter.RecvTaskID,
			Kind:   tasks.MilestoneKindDependency,
			What:   s.cache.comp.Name() + ".fill",
		})

		if writeTransIsReady(waiter) {
			waiter.Done = true
		}
	}
}

// finishBank closes the transaction's bank subtask and records the bank access
// as work on the request's req_in task. The subtask is the child bar for the
// bank (data-array) pipeline traversal; the milestone marks, on the request's
// own task, that the bank read/write — the cache's last processing phase before
// it responds — is done. Keeping both mirrors the directory pipeline, which
// also pairs a subtask with a work milestone, so every "work" interval on the
// req_in has a corresponding child bar.
func (s *bankStage) finishBank(trans *transactionState) {
	s.cache.comp.TaskTracker().AddMilestone(tasks.Milestone{
		TaskID: trans.RecvTaskID,
		Kind:   tasks.MilestoneKindWork,
		What:   s.cache.comp.Name() + ".bank",
	})
	s.cache.comp.TaskTracker().EndTask(trans.BankTaskID)
}
