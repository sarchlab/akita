package queueing

import (
	"encoding/json"
	"math/rand"
	"slices"
	"testing"

	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

var orderedStalls = []PipelineStall{PipelineStallLastStageBlocking, PipelineStallGlobal}

func newStallPipeline(width, stages int, stall PipelineStall) (*FastPipeline[int], *pipelineClock) {
	clock := &pipelineClock{}
	p := MakeFastPipelineWithStall[int](width, stages, testPipelineFreq, clock, stall)

	return &p, clock
}

func popAll(p *FastPipeline[int]) []int {
	out := []int{}
	for {
		item, ok := p.Pop()
		if !ok {
			return out
		}
		out = append(out, item)
	}
}

func TestPipelineStallNames(t *testing.T) {
	for _, stall := range []PipelineStall{
		"", PipelineStallLaneIndependent, PipelineStallLastStageBlocking, PipelineStallGlobal,
	} {
		require.NoError(t, stall.Validate(), string(stall))
	}
	require.Error(t, PipelineStall("rigid").Validate())
	require.Panics(t, func() { newStallPipeline(1, 1, "rigid") })

	plain, _ := newTestPipeline(1, 1)
	require.Equal(t, PipelineStallLaneIndependent, plain.Stall())
	empty, _ := newStallPipeline(1, 1, "")
	require.Equal(t, PipelineStallLaneIndependent, empty.Stall())
	for _, stall := range orderedStalls {
		p, _ := newStallPipeline(1, 1, stall)
		require.Equal(t, stall, p.Stall())
	}
}

// pushStaggered pushes X and W into lane 0 on successive cycles and R into
// lane 1 on the next, then lets all of them reach the end of their lanes
// behind a consumer that takes nothing.
func pushStaggered(p *FastPipeline[int], clock *pipelineClock) (x, w, r int) {
	x, w, r = 1, 2, 3
	p.Push(x)
	clock.to(1)
	p.Push(w)
	clock.to(2)
	if p.CanPush() {
		p.Push(r)
	}
	clock.to(6)

	return x, w, r
}

// TestPipelineStallKeepsPushOrderAcrossLanes is the directory scenario: two
// items share a lane, a younger one sits in another lane, and two output slots
// open at once.
func TestPipelineStallKeepsPushOrderAcrossLanes(t *testing.T) {
	independent, clock := newTestPipeline(2, 2)
	x, _, r := pushStaggered(independent, clock)
	sink := MakeBuffer[int](2)
	require.True(t, independent.DrainReady(&sink))
	require.Equal(t, []int{x, r}, sink.Elements(), "independent lanes let the younger item pass")

	blocking, clock := newStallPipeline(2, 2, PipelineStallLastStageBlocking)
	x, w, r := pushStaggered(blocking, clock)
	require.Equal(t, map[int][2]int{x: {0, 1}, w: {0, 0}, r: {1, 1}}, stagesOf(blocking),
		"items still move up inside their lanes")
	sink = MakeBuffer[int](2)
	require.True(t, blocking.DrainReady(&sink))
	require.Equal(t, []int{x}, sink.Elements(), "the younger item waits for the older one")
	_, ok := blocking.Peek()
	require.False(t, ok)
	due, ok := blocking.NextReadyTime()
	require.True(t, ok)
	require.Equal(t, timing.VTimeInPicoSec(7), due)
	clock.to(7)
	require.True(t, blocking.DrainReady(&sink))
	require.Equal(t, []int{x, w}, sink.Elements())
	sink.Pop()
	require.True(t, blocking.DrainReady(&sink))
	require.Equal(t, []int{w, r}, sink.Elements())

	// A rigid pipeline stalls before the third item can enter: it is pushed
	// only after the first two have left.
	rigid, clock := newStallPipeline(2, 2, PipelineStallGlobal)
	rigid.Push(x)
	clock.to(1)
	rigid.Push(w)
	clock.to(2)
	require.False(t, rigid.CanPush(), "a ready item that stays stalls the input")
	clock.to(6)
	sink = MakeBuffer[int](2)
	require.True(t, rigid.DrainReady(&sink))
	require.Equal(t, []int{x}, sink.Elements())
	require.True(t, rigid.CanPush())
	rigid.Push(r)
	clock.to(7)
	require.True(t, rigid.DrainReady(&sink))
	require.Equal(t, []int{x, w}, sink.Elements())
}

func TestOrderedPipelinesMatchIndependentLanesWithoutBackpressure(t *testing.T) {
	for _, stall := range orderedStalls {
		for seed := int64(0); seed < 10; seed++ {
			rng := rand.New(rand.NewSource(seed))
			width, stages := 1+rng.Intn(4), 1+rng.Intn(5)
			ref, refClock := newTestPipeline(width, stages)
			p, clock := newStallPipeline(width, stages, stall)
			next := 0

			for cycle := uint64(1); cycle < 200; cycle++ {
				refClock.to(cycle)
				clock.to(cycle)
				require.Equal(t, popAll(ref), popAll(p), "%s seed %d cycle %d", stall, seed, cycle)

				for rng.Intn(3) != 0 && ref.CanPush() {
					require.True(t, p.CanPush(), "%s seed %d cycle %d", stall, seed, cycle)
					ref.Push(next)
					p.Push(next)
					next++
				}
				require.Equal(t, ref.CanPush(), p.CanPush())
				require.Equal(t, stagesOf(ref), stagesOf(p), "%s seed %d cycle %d", stall, seed, cycle)

				refDue, refOK := ref.NextReadyTime()
				due, ok := p.NextReadyTime()
				require.Equal(t, refOK, ok)
				require.Equal(t, refDue, due)
			}
		}
	}
}

func TestLastStageBlockingReportsOnlyTheOldestItem(t *testing.T) {
	p, clock := newStallPipeline(2, 3, PipelineStallLastStageBlocking)
	p.Push(1) // lane 0
	clock.to(1)
	p.Push(2) // lane 0
	clock.to(2)
	p.Push(3) // lane 0
	clock.to(3)
	p.Push(4) // lane 1: lane 0 is full behind its ready head

	// Item 4 becomes ready in cycle 6, but it cannot leave before items 2
	// and 3, so there is nothing to come back for until a pop.
	_, ok := p.NextReadyTime()
	require.False(t, ok, "the oldest item is ready and nothing else can leave")

	clock.to(10)
	item, ok := p.Pop()
	require.True(t, ok)
	require.Equal(t, 1, item)
	_, ok = p.Peek()
	require.False(t, ok, "item 2 moved up in this cycle; ready item 4 waits behind it")
	due, ok := p.NextReadyTime()
	require.True(t, ok)
	require.Equal(t, timing.VTimeInPicoSec(11), due)

	// UpdateReady still reaches a ready head that cannot leave yet.
	p.UpdateReady(func(item int) int {
		if item == 4 {
			return 40
		}

		return item
	})

	clock.to(11)
	require.Equal(t, []int{2}, popAll(p))
	clock.to(12)
	require.Equal(t, []int{3, 40}, popAll(p))
}

func TestGlobalStallStartsAndEndsWithTheReadyRow(t *testing.T) {
	p, clock := newStallPipeline(2, 3, PipelineStallGlobal)
	p.Push(10)
	p.Push(11)
	clock.to(1)
	p.Push(20)
	clock.to(3)

	// Cycle 3: the first row is ready. Nothing takes it, so the cycle ends
	// stalled.
	require.Equal(t, map[int][2]int{10: {0, 2}, 11: {1, 2}, 20: {0, 1}}, stagesOf(p))
	require.False(t, p.CanPush(), "the input is closed while a ready item stays")
	_, ok := p.NextReadyTime()
	require.False(t, ok, "nothing becomes ready during a stall")
	_, ok = p.NextPushTime()
	require.False(t, ok, "only a pop reopens the input")

	// Six stalled cycles later the follower has not moved.
	clock.to(9)
	require.Equal(t, map[int][2]int{10: {0, 2}, 11: {1, 2}, 20: {0, 1}}, stagesOf(p))

	// The ready row drains partially: one item fits, and the stall goes on.
	sink := MakeBuffer[int](1)
	require.True(t, p.DrainReady(&sink))
	require.Equal(t, []int{10}, sink.Elements())
	require.False(t, p.CanPush())
	clock.to(12)
	require.Equal(t, map[int][2]int{11: {1, 2}, 20: {0, 1}}, stagesOf(p))

	// The last ready item leaves in cycle 12. The input reopens in that cycle,
	// and the follower, which stood still for nine cycles, is ready one cycle
	// later.
	sink.Pop()
	require.True(t, p.DrainReady(&sink))
	require.Equal(t, []int{11}, sink.Elements())
	require.True(t, p.CanPush())
	p.Push(30)
	_, ok = p.Peek()
	require.False(t, ok)
	due, ok := p.NextReadyTime()
	require.True(t, ok)
	require.Equal(t, timing.VTimeInPicoSec(13), due)

	clock.to(13)
	require.Equal(t, []int{20}, popAll(p))
	clock.to(15)
	require.Equal(t, []int{30}, popAll(p))
}

func TestGlobalStallDoesNotCloseBubbles(t *testing.T) {
	independent, independentClock := newTestPipeline(1, 4)
	rigid, rigidClock := newStallPipeline(1, 4, PipelineStallGlobal)
	for _, p := range []*FastPipeline[int]{independent, rigid} {
		p.Push(1)
	}
	independentClock.to(2)
	rigidClock.to(2)
	independent.Push(2)
	rigid.Push(2)
	independentClock.to(9)
	rigidClock.to(9)

	require.Equal(t, map[int][2]int{1: {0, 3}, 2: {0, 2}}, stagesOf(independent),
		"an independent lane closes the gap behind a blocked head")
	require.Equal(t, map[int][2]int{1: {0, 3}, 2: {0, 1}}, stagesOf(rigid),
		"the rigid follower stopped when the head became ready, one stage from the input")

	// The difference shows once the head leaves: the independent follower is
	// ready in the next cycle, the rigid one still has a stage to cross.
	require.Equal(t, []int{1}, popAll(independent))
	require.Equal(t, []int{1}, popAll(rigid))
	independentClock.to(10)
	rigidClock.to(10)
	require.Equal(t, []int{2}, popAll(independent))
	require.Empty(t, popAll(rigid))
	rigidClock.to(11)
	require.Equal(t, []int{2}, popAll(rigid))
}

func TestGlobalStallNextPushTime(t *testing.T) {
	p, clock := newStallPipeline(1, 2, PipelineStallGlobal)

	at, ok := p.NextPushTime()
	require.True(t, ok)
	require.Equal(t, timing.VTimeInPicoSec(0), at)

	p.Push(1)
	at, ok = p.NextPushTime()
	require.True(t, ok, "the lane is busy with this cycle's push only")
	require.Equal(t, timing.VTimeInPicoSec(1), at)

	clock.to(1)
	p.Push(2)
	_, ok = p.NextPushTime()
	require.False(t, ok, "item 1 is ready at the next edge, so the input needs a pop first")
	due, ok := p.NextReadyTime()
	require.True(t, ok)
	require.Equal(t, timing.VTimeInPicoSec(2), due)
}

func TestOrderedPipelinesPauseAndResume(t *testing.T) {
	for _, stall := range orderedStalls {
		p, clock := newStallPipeline(2, 3, stall)
		p.Push(1)
		clock.to(1)
		p.Push(2)
		clock.to(2)
		p.Pause()
		clock.to(50)
		_, ok := p.Peek()
		require.False(t, ok, stall)
		_, ok = p.NextReadyTime()
		require.False(t, ok, stall)
		// Cycle 1 was the last that counted before the pause, and cycle 50
		// is the first after it.
		p.Resume()
		require.Equal(t, map[int][2]int{1: {0, 2}, 2: {0, 1}}, stagesOf(p), stall)

		clock.to(51)
		require.Equal(t, []int{1}, popAll(p), stall)
		clock.to(52)
		require.Equal(t, []int{2}, popAll(p), stall)
	}
}

func TestOrderedPipelinesSurviveJSONMidStall(t *testing.T) {
	for _, stall := range orderedStalls {
		p, clock := newStallPipeline(2, 2, stall)
		p.Push(1)
		clock.to(1)
		p.Push(2)
		clock.to(2)
		if p.CanPush() {
			p.Push(3)
		}
		clock.to(5)
		_, ok := p.Peek()
		require.True(t, ok, stall)

		data, err := json.Marshal(*p)
		require.NoError(t, err)
		require.Contains(t, string(data), `"stall":"`+string(stall)+`"`)

		var restored FastPipeline[int]
		require.NoError(t, json.Unmarshal(data, &restored))
		restoredClock := &pipelineClock{}
		restoredClock.to(5)
		restored.BindClock(restoredClock)
		require.Equal(t, stall, restored.Stall())

		for cycle := uint64(5); cycle < 12; cycle++ {
			clock.to(cycle)
			restoredClock.to(cycle)
			require.Equal(t, stagesOf(p), stagesOf(&restored), "%s cycle %d", stall, cycle)
			require.Equal(t, p.CanPush(), restored.CanPush(), "%s cycle %d", stall, cycle)
			want, wantOK := p.Pop()
			got, gotOK := restored.Pop()
			require.Equal(t, wantOK, gotOK, "%s cycle %d", stall, cycle)
			require.Equal(t, want, got, "%s cycle %d", stall, cycle)
		}
		require.Zero(t, p.Size(), stall)
	}
}

func TestDefaultStallIsNotEncoded(t *testing.T) {
	p, _ := newTestPipeline(2, 2)
	p.Push(1)
	data, err := json.Marshal(*p)
	require.NoError(t, err)
	require.NotContains(t, string(data), "stall")

	explicit, _ := newStallPipeline(2, 2, PipelineStallLaneIndependent)
	explicit.Push(1)
	explicitData, err := json.Marshal(*explicit)
	require.NoError(t, err)
	require.JSONEq(t, string(data), string(explicitData))
}

func TestPipelineStallJSONRejectsBadSnapshots(t *testing.T) {
	const header = `{"width":2,"num_stages":3,"freq":1000000000,`

	for name, c := range map[string]struct {
		stall, entries, want string
	}{
		"unknown stall": {
			"rigid", `[]`, "unsupported pipeline stall",
		},
		"younger item ahead of an older one": {
			"global-stall",
			`[{"lane":0,"progress":1,"item":1},{"lane":1,"progress":2,"item":2}]`,
			"ahead of an older entry",
		},
		"two items of one row in one lane": {
			"global-stall",
			`[{"lane":1,"progress":2,"item":1},{"lane":1,"progress":2,"item":2}]`,
			"holds two items with progress 2",
		},
		"new item behind a ready one": {
			"global-stall",
			`[{"lane":0,"progress":3,"item":1},{"lane":0,"progress":0,"item":2}]`,
			"has no progress",
		},
	} {
		var p FastPipeline[int]
		err := json.Unmarshal([]byte(header+`"stall":"`+c.stall+`","entries":`+c.entries+`}`), &p)
		require.ErrorContains(t, err, c.want, name)
		require.Zero(t, p.Size(), "%s: a rejected snapshot leaves the pipeline unchanged", name)
	}

	// The same entries are fine for lanes that work on their own, and a
	// well-formed rigid snapshot loads.
	for name, snapshot := range map[string]string{
		"independent lanes, stacked in one lane": `"entries":[` +
			`{"lane":1,"progress":2,"item":1},{"lane":1,"progress":2,"item":2}]}`,
		"rigid, two rows": `"stall":"global-stall","entries":[` +
			`{"lane":0,"progress":3,"item":1},{"lane":1,"progress":3,"item":2},{"lane":0,"progress":2,"item":3}]}`,
	} {
		var p FastPipeline[int]
		require.NoError(t, json.Unmarshal([]byte(header+snapshot), &p), name)
	}
}

// steppedStallPipeline is a cycle-by-cycle reference for the ordered stall
// behaviors. Items are numbered in push order.
type steppedStallPipeline struct {
	steppedPipeline

	rigid bool
	// stalled reports whether the last tick left a ready item in a rigid
	// pipeline.
	stalled bool
}

// leavable returns the items that may leave in this cycle, in order: the
// oldest resident items, for as long as they are ready.
func (s *steppedStallPipeline) leavable() []int {
	ready := s.readyHeads()
	resident := []int{}
	for _, lane := range s.lanes {
		for _, item := range lane {
			if item >= 0 {
				resident = append(resident, item)
			}
		}
	}
	slices.Sort(resident)

	n := 0
	for n < len(resident) && slices.Contains(ready, resident[n]) {
		n++
	}

	return resident[:n]
}

// tick runs one cycle. With independent lanes it is the plain reference. A
// rigid pipeline whose ready items do not all leave stands still and accepts
// nothing; otherwise every item moves one stage and new items enter.
func (s *steppedStallPipeline) tick(leaving, accept []int) {
	if !s.rigid {
		s.steppedPipeline.tick(leaving, accept)

		return
	}

	last := len(s.lanes[0]) - 1
	s.stalled = false
	for _, lane := range s.lanes {
		if slices.Contains(leaving, lane[last]) {
			lane[last] = -1
		}
		s.stalled = s.stalled || lane[last] >= 0
	}
	if s.stalled {
		if len(accept) != 0 {
			panic("a stalled rigid pipeline accepted an item")
		}

		return
	}

	for _, lane := range s.lanes {
		copy(lane[1:], lane[:last])
		lane[0] = -1
	}
	for _, item := range accept {
		for _, lane := range s.lanes {
			if lane[0] < 0 {
				lane[0] = item
				break
			}
		}
	}
}

func (s *steppedStallPipeline) clone() *steppedStallPipeline {
	c := *s
	c.lanes = make([][]int, len(s.lanes))
	for l := range s.lanes {
		c.lanes[l] = slices.Clone(s.lanes[l])
	}

	return &c
}

// nextReady returns how many cycles after this one the oldest resident item
// becomes ready if nothing is popped or pushed. It returns false for an empty
// pipeline and when the oldest item is among readyNow, the items that were
// ready in this cycle and stayed.
func (s *steppedStallPipeline) nextReady(readyNow []int) (int, bool) {
	oldest := -1
	for _, lane := range s.lanes {
		for _, item := range lane {
			if item >= 0 && (oldest < 0 || item < oldest) {
				oldest = item
			}
		}
	}
	if oldest < 0 || slices.Contains(readyNow, oldest) {
		return 0, false
	}

	// An item in a final stage after this cycle's tick is ready in the next
	// cycle.
	c := s.clone()
	for wait := 1; ; wait++ {
		if slices.Contains(c.readyHeads(), oldest) {
			return wait, true
		}
		c.tick(nil, nil)
	}
}

// stage0Free reports whether a lane can take an item now.
func (s *steppedStallPipeline) stage0Free() bool {
	for _, lane := range s.lanes {
		if lane[0] < 0 {
			return true
		}
	}

	return false
}

// TestOrderedPipelinesMatchSteppedReference compares random traffic, random
// numbers of pops, and random idle gaps against a model that moves every item
// every cycle.
func TestOrderedPipelinesMatchSteppedReference(t *testing.T) {
	for _, stall := range orderedStalls {
		for seed := int64(0); seed < 40; seed++ {
			rng := rand.New(rand.NewSource(seed))
			width := 1 + rng.Intn(4)
			stages := 1 + rng.Intn(7)
			p, clock := newStallPipeline(width, stages, stall)
			ref := &steppedStallPipeline{
				steppedPipeline: *newSteppedPipeline(width, stages),
				rigid:           stall == PipelineStallGlobal,
			}
			next := 0
			cycle := uint64(0)

			for range 400 {
				gap := 1 + rng.Intn(4)*rng.Intn(3)
				for range gap - 1 {
					ref.tick(nil, nil)
				}
				cycle += uint64(gap)
				clock.to(cycle)

				readyNow := ref.readyHeads()
				leavable := ref.leavable()
				leaving := leavable[:rng.Intn(len(leavable)+1)]
				readyNow = slices.DeleteFunc(readyNow, func(item int) bool {
					return slices.Contains(leaving, item)
				})
				got := make([]int, 0, len(leaving))
				for range leaving {
					item, ok := p.Pop()
					require.True(t, ok, "%s seed %d cycle %d", stall, seed, cycle)
					got = append(got, item)
				}
				require.Equal(t, leaving, got, "%s seed %d cycle %d", stall, seed, cycle)
				if len(leaving) == len(leavable) {
					_, ok := p.Peek()
					require.False(t, ok, "%s seed %d cycle %d: nothing else may leave", stall, seed, cycle)
				}

				stalled := ref.rigid && len(readyNow) > 0
				accept := []int{}
				for rng.Intn(3) != 0 && p.CanPush() {
					require.False(t, stalled, "%s seed %d cycle %d: pushed while stalled", stall, seed, cycle)
					p.Push(next)
					accept = append(accept, next)
					next++
				}

				ref.tick(leaving, accept)
				require.Equal(t, !stalled && ref.stage0Free(), p.CanPush(),
					"%s seed %d cycle %d", stall, seed, cycle)

				wantStages := map[int][2]int{}
				for l, lane := range ref.lanes {
					for s, item := range lane {
						if item >= 0 {
							wantStages[item] = [2]int{l, s}
						}
					}
				}
				require.Equal(t, wantStages, stagesOf(p), "%s seed %d cycle %d", stall, seed, cycle)
				require.Equal(t, len(wantStages), p.Size())

				wait, wantOK := ref.nextReady(readyNow)
				due, ok := p.NextReadyTime()
				require.Equal(t, wantOK, ok, "%s seed %d cycle %d", stall, seed, cycle)
				if ok {
					require.Equal(t, timing.VTimeInPicoSec(cycle+uint64(wait)), due,
						"%s seed %d cycle %d", stall, seed, cycle)
				}
			}
		}
	}
}

func TestOrderedPipelinesCatchUpWithoutAllocating(t *testing.T) {
	for _, stall := range orderedStalls {
		p, clock := newStallPipeline(4, 8, stall)
		cycle := uint64(0)
		step := func() {
			cycle += 1000
			clock.to(cycle)
			for {
				if _, ok := p.Peek(); !ok {
					break
				}
				p.Pop()
			}
			for p.CanPush() {
				p.Push(1)
			}
			_, _ = p.NextReadyTime()
			_, _ = p.NextPushTime()
		}
		for range 32 {
			step()
		}

		require.Zero(t, testing.AllocsPerRun(100, step), stall)
	}
}

// BenchmarkFastPipelineSaturatedCycleByStall runs the workload of
// BenchmarkFastPipelineSaturatedCycle with every stall behavior.
func BenchmarkFastPipelineSaturatedCycleByStall(b *testing.B) {
	for _, stall := range []PipelineStall{
		PipelineStallLaneIndependent, PipelineStallLastStageBlocking, PipelineStallGlobal,
	} {
		b.Run(string(stall), func(b *testing.B) {
			p, clock := newStallPipeline(4, 8, stall)
			cycle := uint64(0)

			b.ReportAllocs()
			for b.Loop() {
				cycle++
				clock.to(cycle)
				for {
					if _, ok := p.Peek(); !ok {
						break
					}
					p.Pop()
				}
				for p.CanPush() {
					p.Push(1)
				}
				_, _ = p.NextReadyTime()
			}
		})
	}
}

func TestDrainReadyOrderedPreservesDependenciesAcrossLanes(t *testing.T) {
	p, clock := newTestPipeline(3, 2)
	p.Push(0)
	clock.to(1)
	p.Push(1) // Behind item 0 in lane 0.
	clock.to(2)
	p.Push(2) // Depends on item 1.
	p.Push(3) // Independent.
	clock.to(6)

	sink := MakeBuffer[int](4)
	ordered := func(older, younger int) bool { return older == 1 && younger == 2 }
	require.True(t, p.DrainReadyOrdered(&sink, ordered))
	require.Equal(t, []int{0, 3}, sink.Elements())
	require.False(t, p.DrainReadyOrdered(&sink, ordered))
	due, ok := p.NextReadyTime()
	require.True(t, ok, "the younger ready head must not hide the older head's wake")
	require.Equal(t, timing.VTimeInPicoSec(7), due)
	clock.to(7)
	require.True(t, p.DrainReadyOrdered(&sink, ordered))
	require.Equal(t, []int{0, 3, 1, 2}, sink.Elements())
}
