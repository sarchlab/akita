package cache

import (
	"github.com/sarchlab/akita/v5/mem/vm"
	"github.com/sarchlab/akita/v5/sim/queueing"
)

// ScanVerdict is an arbiter's decision about one queue entry.
type ScanVerdict int

const (
	// ScanStop leaves the entry in the queue and ends the scan.
	ScanStop ScanVerdict = iota
	// ScanSkip leaves the entry in the queue and visits the next younger one.
	ScanSkip
	// ScanTake removes the entry from the queue. The scan continues with the
	// entry that moves into its position.
	ScanTake
)

// ScanWindow arbitrates a queue whose first window entries are visible. It
// visits entries oldest first, removes each one that visit takes, and returns
// how many it removed. A skipped entry keeps its position, so the entries
// behind it can only proceed while they are still among the first window
// entries. A window below one is one: only the head is visible, which is FIFO.
//
// visit receives the entry's current position (zero is the head) and its
// value. ScanWindow owns the removal: visit must not push to or pop from buf.
func ScanWindow(
	buf *queueing.Buffer[int],
	window int,
	visit func(pos, item int) ScanVerdict,
) int {
	window = max(window, 1)
	taken := 0

	for pos := 0; pos < window; {
		item, ok := buf.PeekAt(pos)
		if !ok {
			break
		}

		switch visit(pos, item) {
		case ScanTake:
			buf.PopAt(pos)
			taken++
		case ScanSkip:
			pos++
		default:
			return taken
		}
	}

	return taken
}

// QueueCapacity returns the configured capacity of an arbitrated queue, or
// the width-derived capacity when none is configured.
func QueueCapacity(configured, derived int) int {
	if configured > 0 {
		return configured
	}

	return derived
}

// LineHazard reports whether an access to the cache line at addr must wait
// for an earlier access to the same line: a read of a resident line whose
// block is locked, or a write to a resident line whose block is locked or
// still has readers. An access that joins an outstanding miss, or that
// misses, has no such hazard. addr must be cache-line aligned. LineHazard
// does not change ds or ms.
func LineHazard(
	ds *DirectoryState,
	ms *MSHRState,
	numSets, blockSize int,
	pid vm.PID,
	addr uint64,
	isWrite bool,
) bool {
	return (SetIndexing{}).LineHazard(ds, ms, numSets, blockSize, pid, addr, isWrite)
}

// LineHazard checks the configured set for a conflicting access.
func (index SetIndexing) LineHazard(
	ds *DirectoryState,
	ms *MSHRState,
	numSets, blockSize int,
	pid vm.PID,
	addr uint64,
	isWrite bool,
) bool {
	return index.WithXORMasks(nil).LineHazard(ds, ms, numSets, blockSize, pid, addr, isWrite)
}

// LineHazard checks the configured set for a conflicting access.
func (s SetSelector) LineHazard(
	ds *DirectoryState,
	ms *MSHRState,
	numSets, blockSize int,
	pid vm.PID,
	addr uint64,
	isWrite bool,
) bool {
	if _, found := MSHRQuery(ms, pid, addr); found {
		return false
	}

	setID, wayID, found := s.Lookup(ds, numSets, blockSize, pid, addr)
	if !found {
		return false
	}

	block := &ds.Sets[setID].Blocks[wayID]

	return block.IsLocked || isWrite && block.ReadCount > 0
}

// BlockedLines lists the cache lines whose accesses an issue scan has
// skipped. A younger access to a listed line must stay behind the skipped
// one, so that the accesses to a line that are in the scanned queue leave it
// in the order they entered it.
type BlockedLines []blockedLine

type blockedLine struct {
	pid  vm.PID
	addr uint64
}

// Add lists the cache line at the cache-line-aligned addr.
func (b *BlockedLines) Add(pid vm.PID, addr uint64) {
	*b = append(*b, blockedLine{pid: pid, addr: addr})
}

// Has reports whether the cache line at the cache-line-aligned addr is listed.
func (b BlockedLines) Has(pid vm.PID, addr uint64) bool {
	for _, line := range b {
		if line.pid == pid && line.addr == addr {
			return true
		}
	}

	return false
}
