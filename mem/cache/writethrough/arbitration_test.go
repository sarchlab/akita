package writethrough

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/sim/queueing"
	"github.com/sarchlab/akita/v5/sim/tasks"
	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

// mixedWorkload exercises hits, misses, same-line hazards, and full-line and
// partial write misses.
func mixedWorkload(r *arbRig) {
	r.prime(lineA, lineB, lineC)
	r.serveLower(100, 400, 7)
	r.get(100, "r0", lineA)
	r.put(100, "w1", lineA, 0x11)
	r.get(100, "r2", lineB)
	r.get(100, "r3", lineA)
	r.put(101, "w4", lineC, 0x22)
	r.get(101, "r5", lineD)
	r.put(101, "w6", lineE, 0x33)
	r.putBytes(101, "w9", lineF, 0x44, 4)
	r.get(102, "r7", lineE)
	r.get(102, "r8", lineC)
	r.get(102, "r10", lineF)
}

// Recorded with mixedWorkload on the cache before arbitration windows.
var (
	mixedCyclesBefore = map[WritePolicy]map[string]uint64{
		WritePolicyWriteAround: {
			"r0": 126, "w1": 148, "r2": 148, "r3": 170, "w4": 170, "r5": 177,
			"w6": 156, "w9": 157, "r7": 178, "r8": 192, "r10": 199,
		},
		WritePolicyWriteEvict: {
			"r0": 126, "w1": 134, "r2": 148, "r3": 155, "w4": 134, "r5": 156,
			"w6": 135, "w9": 135, "r7": 156, "r8": 157, "r10": 157,
		},
		WritePolicyWriteThrough: {
			"r0": 126, "w1": 148, "r2": 148, "r3": 170, "w4": 170, "r5": 177,
			"w6": 170, "w9": 178, "r7": 192, "r8": 192, "r10": 200,
		},
	}
	mixedTicksBefore = map[WritePolicy]int{
		WritePolicyWriteAround: 52, WritePolicyWriteEvict: 40, WritePolicyWriteThrough: 51,
	}
)

// TestArbitrationDefaultsKeepTiming checks that a cache without the
// arbitration settings, one that spells out FIFO order, the width-derived
// queue sizes, and lane-independent pipelines, and one that sets only the
// bank windows all respond in the cycles the cache responded in before the
// settings existed.
func TestArbitrationDefaultsKeepTiming(t *testing.T) {
	explicit := func(spec *Spec) {
		spec.DirAdmitWindow, spec.DirIssueWindow = 1, 1
		spec.BankAdmitWindow, spec.BankIssueWindow = 1, 1
		spec.DirAdmitQueueCapacity = spec.NumReqPerCycle
		spec.DirIssueQueueCapacity = spec.DirectoryWidth
		spec.BankAdmitQueueCapacity = spec.NumReqPerCycle
		spec.BankIssueQueueCapacity = spec.BankWidth
		spec.DirPipelineStall = queueing.PipelineStallLaneIndependent
		spec.BankPipelineStall = queueing.PipelineStallLaneIndependent
	}
	bankWindows := func(spec *Spec) { spec.BankAdmitWindow, spec.BankIssueWindow = 4, 4 }

	for _, policy := range arbPolicies {
		for name, modify := range map[string]func(*Spec){
			"omitted": func(*Spec) {}, "explicit FIFO": explicit, "bank windows": bankWindows,
		} {
			spec := arbSpec(policy)
			modify(&spec)
			r := newArbRig(t, spec)
			mixedWorkload(r)
			r.run()

			res := r.results()
			for label, cycle := range mixedCyclesBefore[policy] {
				require.Equal(t, cycle, res[label].cycle, "%s, %s: %s", policy, name, label)
			}
			require.Len(t, r.ticks, mixedTicksBefore[policy], "%s, %s", policy, name)
			requireFilled(t, res["r3"].data, 0x11)
			requireFilled(t, res["r7"].data, 0x33)
			requireFilled(t, res["r8"].data, 0x22)
			require.Len(t, res["r10"].data, arbLine)
			requireFilled(t, res["r10"].data[:4], 0x44)
			requireFilled(t, res["r10"].data[4:], lowerValue(lineF))
		}

		t.Logf("%s: omitted, explicit FIFO, and bank-window settings respond in the recorded cycles %v with %d ticks",
			policy, mixedCyclesBefore[policy], mixedTicksBefore[policy])
	}
}

// lineHazardWorkload is the sequence of issue #636: a write to line A waits
// for an outstanding read of A, with a read of B and a read of A behind it.
func lineHazardWorkload(r *arbRig) {
	r.prime(lineA, lineB, lineC, lineD)
	r.get(100, "readA", lineA)
	r.put(100, "writeA", lineA, 0x11)
	r.get(100, "readB", lineB)
	r.get(100, "readA2", lineA)
}

func runLineHazard(t *testing.T, policy WritePolicy, window int) map[string]arbResult {
	t.Helper()

	spec := arbSpec(policy)
	spec.DirIssueWindow = window
	r := newArbRig(t, spec)
	lineHazardWorkload(r)
	r.serveLower(100, 400, 7)
	r.run()

	return r.results()
}

func TestIssueWindowLetsIndependentReadPassBlockedWrite(t *testing.T) {
	for _, policy := range arbPolicies {
		fifo, windowed := runLineHazard(t, policy, 0), runLineHazard(t, policy, 4)

		require.Greater(t, fifo["readB"].cycle, fifo["readA"].cycle+uint64(arbSpec(policy).BankLatency),
			"%s: in FIFO order the read of B issues only after the first read of A is done", policy)
		require.Equal(t, windowed["readA"].cycle, windowed["readB"].cycle,
			"%s: within the window the read of B issues with the first read of A", policy)

		for name, res := range map[string]map[string]arbResult{"FIFO": fifo, "windowed": windowed} {
			require.Equal(t, fifo["readA"].cycle, res["readA"].cycle, "%s, %s", policy, name)
			require.Equal(t, fifo["writeA"].cycle, res["writeA"].cycle, "%s, %s", policy, name)
			require.Equal(t, fifo["readA2"].cycle, res["readA2"].cycle, "%s, %s", policy, name)
			require.Greater(t, res["readA2"].cycle, res["writeA"].cycle,
				"%s, %s: the younger read of A waits for the write", policy, name)
			requireFilled(t, res["readA"].data, lowerValue(lineA))
			requireFilled(t, res["readB"].data, lowerValue(lineB))
			requireFilled(t, res["readA2"].data, 0x11)
		}

		t.Logf("%s: read B: cycle %d FIFO, cycle %d with DirIssueWindow 4; write A %d; younger read A %d",
			policy, fifo["readB"].cycle, windowed["readB"].cycle,
			windowed["writeA"].cycle, windowed["readA2"].cycle)
	}
}

func TestIssueWindowStopsAtConfiguredBound(t *testing.T) {
	for _, policy := range arbPolicies {
		run := func(window int) map[string]uint64 {
			spec := arbSpec(policy)
			spec.DirIssueWindow = window
			r := newArbRig(t, spec)
			r.prime(lineA, lineB, lineC)
			r.serveLower(100, 400, 7)
			r.get(100, "readA", lineA)
			r.get(100, "readC", lineC)
			r.put(100, "writeA", lineA, 0x11)
			r.put(100, "writeC", lineC, 0x22)
			r.get(101, "readB", lineB)
			r.run()

			return r.cycles()
		}

		fifo, two, three := run(0), run(2), run(3)

		require.Equal(t, fifo, two,
			"%s: the read of B is the third queued entry, outside a window of two", policy)
		require.Less(t, three["readB"], fifo["readB"],
			"%s: a window of three reaches the read of B", policy)
		require.Equal(t, fifo["writeA"], three["writeA"], policy)
		require.Equal(t, fifo["writeC"], three["writeC"], policy)
	}
}

func TestIssueWindowKeepsMaintenanceOrder(t *testing.T) {
	for _, policy := range arbPolicies {
		run := func(window int, withInvalidate bool) *arbRig {
			spec := arbSpec(policy)
			spec.DirIssueWindow = window
			r := newArbRig(t, spec)
			r.prime(lineA, lineB, lineD)
			r.serveLower(100, 400, 7)
			r.get(100, "readA", lineA)
			r.put(100, "writeA", lineA, 0x11)
			if withInvalidate {
				r.invalidate(100, lineD)
			}
			r.get(104, "readB", lineB)
			r.run()

			return r
		}

		plain, fifo, maintained := run(4, false), run(0, true), run(4, true)
		plainCycles, cycles := plain.cycles(), maintained.cycles()
		bankLatency := uint64(arbSpec(policy).BankLatency)

		require.Less(t, plainCycles["readB"], plainCycles["readA"]+bankLatency,
			"%s: without maintenance, B passes the blocked write", policy)
		require.Len(t, maintained.ctrlCycles, 1, "%s: the invalidation is acknowledged once", policy)
		require.Equal(t, fifo.ctrlCycles, maintained.ctrlCycles,
			"%s: the maintenance lookup does not pass the blocked write", policy)
		require.GreaterOrEqual(t, maintained.ctrlCycles[0], cycles["readA"], policy)
		require.Equal(t, fifo.cycles(), cycles,
			"%s: the read of B does not pass the maintenance lookup", policy)

		spec := maintained.comp.Spec
		_, _, found := cache.DirectoryLookup(&maintained.comp.State.DirectoryState,
			spec.NumSets, spec.blockSize(), 0, lineD)
		require.False(t, found, "%s: the line is invalidated", policy)
	}
}

func TestIssueWindowDoesNotPassFullDownstreamResource(t *testing.T) {
	for _, policy := range arbPolicies {
		run := func(window int) map[string]uint64 {
			spec := arbSpec(policy)
			spec.NumMSHREntries = 1
			spec.DirIssueWindow = window
			r := newArbRig(t, spec)
			r.prime(lineB)
			r.serveLower(100, 300, 40)
			r.get(100, "missE", lineE)
			r.get(100, "missF", lineF)
			r.get(100, "hitB", lineB)
			r.run()

			return r.cycles()
		}

		fifo, windowed := run(0), run(4)

		require.Equal(t, fifo, windowed,
			"%s: a miss that waits for an MSHR entry stalls the queue", policy)
		require.Greater(t, windowed["hitB"], uint64(140), "%s: the hit waits for the first fetch", policy)
	}
}

func TestIssueWindowWakesAndResumes(t *testing.T) {
	for _, policy := range arbPolicies {
		run := func(forceTicks bool) *arbRig {
			spec := arbSpec(policy)
			spec.DirIssueWindow = 4
			r := newArbRig(t, spec)
			lineHazardWorkload(r)
			r.serveLower(100, 400, 7)
			if forceTicks {
				for cycle := uint64(100); cycle < 300; cycle++ {
					r.at(cycle, r.comp.TickLater)
				}
			}
			r.run()

			return r
		}

		lazy, eager := run(false), run(true)

		require.Equal(t, eager.cycles(), lazy.cycles(),
			"%s: a sleeping cache must respond in the same cycles", policy)
		require.Less(t, len(lazy.ticks), len(eager.ticks)/2,
			"%s: the cache sleeps while entries only wait", policy)
	}
}

func TestArbitrationStateSurvivesCheckpoint(t *testing.T) {
	for _, policy := range arbPolicies {
		path := filepath.Join(t.TempDir(), "ck.tar.gz")
		spec := arbSpec(policy)
		spec.DirIssueWindow, spec.DirAdmitWindow = 4, 4
		spec.TagBanks = arbTagBanks()

		ref := newArbRig(t, spec)
		lineHazardWorkload(ref)
		ref.get(100, "readC", lineC)
		ref.get(101, "readD", lineD)
		stop := timing.VTimeInPicoSec(104) * spec.Freq.Period()
		require.NoError(t, ref.engine.RunUntil(stop))
		require.NotZero(t, ref.comp.State.DirBuf.Size(), "%s: requests wait for a tag port", policy)
		require.NotZero(t, ref.comp.State.DirPostBuf.Size(), "%s: the write waits for its line", policy)
		require.NoError(t, ref.sim.SaveCheckpoint(path))

		resumed := newArbRig(t, spec)
		require.NoError(t, resumed.sim.LoadCheckpoint(path))
		require.Equal(t, ref.comp.State.DirBuf.Elements(), resumed.comp.State.DirBuf.Elements())
		require.Equal(t, ref.comp.State.DirPostBuf.Elements(), resumed.comp.State.DirPostBuf.Elements())
		require.Equal(t, ref.comp.State.TagPorts, resumed.comp.State.TagPorts)
		resumed.labels = ref.labels
		for addr, line := range ref.lower {
			resumed.lower[addr] = append([]byte(nil), line...)
		}

		ref.ticks, ref.sends = nil, nil
		for _, r := range []*arbRig{ref, resumed} {
			r.serveLower(105, 400, 7)
			r.run()
		}

		require.NotEmpty(t, ref.sends, policy)
		require.Equal(t, ref.sends, resumed.sends, policy)
		require.Equal(t, ref.ticks, resumed.ticks, policy)
	}
}

// arbTagBanks splits the lines into two tag banks by their line number's low
// bit, with one lookup port each.
func arbTagBanks() cache.TagBanks {
	return cache.TagBanks{NumBanks: 2, PortsPerBank: 1}
}

func runTagBanks(
	t *testing.T, policy WritePolicy, modify func(*Spec), requests func(*arbRig),
) *arbRig {
	t.Helper()

	spec := arbSpec(policy)
	spec.TagBanks = arbTagBanks()
	modify(&spec)

	r := newArbRig(t, spec)
	r.prime(lineA, lineB, lineC, lineD, lineE)
	r.serveLower(100, 400, 7)
	requests(r)
	r.run()

	return r
}

func TestTagBankAdmitsItsPortsPerCycle(t *testing.T) {
	sameBank := func(r *arbRig) {
		r.get(100, "a", lineA)
		r.get(100, "c", lineC)
		r.get(100, "e", lineE)
	}
	policy := WritePolicyWriteAround

	free := runTagBanks(t, policy, func(s *Spec) { s.TagBanks = cache.TagBanks{} }, sameBank).cycles()
	one := runTagBanks(t, policy, func(*Spec) {}, sameBank).cycles()
	two := runTagBanks(t, policy, func(s *Spec) { s.TagBanks.PortsPerBank = 2 }, sameBank).cycles()

	base := free["a"]
	require.Equal(t, map[string]uint64{"a": base, "c": base, "e": base}, free)
	require.Equal(t, map[string]uint64{"a": base, "c": base + 1, "e": base + 2}, one,
		"one lookup of the bank starts per cycle; the uncontended lookup is as fast as before")
	require.Equal(t, map[string]uint64{"a": base, "c": base, "e": base + 1}, two)
}

func TestTagBanksProgressIndependently(t *testing.T) {
	r := runTagBanks(t, WritePolicyWriteAround, func(*Spec) {}, func(r *arbRig) {
		r.get(100, "a", lineA)
		r.get(100, "b", lineB)
	})

	cycles := r.cycles()
	require.Equal(t, cycles["a"], cycles["b"], "lookups in different banks start in the same cycle")
}

func TestTagBankPortsServeWrites(t *testing.T) {
	requests := func(r *arbRig) {
		r.put(100, "writeA", lineA, 0x11)
		r.get(100, "readC", lineC)
	}

	for _, policy := range arbPolicies {
		free := runTagBanks(t, policy, func(s *Spec) { s.TagBanks = cache.TagBanks{} }, requests).cycles()
		banked := runTagBanks(t, policy, func(*Spec) {}, requests).cycles()

		require.Equal(t, free["writeA"], banked["writeA"], policy)
		require.Equal(t, free["readC"]+1, banked["readC"],
			"%s: the write took the bank's port of the cycle", policy)
	}
}

func TestAdmitWindowLetsOtherBankPassWaitingRequest(t *testing.T) {
	requests := func(r *arbRig) {
		r.get(100, "a", lineA)
		r.get(100, "c", lineC)
		r.get(100, "b", lineB)
	}
	policy := WritePolicyWriteAround

	fifo := runTagBanks(t, policy, func(*Spec) {}, requests).cycles()
	windowed := runTagBanks(t, policy, func(s *Spec) { s.DirAdmitWindow = 3 }, requests).cycles()

	require.Equal(t, fifo["a"]+1, fifo["c"])
	require.Equal(t, fifo["c"], fifo["b"], "in FIFO order B waits behind C, which waits for bank 0")
	require.Equal(t, fifo["a"], windowed["a"])
	require.Equal(t, fifo["c"], windowed["c"], "requests of one bank keep their order")
	require.Equal(t, windowed["a"], windowed["b"], "within the window B starts with A")
}

// tagPortRecorder counts the tag-port milestones of every req_in task, and
// remembers which request each of those tasks serves.
type tagPortRecorder struct {
	tasks.NopObserver
	requests map[uint64]uint64 // req_in task ID -> request message ID
	waits    map[uint64]int    // task ID -> tag-port milestones
}

func (r *tagPortRecorder) TaskStarted(task tasks.Task) {
	if task.Kind == tasks.KindReqIn {
		r.requests[task.ID] = task.MsgID
	}
}

func (r *tagPortRecorder) MilestoneAdded(m tasks.Milestone) {
	if m.Kind == tasks.MilestoneKindHardwareResource && m.What == "Cache.tag_port" {
		r.waits[m.TaskID]++
	}
}

// waitsByLabel returns the number of tag-port milestones of every labeled
// request that has one, by label. It fails if a milestone sits on a task that
// is not the req_in of a labeled request.
func (r *tagPortRecorder) waitsByLabel(t *testing.T, labels map[uint64]string) map[string]int {
	t.Helper()

	out := map[string]int{}
	for task, count := range r.waits {
		msgID, isReqIn := r.requests[task]
		require.True(t, isReqIn, "task %d with a tag-port milestone is not a req_in", task)
		label := labels[msgID]
		require.NotEmpty(t, label, "task %d serves an unlabeled request", task)
		out[label] += count
	}

	return out
}

func TestTagPortWaitIsReportedOncePerBlockedRequest(t *testing.T) {
	rec := &tagPortRecorder{requests: map[uint64]uint64{}, waits: map[uint64]int{}}
	spec := arbSpec(WritePolicyWriteAround)
	spec.TagBanks = arbTagBanks()

	r := newArbRig(t, spec)
	r.prime(lineA, lineB, lineC, lineE)
	r.at(99, func() { r.sim.TaskTracker().Subscribe(rec, r.comp) })
	r.get(100, "a", lineA)
	r.get(100, "c", lineC)
	r.get(100, "e", lineE)
	r.get(100, "b", lineB)
	r.run()

	cycles := r.cycles()
	require.Equal(t, cycles["a"]+2, cycles["e"], "the third request retried for two cycles")
	require.Equal(t, cycles["e"], cycles["b"], "in FIFO order B queues behind E")

	served := map[string]bool{}
	for _, msgID := range rec.requests {
		served[r.labels[msgID]] = true
	}
	require.Equal(t, map[string]bool{"a": true, "b": true, "c": true, "e": true}, served,
		"every request has a req_in task")
	require.Equal(t, map[string]int{"c": 1, "e": 1}, rec.waitsByLabel(t, r.labels),
		"C and E were refused a port and report it once; A got one, and B only queued behind them")
}

func TestZeroLatencyStagesAdmitTheirWidth(t *testing.T) {
	for _, latency := range []int{0, 1} {
		spec := arbSpec(WritePolicyWriteAround)
		spec.NumReqPerCycle = 4
		spec.DirectoryWidth, spec.BankWidth = 1, 1
		spec.DirLatency, spec.BankLatency = latency, latency
		spec.DirIssueQueueCapacity, spec.BankIssueQueueCapacity = 4, 4

		r := newArbRig(t, spec)
		s := &r.comp.State
		mw := r.comp.Middlewares.Pipeline
		s.Transactions = make([]transactionState, 4)
		for i := range s.Transactions {
			s.Transactions[i] = transactionState{
				HasRead: true, ReadAddress: lineA + uint64(i)*arbLine, BankAction: bankActionReadHit,
			}
			s.DirBuf.Push(i)
			s.BankBufs[0].Push(i)
		}

		require.True(t, mw.directoryStage.acceptIntoPipeline(), "latency %d", latency)
		require.Equal(t, 3, s.DirBuf.Size(),
			"latency %d: a one-wide directory starts one lookup per cycle", latency)

		require.True(t, mw.bankStages[0].Tick(), "latency %d", latency)
		require.Equal(t, 3, s.BankBufs[0].Size(),
			"latency %d: a one-wide bank takes one transaction per cycle", latency)
	}
}

func TestArbitratedQueueCapacities(t *testing.T) {
	capacities := func(spec Spec) [4]int {
		c := &Comp{}
		c.Spec = spec
		c.State.Initialize(c)
		s := &c.State

		return [4]int{
			s.DirBuf.Capacity(), s.DirPostBuf.Capacity(),
			s.BankBufs[0].Capacity(), s.BankPostBufs[0].Capacity(),
		}
	}

	spec := arbSpec(WritePolicyWriteAround)
	spec.NumReqPerCycle, spec.DirectoryWidth, spec.BankWidth = 3, 5, 7
	require.Equal(t, [4]int{3, 5, 3, 7}, capacities(spec), "sizes derive from the widths")

	spec.DirAdmitQueueCapacity, spec.DirIssueQueueCapacity = 11, 12
	spec.BankAdmitQueueCapacity, spec.BankIssueQueueCapacity = 13, 14
	require.Equal(t, [4]int{11, 12, 13, 14}, capacities(spec))
}

func TestInvalidArbitrationSettings(t *testing.T) {
	for name, modify := range map[string]func(*Spec){
		"negative DirAdmitWindow":         func(s *Spec) { s.DirAdmitWindow = -1 },
		"negative DirIssueWindow":         func(s *Spec) { s.DirIssueWindow = -1 },
		"negative BankAdmitWindow":        func(s *Spec) { s.BankAdmitWindow = -1 },
		"negative BankIssueWindow":        func(s *Spec) { s.BankIssueWindow = -1 },
		"negative DirAdmitQueueCapacity":  func(s *Spec) { s.DirAdmitQueueCapacity = -1 },
		"negative DirIssueQueueCapacity":  func(s *Spec) { s.DirIssueQueueCapacity = -1 },
		"negative BankAdmitQueueCapacity": func(s *Spec) { s.BankAdmitQueueCapacity = -1 },
		"negative BankIssueQueueCapacity": func(s *Spec) { s.BankIssueQueueCapacity = -1 },
		"tag banks without ports":         func(s *Spec) { s.TagBanks.NumBanks = 2 },
	} {
		spec := arbSpec(WritePolicyWriteAround)
		modify(&spec)
		require.Error(t, validateSpec(spec), name)
	}

	spec := arbSpec(WritePolicyWriteAround)
	spec.DirIssueWindow, spec.DirIssueQueueCapacity = 64, 2
	require.NoError(t, validateSpec(spec), "a window deeper than its queue is allowed")
}

func TestSliceLocalFillAndInvalidate(t *testing.T) {
	for _, mapping := range []cache.SetMapping{cache.SetMappingModulo, cache.SetMappingXOR} {
		t.Run(string(mapping), func(t *testing.T) { testSliceLocalFillAndInvalidate(t, mapping) })
	}
}

func testSliceLocalFillAndInvalidate(t *testing.T, mapping cache.SetMapping) {
	t.Helper()
	spec := arbSpec(arbPolicies[0])
	spec.SetIndexing = cache.SetIndexing{Mapping: mapping, LineStride: 4}
	if mapping == cache.SetMappingXOR {
		spec.SetIndexing = cache.SetIndexing{Mapping: mapping}
		spec.SetXORMasks = []uint64{4 | 128, 8, 16, 32}
	}
	require.NotEqual(t, cache.DirectorySetID(lineB, arbLine, spec.NumSets),
		spec.SetSelector().SetID(lineB, arbLine, spec.NumSets))
	r := newArbRig(t, spec)
	r.prime(lineA, lineB)
	r.invalidate(100, lineB)
	r.get(110, "retained", lineA)
	r.run()
	requireFilled(t, r.results()["retained"].data, lowerValue(lineA))
	require.Len(t, r.ctrlCycles, 1)
	ds := &r.comp.State.DirectoryState
	for _, tc := range []struct {
		addr     uint64
		resident bool
	}{{lineA, true}, {lineB, false}} {
		_, _, found := spec.SetSelector().Lookup(ds, spec.NumSets, arbLine, 0, tc.addr)
		require.Equal(t, tc.resident, found)
	}
}

func TestSliceLocalWriteHitAndMiss(t *testing.T) {
	for _, policy := range arbPolicies {
		t.Run(string(policy), func(t *testing.T) {
			spec := arbSpec(policy)
			const hit, full, partial uint64 = lineA, lineA + 4*arbLine, lineA + 8*arbLine
			spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingModulo, LineStride: 4}
			for _, addr := range []uint64{hit, full, partial} {
				require.NotEqual(t, cache.DirectorySetID(addr, arbLine, spec.NumSets),
					spec.SetIndexing.SetID(addr, arbLine, spec.NumSets))
			}
			r := newArbRig(t, spec)
			r.prime(hit)
			r.serveLower(100, 500, 5)
			r.put(100, "write hit", hit, 0x11)
			r.put(130, "full miss", full, 0x22)
			r.putBytes(160, "partial miss", partial, 0x33, 1)
			// Check the directory before the verification reads can allocate anything.
			r.at(270, func() {
				for _, addr := range []uint64{hit, full, partial} {
					copies := 0
					for setID, set := range r.comp.State.DirectoryState.Sets {
						for _, b := range set.Blocks {
							if b.IsValid && b.Tag == addr {
								require.Equal(t, int(addr/arbLine/4)%spec.NumSets, setID)
								copies++
							}
						}
					}
					if policy == WritePolicyWriteThrough || (policy == WritePolicyWriteAround && addr == hit) {
						require.Equal(t, 1, copies)
					} else {
						require.Zero(t, copies)
					}
				}
			})
			r.get(300, "hit", hit)
			r.get(330, "full", full)
			r.get(360, "partial", partial)
			r.run()
			results := r.results()
			requireFilled(t, results["hit"].data, 0x11)
			requireFilled(t, results["full"].data, 0x22)
			data := results["partial"].data
			require.Len(t, data, arbLine)
			require.Equal(t, byte(0x33), data[0])
			requireFilled(t, data[1:], lowerValue(partial))
		})
	}
}

func TestRejectInvalidSetMapping(t *testing.T) {
	spec := DefaultSpec()
	spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingModulo}
	require.ErrorContains(t, validateSpec(spec), "positive LineStride")

	spec.NumSets = 3
	spec.SetXORMasks = []uint64{1, 2}
	spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingModulo, LineStride: 1}
	require.ErrorContains(t, validateSpec(spec), "only XOR")
	spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingXOR}
	require.ErrorContains(t, validateSpec(spec), "power of two")
}

func TestSetMaskSpecRoundTrip(t *testing.T) {
	spec := arbSpec(arbPolicies[0])
	spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingXOR}
	spec.SetXORMasks = []uint64{4 | 128, 8, 16, 32}
	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"set_xor_masks":[132,8,16,32]`)
	var restored Spec
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.Equal(t, spec.SetIndexing, restored.SetIndexing)
	require.Equal(t, spec.SetXORMasks, restored.SetXORMasks)
	r := newArbRig(t, restored)
	restored.SetXORMasks[0] = 0
	require.Equal(t, uint64(132), r.comp.Spec.SetXORMasks[0])
}
