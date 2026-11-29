package writeback

import (
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/mem"
	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	akitasim "github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/tasks"
	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

// mixedWorkload exercises hits, misses, same-line hazards, and evictions.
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
	r.get(102, "r7", lineE)
	r.get(102, "r8", lineC)
}

// TestArbitrationDefaultsKeepTiming checks that a cache without the
// arbitration settings, and one that spells out FIFO order and the
// width-derived queue sizes, both respond in the cycles the cache responded in
// before the settings existed.
func TestArbitrationDefaultsKeepTiming(t *testing.T) {
	// Recorded with this workload on the cache before arbitration windows.
	before := map[string]uint64{
		"r0": 124, "w1": 146, "r2": 146, "r3": 168, "w4": 168,
		"r5": 178, "w6": 168, "r7": 190, "r8": 190,
	}
	const ticksBefore = 44

	// BankIssueWindow stays zero: the bank output has always looked at its
	// whole queue, and one would make it FIFO.
	explicit := arbSpec()
	explicit.DirAdmitWindow, explicit.DirIssueWindow, explicit.BankAdmitWindow = 1, 1, 1
	explicit.DirAdmitQueueCapacity = explicit.NumReqPerCycle
	explicit.DirIssueQueueCapacity = explicit.DirectoryWidth
	explicit.BankAdmitQueueCapacity = explicit.NumReqPerCycle
	explicit.BankIssueQueueCapacity = explicit.BankWidth

	for name, spec := range map[string]Spec{"omitted": arbSpec(), "explicit FIFO": explicit} {
		r := newArbRig(t, spec)
		mixedWorkload(r)
		r.run()

		res := r.results()
		for label, cycle := range before {
			require.Equal(t, cycle, res[label].cycle, "%s: %s", name, label)
		}
		require.Len(t, r.ticks, ticksBefore, name)
		requireFilled(t, res["r3"].data, 0x11)
		requireFilled(t, res["r7"].data, 0x33)
		requireFilled(t, res["r8"].data, 0x22)
	}

	t.Logf("omitted and explicit FIFO settings respond in the recorded cycles %v with %d ticks",
		before, ticksBefore)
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

func runLineHazard(t *testing.T, window int) map[string]arbResult {
	t.Helper()

	spec := arbSpec()
	spec.DirIssueWindow = window
	r := newArbRig(t, spec)
	lineHazardWorkload(r)
	r.run()

	return r.results()
}

func TestIssueWindowLetsIndependentReadPassBlockedWrite(t *testing.T) {
	fifo, windowed := runLineHazard(t, 0), runLineHazard(t, 4)

	require.Equal(t, fifo["writeA"].cycle, fifo["readB"].cycle,
		"in FIFO order the read of B issues only with the write to A")
	require.Equal(t, windowed["readA"].cycle, windowed["readB"].cycle,
		"within the window the read of B issues with the first read of A")
	require.Less(t, windowed["readB"].cycle, fifo["readB"].cycle)

	for name, res := range map[string]map[string]arbResult{"FIFO": fifo, "windowed": windowed} {
		require.Equal(t, fifo["readA"].cycle, res["readA"].cycle, name)
		require.Equal(t, fifo["writeA"].cycle, res["writeA"].cycle, name)
		require.Equal(t, fifo["readA2"].cycle, res["readA2"].cycle, name)
		require.Greater(t, res["readA2"].cycle, res["writeA"].cycle,
			"%s: the younger read of A waits for the write", name)
		requireFilled(t, res["readA"].data, lowerValue(lineA))
		requireFilled(t, res["readB"].data, lowerValue(lineB))
		requireFilled(t, res["readA2"].data, 0x11)
	}

	t.Logf("read B: cycle %d FIFO, cycle %d with DirIssueWindow 4; write A %d; younger read A %d",
		fifo["readB"].cycle, windowed["readB"].cycle,
		windowed["writeA"].cycle, windowed["readA2"].cycle)
}

func TestIssueWindowStopsAtConfiguredBound(t *testing.T) {
	run := func(window int) map[string]uint64 {
		spec := arbSpec()
		spec.DirIssueWindow = window
		r := newArbRig(t, spec)
		r.prime(lineA, lineB, lineC)
		r.get(100, "readA", lineA)
		r.get(100, "readC", lineC)
		r.put(100, "writeA", lineA, 0x11)
		r.put(100, "writeC", lineC, 0x22)
		r.get(101, "readB", lineB)
		r.run()

		return r.cycles()
	}

	fifo, two, three := run(0), run(2), run(3)

	require.Equal(t, fifo, two, "the read of B is the third queued entry, outside a window of two")
	require.Less(t, three["readB"], fifo["readB"], "a window of three reaches the read of B")
	require.Equal(t, fifo["writeA"], three["writeA"])
	require.Equal(t, fifo["writeC"], three["writeC"])
}

func TestIssueWindowKeepsMaintenanceOrder(t *testing.T) {
	run := func(window int, withInvalidate bool) *arbRig {
		spec := arbSpec()
		spec.DirIssueWindow = window
		r := newArbRig(t, spec)
		r.prime(lineA, lineB, lineD)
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

	require.Less(t, plainCycles["readB"], plainCycles["writeA"], "without maintenance, B passes")
	require.Len(t, maintained.ctrlCycles, 1, "the invalidation is acknowledged once")
	require.Equal(t, fifo.ctrlCycles, maintained.ctrlCycles,
		"the maintenance lookup does not pass the blocked write")
	require.GreaterOrEqual(t, maintained.ctrlCycles[0], cycles["readA"])
	require.Equal(t, fifo.cycles(), cycles, "the read of B does not pass the maintenance lookup")

	spec := maintained.comp.Spec
	_, _, found := cache.DirectoryLookup(&maintained.comp.State.DirectoryState,
		spec.NumSets, 1<<spec.Log2BlockSize, 0, lineD)
	require.False(t, found, "the line is invalidated")
}

func TestIssueWindowDoesNotPassFullDownstreamResource(t *testing.T) {
	run := func(window int) map[string]uint64 {
		spec := arbSpec()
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

	require.Equal(t, fifo, windowed, "a miss that waits for an MSHR entry stalls the queue")
	require.Greater(t, windowed["hitB"], uint64(140), "the hit waits for the first fetch")
}

func TestIssueWindowWakesAndResumes(t *testing.T) {
	run := func(forceTicks bool) *arbRig {
		spec := arbSpec()
		spec.DirIssueWindow = 4
		r := newArbRig(t, spec)
		lineHazardWorkload(r)
		if forceTicks {
			for cycle := uint64(100); cycle < 300; cycle++ {
				r.at(cycle, r.comp.TickLater)
			}
		}
		r.run()

		return r
	}

	lazy, eager := run(false), run(true)

	require.Equal(t, eager.cycles(), lazy.cycles(), "a sleeping cache must respond in the same cycles")
	require.Less(t, len(lazy.ticks), len(eager.ticks)/2, "the cache sleeps while entries only wait")
}

func TestArbitrationStateSurvivesCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ck.tar.gz")
	spec := arbSpec()
	spec.DirIssueWindow, spec.DirAdmitWindow = 4, 4
	spec.TagBanks = cache.TagBanks{NumBanks: 2, PortsPerBank: 1}

	workload := func(r *arbRig) {
		lineHazardWorkload(r)
		r.get(100, "readC", lineC)
		r.get(101, "readD", lineD)
	}

	ref := newArbRig(t, spec)
	workload(ref)
	stop := timing.VTimeInPicoSec(103) * spec.Freq.Period()
	require.NoError(t, ref.engine.RunUntil(stop))
	require.NotZero(t, ref.comp.State.DirStageBuf.Size(), "requests wait for a tag port")
	require.NotZero(t, ref.comp.State.DirPostPipelineBuf.Size(), "the write waits for its line")
	require.NoError(t, ref.sim.SaveCheckpoint(path))

	resumed := newArbRig(t, spec)
	require.NoError(t, resumed.sim.LoadCheckpoint(path))
	require.Equal(t, ref.comp.State.DirStageBuf.Elements(), resumed.comp.State.DirStageBuf.Elements())
	require.Equal(t, ref.comp.State.DirPostPipelineBuf.Elements(),
		resumed.comp.State.DirPostPipelineBuf.Elements())
	require.Equal(t, ref.comp.State.TagPorts, resumed.comp.State.TagPorts)
	resumed.labels = ref.labels

	ref.ticks, ref.sends = nil, nil
	ref.run()
	resumed.run()

	require.NotEmpty(t, ref.sends)
	require.Equal(t, ref.sends, resumed.sends)
	require.Equal(t, ref.ticks, resumed.ticks)
}

// arbTagBanks splits the lines into two tag banks by their line number's low
// bit, with one lookup port each.
func arbTagBanks() cache.TagBanks {
	return cache.TagBanks{NumBanks: 2, PortsPerBank: 1}
}

func runTagBanks(t *testing.T, modify func(*Spec), requests func(*arbRig)) *arbRig {
	t.Helper()

	spec := arbSpec()
	spec.TagBanks = arbTagBanks()
	modify(&spec)

	r := newArbRig(t, spec)
	r.prime(lineA, lineB, lineC, lineD, lineE)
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

	free := runTagBanks(t, func(s *Spec) { s.TagBanks = cache.TagBanks{} }, sameBank).cycles()
	one := runTagBanks(t, func(*Spec) {}, sameBank).cycles()
	two := runTagBanks(t, func(s *Spec) { s.TagBanks.PortsPerBank = 2 }, sameBank).cycles()

	base := free["a"]
	require.Equal(t, map[string]uint64{"a": base, "c": base, "e": base}, free)
	require.Equal(t, map[string]uint64{"a": base, "c": base + 1, "e": base + 2}, one,
		"one lookup of the bank starts per cycle; the uncontended lookup is as fast as before")
	require.Equal(t, map[string]uint64{"a": base, "c": base, "e": base + 1}, two)
}

func TestTagBanksProgressIndependently(t *testing.T) {
	r := runTagBanks(t, func(*Spec) {}, func(r *arbRig) {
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

	free := runTagBanks(t, func(s *Spec) { s.TagBanks = cache.TagBanks{} }, requests).cycles()
	banked := runTagBanks(t, func(*Spec) {}, requests).cycles()

	require.Equal(t, free["writeA"], banked["writeA"])
	require.Equal(t, free["readC"]+1, banked["readC"], "the write took the bank's port of the cycle")
}

func TestAdmitWindowLetsOtherBankPassWaitingRequest(t *testing.T) {
	requests := func(r *arbRig) {
		r.get(100, "a", lineA)
		r.get(100, "c", lineC)
		r.get(100, "b", lineB)
	}

	fifo := runTagBanks(t, func(*Spec) {}, requests).cycles()
	windowed := runTagBanks(t, func(s *Spec) { s.DirAdmitWindow = 3 }, requests).cycles()

	require.Equal(t, fifo["a"]+1, fifo["c"])
	require.Equal(t, fifo["c"], fifo["b"], "in FIFO order B waits behind C, which waits for bank 0")
	require.Equal(t, fifo["a"], windowed["a"])
	require.Equal(t, fifo["c"], windowed["c"], "requests of one bank keep their order")
	require.Equal(t, windowed["a"], windowed["b"], "within the window B starts with A")
}

// tagPortRecorder counts the tag-port milestones of every task.
type tagPortRecorder struct {
	tasks.NopObserver
	waits map[uint64]int
}

func (r *tagPortRecorder) MilestoneAdded(m tasks.Milestone) {
	if m.Kind == tasks.MilestoneKindHardwareResource && m.What == "Cache.tag_port" {
		r.waits[m.TaskID]++
	}
}

func TestTagPortWaitIsReportedOncePerBlockedRequest(t *testing.T) {
	rec := &tagPortRecorder{waits: map[uint64]int{}}
	spec := arbSpec()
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
	require.Len(t, rec.waits, 2, "C and E waited for a port; A did not, and B only queued behind them")
	for task, count := range rec.waits {
		require.Equal(t, 1, count, "task %d reports its tag-port wait once", task)
	}
}

func TestBankAdmitWindowLetsHitsPassHeldEvictions(t *testing.T) {
	for _, c := range []struct {
		name    string
		window  int
		hold    func(*state, *bankStage)
		pulled  bool
		waiting []int
	}{
		{"FIFO, reserved lane", 0, holdDownwardLane, false, []int{0, 1}},
		{"window, reserved lane", 2, holdDownwardLane, true, []int{0}},
		{"FIFO, full write buffer", 1, fillWriteBufferBuf, false, []int{0, 1}},
		{"window, full write buffer", 2, fillWriteBufferBuf, true, []int{0}},
		{"window, nothing held", 2, func(*state, *bankStage) {}, true, []int{1}},
	} {
		comp, _ := newRetryCache(t)
		comp.Spec.BankAdmitWindow = c.window
		s := &comp.State
		bank := comp.Middlewares.Pipeline.bankStages[0]
		c.hold(s, bank)
		s.Transactions = []transactionState{{Action: bankEvict}, {Action: bankReadHit}}
		s.DirToBankBufs[0].Push(0)
		s.DirToBankBufs[0].Push(1)

		require.Equal(t, c.pulled, bank.pullFromBuf(), c.name)
		require.Equal(t, c.waiting, s.DirToBankBufs[0].Elements(), c.name)
	}
}

func holdDownwardLane(s *state, bank *bankStage) {
	s.BankDownwardInflightTransCounts[0] = bank.pipelineWidth - 1
}

func fillWriteBufferBuf(s *state, _ *bankStage) {
	for s.WriteBufferBuf.CanPush() {
		s.WriteBufferBuf.Push(0)
	}
}

func TestBankAdmitWindowHoldsFetchesWithEvictions(t *testing.T) {
	comp, _ := newRetryCache(t)
	comp.Spec.BankAdmitWindow = 3
	s := &comp.State
	bank := comp.Middlewares.Pipeline.bankStages[0]
	fillWriteBufferBuf(s, bank)
	s.Transactions = []transactionState{
		{Action: writeBufferFetch}, {Action: bankEvictAndFetch}, {Action: bankWriteHit},
	}
	for idx := range s.Transactions {
		s.DirToBankBufs[0].Push(idx)
	}

	require.True(t, bank.pullFromBuf())
	require.False(t, bank.pullFromBuf())
	require.Equal(t, []int{0, 1}, s.DirToBankBufs[0].Elements(),
		"only the write hit passes; the fetch and the eviction wait for the write buffer")
}

// TestBankAdmitWindowChangesGatesWithOneEntryQueue shows that BankAdmitWindow
// is more than a depth: above one it stops the downward gates from holding
// read and write hits, even when the queue holds a single entry.
func TestBankAdmitWindowChangesGatesWithOneEntryQueue(t *testing.T) {
	for window, pulled := range map[int]bool{0: false, 1: false, 2: true} {
		sim := akitasim.MakeBuilder().Build()
		t.Cleanup(func() { require.NoError(t, sim.Terminate()) })

		spec := stageTestSpec()
		spec.BankAdmitQueueCapacity = 1
		spec.BankAdmitWindow = window
		comp := buildStageTestComp(sim, spec,
			Resources{Storage: mem.NewStorage(16 * mem.KB)}, makePorts(sim, "Cache", 1))
		s := &comp.State
		bank := comp.Middlewares.Pipeline.bankStages[0]
		require.Equal(t, 1, s.DirToBankBufs[0].Capacity())
		holdDownwardLane(s, bank)
		s.Transactions = []transactionState{{Action: bankReadHit}}
		s.DirToBankBufs[0].Push(0)

		require.Equal(t, pulled, bank.pullFromBuf(), "window %d", window)
	}
}

// TestIssueWindowStallsOnEvictionAcrossAddressSpaces covers a line that one
// address space is still evicting while another holds it with a reader. The
// eviction stalls the queue, as it does in FIFO order, even though the write
// also has a line hazard that a window could otherwise pass.
func TestIssueWindowStallsOnEvictionAcrossAddressSpaces(t *testing.T) {
	const reader, lineSize = 2, 64

	for _, c := range []struct {
		name     string
		evicting bool
		issued   bool
		waiting  []int
	}{
		{"line being evicted by another address space", true, false, []int{0, 1}},
		{"line hazard only", false, true, []int{0}},
	} {
		comp, _ := newRetryCache(t)
		comp.Spec.DirIssueWindow = 4
		s := &comp.State
		spec := comp.Spec

		for way, line := range []uint64{lineA, lineB} {
			setID := cache.DirectorySetID(line, lineSize, spec.NumSets)
			block := &s.DirectoryState.Sets[setID].Blocks[way]
			block.IsValid, block.Tag, block.PID = true, line, reader
		}
		setA := cache.DirectorySetID(lineA, lineSize, spec.NumSets)
		s.DirectoryState.Sets[setA].Blocks[0].ReadCount = 1
		if c.evicting {
			s.EvictingList[lineA] = true
		}

		s.Transactions = []transactionState{
			{HasWrite: true, WriteAddress: lineA, WritePID: reader, WriteData: make([]byte, lineSize)},
			{HasRead: true, ReadAddress: lineB, ReadPID: reader, ReadAccessByteSize: lineSize},
		}
		s.DirPostPipelineBuf.Push(0)
		s.DirPostPipelineBuf.Push(1)

		got := comp.Middlewares.Pipeline.dirStage.processTransaction()

		require.Equal(t, c.issued, got, c.name)
		require.Equal(t, c.waiting, s.DirPostPipelineBuf.Elements(), c.name)
	}
}

// TestZeroLatencyStagesAdmitTheirWidth checks that a queue capacity above the
// stage width adds storage, not bandwidth: a zero-latency directory or bank
// admits as many transactions per step or cycle as its pipeline would.
func TestZeroLatencyStagesAdmitTheirWidth(t *testing.T) {
	for _, latency := range []int{0, 1} {
		spec := arbSpec()
		spec.NumReqPerCycle = 4
		spec.DirectoryWidth, spec.BankWidth = 1, 2
		spec.DirLatency, spec.BankLatency = latency, latency
		spec.DirIssueQueueCapacity, spec.BankIssueQueueCapacity = 4, 8

		r := newArbRig(t, spec)
		s := &r.comp.State
		mw := r.comp.Middlewares.Pipeline
		s.Transactions = make([]transactionState, 4)
		for i := range s.Transactions {
			s.Transactions[i] = transactionState{
				HasRead: true, ReadAddress: lineA + uint64(i)*arbLine, Action: bankReadHit,
			}
			s.DirStageBuf.Push(i)
			s.DirToBankBufs[0].Push(i)
		}

		require.True(t, mw.dirStage.acceptNewTransaction(), "latency %d", latency)
		require.Equal(t, 3, s.DirStageBuf.Size(),
			"latency %d: a one-wide directory starts one lookup per step", latency)

		require.True(t, mw.bankStages[0].Tick(), "latency %d", latency)
		require.Equal(t, 2, s.DirToBankBufs[0].Size(),
			"latency %d: a two-wide bank takes two transactions per cycle", latency)
	}
}

func TestBankIssueWindowBoundsTheScan(t *testing.T) {
	for _, c := range []struct {
		window    int
		finalized bool
	}{
		{0, true},  // the whole queue, as before the setting existed
		{1, false}, // FIFO: the blocked head hides the eviction
		{2, true},
	} {
		comp, top := newRetryCache(t)
		comp.Spec.BankIssueWindow = c.window
		for top.Port.CanSend() {
			top.Port.Send(messaging.Msg{ID: comp.NewID(), Src: top.AsRemote(), Dst: "Source",
				Payload: memprotocol.WriteDoneRsp{}})
		}
		s := &comp.State
		s.Transactions = []transactionState{{Action: bankReadHit}, {Action: bankEvict}}
		s.BankPostPipelineBufs[0].Push(0)
		s.BankPostPipelineBufs[0].Push(1)
		s.BankInflightTransCounts[0] = 2
		s.BankDownwardInflightTransCounts[0] = 1

		got := comp.Middlewares.Pipeline.bankStages[0].finalizeTrans()

		require.Equal(t, c.finalized, got, "window %d", c.window)
		if c.finalized {
			require.Equal(t, []int{0}, s.BankPostPipelineBufs[0].Elements())
		} else {
			require.Equal(t, []int{0, 1}, s.BankPostPipelineBufs[0].Elements())
		}
	}
}

func TestArbitratedQueueCapacities(t *testing.T) {
	build := func(spec Spec) *Comp {
		sim := akitasim.MakeBuilder().Build()
		t.Cleanup(func() { require.NoError(t, sim.Terminate()) })

		return buildStageTestComp(sim, spec,
			Resources{Storage: mem.NewStorage(16 * mem.KB)}, makePorts(sim, "Cache", 1))
	}
	capacities := func(c *Comp) [4]int {
		s := &c.State

		return [4]int{
			s.DirStageBuf.Capacity(), s.DirPostPipelineBuf.Capacity(),
			s.DirToBankBufs[0].Capacity(), s.BankPostPipelineBufs[0].Capacity(),
		}
	}

	spec := stageTestSpec()
	spec.NumReqPerCycle, spec.DirectoryWidth, spec.BankWidth = 3, 5, 7
	require.Equal(t, [4]int{3, 5, 3, 7}, capacities(build(spec)), "sizes derive from the widths")

	spec.DirAdmitQueueCapacity, spec.DirIssueQueueCapacity = 11, 12
	spec.BankAdmitQueueCapacity, spec.BankIssueQueueCapacity = 13, 14
	c := build(spec)
	require.Equal(t, [4]int{11, 12, 13, 14}, capacities(c))
	require.Equal(t, 3, c.State.WriteBufferToBankBufs[0].Capacity(), "other queues keep their size")
	require.Equal(t, 3, c.State.MSHRStageBuf.Capacity())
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
		spec := stageTestSpec()
		modify(&spec)
		require.Error(t, validateSpec(spec), name)
	}

	spec := stageTestSpec()
	spec.DirIssueWindow, spec.DirIssueQueueCapacity = 64, 2
	require.NoError(t, validateSpec(spec), "a window deeper than its queue is allowed")
}
