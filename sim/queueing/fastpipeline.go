package queueing

import (
	"fmt"
	"slices"

	"github.com/sarchlab/akita/v5/sim/timing"
)

// fastPipelineEntry is one resident item. Progress counts the cycles the item
// has been in the pipeline, capped at numStages. Its stage is derived: an item
// with k items ahead in its lane is at stage min(Progress, numStages-1-k).
// Storing progress rather than the stage distinguishes an item blocked at a
// stage from one that just arrived there, so releasing a lane cannot move an
// item twice in one cycle.
type fastPipelineEntry[T any] struct {
	Lane     int `json:"lane"`
	Progress int `json:"progress"`
	Item     T   `json:"item"`
}

// laneAdmission summarizes the resident entries in one lane.
type laneAdmission struct {
	count  int
	pushed bool // an item in this lane is still at progress zero
}

// FastPipeline is a generic multi-lane, multi-stage pipeline that the consumer
// pulls from. It reads time from an injected clock and does no per-cycle work:
// items catch up lazily, at a cost proportional to the resident items however
// many cycles have passed. It never schedules events; its owner asks
// NextReadyTime when to come back and calls TickAt.
//
// Each lane is an independent FIFO holding at most numStages items. An item
// pushed in cycle c is ready in cycle c+numStages. A ready item stays in the
// final stage, holding its lane's occupancy, until the consumer pops it. Lanes
// are private: Push takes the lowest free lane, and Peek and Pop use the oldest
// pushed ready head.
//
// Drive it in this order in each observed cycle:
//
//  1. Apply completion work to every ready lane head with UpdateReady.
//  2. Pull with Peek and, once the output has accepted the item, Pop. Leave an
//     item in place to apply backpressure.
//  3. Admit with CanPush and Push.
//  4. Ask NextReadyTime and NextPushTime when to come back.
//
// A pop releases its lane in the same cycle: items behind it close the gap by
// one stage, so stage 0 of a full lane can accept in that cycle. Each lane
// delivers at most one item and accepts at most one item per cycle.
//
// The paragraphs above describe PipelineStallLaneIndependent, the default. A
// pipeline made with MakeFastPipelineWithStall can instead keep the order in
// which items were pushed. With PipelineStallLastStageBlocking, items move
// inside their lanes in the same way, but an item leaves only after every
// older item has left. With PipelineStallGlobal the pipeline is rigid: all
// items move together, a cycle that ends with a ready item still in place
// stalls the pipeline, and a stalled pipeline moves no item and accepts no new
// one until every ready item has left. The ready items may leave over several
// cycles. All three behave alike while the consumer takes every item in the
// cycle it becomes ready, and none does per-cycle work.
//
// FastPipeline is not synchronized. Embed it by value in component state and
// use it through a pointer; copies share storage. The clock is not serialized:
// a decoded pipeline must get one from BindClock before it is used.
type FastPipeline[T any] struct {
	width     int
	numStages int
	freq      timing.Freq
	// stall is how the pipeline reacts to ready items that stay in place.
	stall stallMode
	// clock is the read-only time source, bound at runtime.
	clock timing.TimeTeller
	// cycle is the last cycle all entries were synchronized to.
	cycle uint64
	// paused stops item progress at cycle until Resume.
	paused bool
	// entries holds resident items, oldest pushed first.
	entries []fastPipelineEntry[T]
	// storage backs the sliding entries window. Head pops free the prefix
	// for reuse when the window reaches the end of storage.
	storage []fastPipelineEntry[T]
	// lanes is derived from entries and rebuilt on restore.
	lanes []laneAdmission
	// laneScratch is per-call scratch sized to width. It is not simulation
	// state and is excluded from checkpoints.
	laneScratch []int
}

// MakeFastPipeline creates a pipeline with the given width (lanes) and number
// of stages. freq converts the clock's time to cycles and is ordinarily the
// owner's frequency; clock is ordinarily the owner. numStages must be positive,
// freq must be positive and at most 1 THz, and clock must be non-nil. A pipeline
// with no lanes never accepts.
func MakeFastPipeline[T any](
	width, numStages int, freq timing.Freq, clock timing.TimeTeller,
) FastPipeline[T] {
	return MakeFastPipelineWithStall[T](width, numStages, freq, clock, PipelineStallLaneIndependent)
}

// MakeFastPipelineWithStall creates a pipeline as MakeFastPipeline does, with
// the given behavior under backpressure. stall must be valid; an empty stall
// is PipelineStallLaneIndependent.
func MakeFastPipelineWithStall[T any](
	width, numStages int, freq timing.Freq, clock timing.TimeTeller, stall PipelineStall,
) FastPipeline[T] {
	mode, err := stall.mode()
	if err != nil {
		panic("fast pipeline: " + err.Error())
	}
	if numStages < 1 {
		panic("fast pipeline must have at least one stage")
	}
	if !hasPicosecondPeriod(freq) {
		panic(fmt.Sprintf("fast pipeline frequency %d must have a nonzero picosecond period", freq))
	}
	if clock == nil {
		panic("fast pipeline must have a clock")
	}

	return FastPipeline[T]{width: width, numStages: numStages, freq: freq, stall: mode, clock: clock}
}

// Stall returns the pipeline's behavior under backpressure.
func (p *FastPipeline[T]) Stall() PipelineStall {
	if p.stall == stallLaneIndependent {
		return PipelineStallLaneIndependent
	}

	return p.stall.name()
}

// hasPicosecondPeriod reports whether freq has a nonzero period in whole
// picoseconds, which converting between time and cycles requires.
func hasPicosecondPeriod(freq timing.Freq) bool {
	return freq != 0 && freq.Period() != 0
}

// BindClock sets the time source. Checkpoints do not save it, so the owner
// binds it again after loading.
func (p *FastPipeline[T]) BindClock(clock timing.TimeTeller) {
	if clock == nil {
		panic("fast pipeline must have a clock")
	}

	p.clock = clock
}

// Size returns the number of resident items.
func (p *FastPipeline[T]) Size() int {
	return len(p.entries)
}

// now reads the clock once and returns its time and cycle. It panics without a
// clock or if the clock is earlier than the last synchronized cycle.
func (p *FastPipeline[T]) now() (timing.VTimeInPicoSec, uint64) {
	if p.clock == nil {
		panic("fast pipeline has no clock; call BindClock after decoding")
	}

	at := p.clock.CurrentTime()
	cycle := p.freq.Cycle(at)
	if cycle < p.cycle {
		panic(fmt.Sprintf("fast pipeline cannot move from cycle %d back to %d", p.cycle, cycle))
	}

	return at, cycle
}

// currentCycle returns the clock's cycle.
func (p *FastPipeline[T]) currentCycle() uint64 {
	_, cycle := p.now()

	return cycle
}

// elapsed returns the cycles that count toward progress since the last
// synchronization. It reads the clock without changing the pipeline.
func (p *FastPipeline[T]) elapsed() uint64 {
	if p.paused {
		return 0
	}

	return p.currentCycle() - p.cycle
}

// progressAfter returns e's progress once elapsed more cycles have counted.
func (p *FastPipeline[T]) progressAfter(e *fastPipelineEntry[T], elapsed uint64) int {
	if remaining := p.numStages - e.Progress; elapsed >= uint64(remaining) {
		return p.numStages
	}

	return e.Progress + int(elapsed)
}

// sync brings every item forward to the current cycle.
func (p *FastPipeline[T]) sync() {
	p.advance(p.elapsed())
}

// advance moves the pipeline and every item forward by elapsed cycles.
func (p *FastPipeline[T]) advance(elapsed uint64) {
	if elapsed == 0 {
		return
	}

	p.cycle += elapsed
	moved := p.moved(elapsed)
	if moved == 0 {
		return
	}
	for i := range p.lanes {
		p.lanes[i].pushed = false
	}
	for i := range p.entries {
		e := &p.entries[i]
		e.Progress = p.progressAfter(e, moved)
	}
}

// moved returns how many of the next elapsed cycles move the items. Lanes
// that work on their own count every cycle. A rigid pipeline moves until its
// oldest item is ready and then stalls: nothing can take that item during
// cycles that the pipeline only catches up on. The oldest item is the first
// to be ready, because all items of a rigid pipeline move together.
func (p *FastPipeline[T]) moved(elapsed uint64) uint64 {
	if p.stall != stallGlobal || len(p.entries) == 0 {
		return elapsed
	}

	return min(elapsed, uint64(p.numStages-p.entries[0].Progress))
}

// Pause stops item progress at the end of the previous cycle, so the current
// cycle does not count. It has no effect on a paused pipeline.
func (p *FastPipeline[T]) Pause() {
	if p.paused {
		return
	}

	if now := p.currentCycle(); now > p.cycle {
		p.advance(now - 1 - p.cycle)
	}
	p.paused = true
}

// Resume discards the paused cycles, so the current cycle is the first that
// counts again. It has no effect on a pipeline that is not paused.
func (p *FastPipeline[T]) Resume() {
	if !p.paused {
		return
	}

	if now := p.currentCycle(); now > p.cycle {
		p.cycle = now - 1
	}
	p.paused = false
}

// CanPush returns true if some lane has stage 0 free in the current cycle. A
// stalled rigid pipeline has none.
func (p *FastPipeline[T]) CanPush() bool {
	lane, _ := p.admission()

	return lane >= 0
}

// Push inserts an item at stage 0 of the lowest free lane. It panics when no
// lane can accept; callers must check CanPush first.
func (p *FastPipeline[T]) Push(item T) {
	p.sync()

	lane, _ := p.admission()
	if lane < 0 {
		panic("fast pipeline has no free input lane")
	}

	if len(p.entries) == cap(p.entries) {
		p.makeRoom()
	}
	p.entries = append(p.entries, fastPipelineEntry[T]{Lane: lane, Item: item})
	if p.lanes == nil {
		p.lanes = make([]laneAdmission, p.width)
	}
	p.lanes[lane].count++
	p.lanes[lane].pushed = true
}

// makeRoom reclaims space left by head pops. Grow if compacting alone
// would leave less than half the array free, so a steady stream only
// copies the resident items once per window of pushes.
func (p *FastPipeline[T]) makeRoom() {
	n := len(p.entries)
	if len(p.storage) < 2*(n+1) {
		p.storage = make([]fastPipelineEntry[T], 2*(n+1))
	}
	copy(p.storage, p.entries)
	clear(p.storage[n:])
	p.entries = p.storage[:n]
}

// admission returns the lowest lane with stage 0 free now, or -1, and whether
// a lane that is busy only with this cycle's push frees up next cycle.
func (p *FastPipeline[T]) admission() (lane int, nextCycle bool) {
	if p.width <= 0 {
		return -1, false
	}
	if len(p.entries) == 0 {
		return 0, false
	}

	return p.admissionAfter(p.elapsed())
}

// admissionAfter is admission for a pipeline with lanes, once elapsed more
// cycles have counted.
func (p *FastPipeline[T]) admissionAfter(elapsed uint64) (lane int, nextCycle bool) {
	if len(p.entries) == 0 {
		return 0, false
	}

	// A rigid pipeline cannot admit while stalled or at the next edge
	// if its oldest item becomes ready there.
	if p.stall == stallGlobal {
		oldest := p.progressAfter(&p.entries[0], elapsed)
		if oldest == p.numStages {
			return -1, false
		}
		nextCycle = oldest+1 < p.numStages
	}

	for i, lane := range p.lanes {
		if lane.count == p.numStages {
			continue
		}
		if elapsed != 0 || !lane.pushed {
			return i, false
		}
		if p.stall != stallGlobal {
			nextCycle = true
		}
	}

	return -1, nextCycle
}

// oldestReady returns the entry index of the item that leaves next, once
// elapsed more cycles have counted: the oldest pushed ready lane head, or,
// when items leave in the order they were pushed, the oldest item if it is
// ready. Only the head of a lane can be ready. With independent lanes a
// blocked lane does not hold back others.
func (p *FastPipeline[T]) oldestReady(elapsed uint64, ordered func(T, T) bool) (int, bool) {
	if len(p.entries) == 0 {
		return 0, false
	}
	ready := p.progressAfter(&p.entries[0], elapsed) == p.numStages
	if ready || p.width == 1 || p.stall != stallLaneIndependent {
		return 0, ready
	}

	seen := p.scratch()
	for i := range p.entries {
		e := &p.entries[i]
		if seen[e.Lane] != 0 {
			continue
		}
		seen[e.Lane] = 1
		if p.progressAfter(e, elapsed) == p.numStages && !p.waitsForOlder(i, ordered) {
			return i, true
		}
	}

	return 0, false
}

// waitsForOlder is only relevant when an independent lane would bypass an
// older resident item. The normal oldest-first path skips the scan.
func (p *FastPipeline[T]) waitsForOlder(i int, ordered func(T, T) bool) bool {
	if ordered != nil {
		for _, older := range p.entries[:i] {
			if ordered(older.Item, p.entries[i].Item) {
				return true
			}
		}
	}
	return false
}

// Peek returns the item that leaves next without removing it: the oldest
// pushed ready lane head, or, when items leave in the order they were pushed,
// the oldest item once it is ready. A Pop in the same cycle removes the same
// item.
func (p *FastPipeline[T]) Peek() (T, bool) {
	if len(p.entries) != 0 {
		if i, ok := p.oldestReady(p.elapsed(), nil); ok {
			return p.entries[i].Item, true
		}
	}

	var zero T
	return zero, false
}

// UpdateReady replaces every ready lane head, oldest pushed first, with the
// result of update, including a head that has to wait for an older item to
// leave. Use it to keep completed work attached while backpressured.
// update runs again on a head that stays in place, so it must be idempotent,
// and it must not call back into the pipeline.
func (p *FastPipeline[T]) UpdateReady(update func(T) T) {
	if len(p.entries) == 0 {
		return
	}
	p.sync()

	seen := p.scratch()
	for i := range p.entries {
		e := &p.entries[i]
		if seen[e.Lane] != 0 {
			continue
		}
		seen[e.Lane] = 1
		if e.Progress == p.numStages {
			e.Item = update(e.Item)
		}
	}
}

// Pop removes and returns the item that Peek reports. Call it only after the
// output has accepted the item. The next item in its lane cannot become ready
// before the next cycle.
func (p *FastPipeline[T]) Pop() (T, bool) {
	if len(p.entries) == 0 {
		var zero T
		return zero, false
	}
	p.sync()

	return p.popReady(nil)
}

// popReady removes the item that leaves next from a synchronized pipeline.
func (p *FastPipeline[T]) popReady(ordered func(T, T) bool) (T, bool) {
	i, ok := p.oldestReady(0, ordered)
	if !ok {
		var zero T
		return zero, false
	}

	item, lane := p.entries[i].Item, p.entries[i].Lane
	p.lanes[lane].count--
	if i == 0 {
		p.entries[0] = fastPipelineEntry[T]{}
		p.entries = p.entries[1:]
	} else {
		p.entries = slices.Delete(p.entries, i, i+1)
	}
	for j := i; j < len(p.entries); j++ {
		if e := &p.entries[j]; e.Lane == lane {
			e.Progress = min(e.Progress, p.numStages-1)
			break
		}
	}

	return item, true
}

// DrainReady moves the items that can leave into sink, in the order Pop
// returns them, while it has room and reports whether any moved. An item that
// does not fit stays ready in its lane. Each lane delivers at most one item
// per cycle.
func (p *FastPipeline[T]) DrainReady(sink Sink[T]) bool {
	return p.DrainReadyOrdered(sink, nil)
}

// DrainReadyOrdered is like DrainReady, but leaves a younger lane head in
// the pipeline while ordered(older, younger) holds for any older resident.
// Independent ready heads can still drain. A nil predicate imposes no extra
// order. The predicate must not modify the pipeline.
func (p *FastPipeline[T]) DrainReadyOrdered(sink Sink[T], ordered func(T, T) bool) bool {
	if len(p.entries) == 0 {
		return false
	}
	p.sync()

	moved := false
	for sink.CanPush() {
		item, ok := p.popReady(ordered)
		if !ok {
			break
		}

		sink.Push(item)
		moved = true
	}

	return moved
}

// NextReadyTime returns the time of the earliest future cycle at which a lane
// head becomes ready, assuming no further pops. Heads that are already ready
// are excluded, so a head waiting on backpressure does not hide another lane's
// later head. It returns false when no lane head is still on its way, and while
// paused, because no deadline can pass until Resume.
//
// When items leave in the order they were pushed, only the oldest item counts:
// it returns the cycle at which that item becomes ready, and false once it is
// ready, because nothing else can leave before a pop.
func (p *FastPipeline[T]) NextReadyTime() (timing.VTimeInPicoSec, bool) {
	if p.paused || len(p.entries) == 0 {
		return 0, false
	}

	elapsed := p.elapsed()
	if p.width == 1 || p.stall != stallLaneIndependent {
		// Items leave in push order, so only the oldest one is worth coming
		// back for. Once it is ready, nothing else can leave before a pop.
		wait := p.numStages - p.progressAfter(&p.entries[0], p.moved(elapsed))
		if wait == 0 {
			return 0, false
		}

		return p.cycleTime(p.cycle + elapsed + uint64(wait)), true
	}

	seen := p.scratch()
	best := 0
	found := false
	for i := range p.entries {
		e := &p.entries[i]
		if seen[e.Lane] != 0 {
			continue
		}
		seen[e.Lane] = 1
		if wait := p.numStages - p.progressAfter(e, elapsed); wait > 0 && (!found || wait < best) {
			best, found = wait, true
		}
	}
	if !found {
		return 0, false
	}

	return p.cycleTime(p.cycle + elapsed + uint64(best)), true
}

// NextPushTime returns the earliest time at which CanPush becomes true without
// any further pop: the clock's current time if a lane is free now, or the next
// clock edge if a lane frees up there. It returns false when every lane is
// full, because only a pop can then release space; wait for NextReadyTime and
// pop instead. A rigid pipeline also returns false while it is stalled, and
// when its oldest item is ready at the next edge. It also returns false while
// paused.
func (p *FastPipeline[T]) NextPushTime() (timing.VTimeInPicoSec, bool) {
	if p.paused || p.width <= 0 {
		return 0, false
	}

	at, cycle := p.now()
	lane, nextCycle := p.admissionAfter(cycle - p.cycle)
	switch {
	case lane >= 0:
		return at, true
	case nextCycle:
		return p.cycleTime(cycle + 1), true
	default:
		return 0, false
	}
}

// cycleTime returns the time of the clock edge of cycle.
func (p *FastPipeline[T]) cycleTime(cycle uint64) timing.VTimeInPicoSec {
	return timing.VTimeInPicoSec(cycle) * p.freq.Period()
}

// Stages returns a copy of the resident items, oldest pushed first, each with
// its current lane and stage. It is intended for inspection and testing and
// does not change the pipeline. A decoded pipeline without a clock reports its
// saved positions.
func (p *FastPipeline[T]) Stages() []PipelineStage[T] {
	out := make([]PipelineStage[T], len(p.entries))
	if len(p.entries) == 0 {
		return out
	}

	var moved uint64
	if p.clock != nil {
		moved = p.moved(p.elapsed())
	}

	if p.stall == stallGlobal {
		p.rigidStages(out, moved)

		return out
	}

	ahead := p.scratch()
	for i := range p.entries {
		e := &p.entries[i]
		out[i] = PipelineStage[T]{
			Lane:  e.Lane,
			Stage: min(p.progressAfter(e, moved), p.numStages-1-ahead[e.Lane]),
			Item:  e.Item,
		}
		ahead[e.Lane]++
	}

	return out
}

// rigidStages fills out with the positions of a rigid pipeline once moved more
// cycles have counted. A ready item holds the last stage. While one is still
// there the pipeline is stalled, and every other item stands one stage short
// of its progress: the step that its progress already counts happens when the
// last ready item leaves.
func (p *FastPipeline[T]) rigidStages(out []PipelineStage[T], moved uint64) {
	stalled := p.entries[0].Progress+int(moved) == p.numStages

	for i := range p.entries {
		e := &p.entries[i]
		stage := e.Progress + int(moved)
		if stage == p.numStages || stalled {
			stage--
		}
		out[i] = PipelineStage[T]{Lane: e.Lane, Stage: stage, Item: e.Item}
	}
}

// Clear removes all items. The pipeline keeps its clock position and any pause.
func (p *FastPipeline[T]) Clear() {
	p.entries = nil
	p.storage = nil
	p.lanes = nil
}

// scratch returns zeroed per-lane scratch.
func (p *FastPipeline[T]) scratch() []int {
	if len(p.laneScratch) != p.width {
		p.laneScratch = make([]int, p.width)
	} else {
		clear(p.laneScratch)
	}

	return p.laneScratch
}
