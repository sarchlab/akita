package writeback

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sarchlab/akita/v5/mem"
	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/mem/memcontrolprotocol"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	akitasim "github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/queueing"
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
// arbitration settings, and one that spells out FIFO order, the width-derived
// queue sizes, and lane-independent pipelines, both respond in the cycles the
// cache responded in before the settings existed.
func TestArbitrationDefaultsKeepTiming(t *testing.T) {
	// Recorded with this workload on the cache before arbitration windows.
	before := map[string]uint64{
		"r0": 124, "w1": 146, "r2": 146, "r3": 168, "w4": 168,
		"r5": 178, "w6": 168, "r7": 190, "r8": 190,
	}
	const ticksBefore = 44

	// BankIssueWindow stays zero: the bank output has always looked at its
	// whole queue, and a positive window must be at least BankWidth.
	explicit := arbSpec()
	explicit.DirAdmitWindow, explicit.DirIssueWindow, explicit.BankAdmitWindow = 1, 1, 1
	explicit.DirAdmitQueueCapacity = explicit.NumReqPerCycle
	explicit.DirIssueQueueCapacity = explicit.DirectoryWidth
	explicit.BankAdmitQueueCapacity = explicit.NumReqPerCycle
	explicit.BankIssueQueueCapacity = explicit.BankWidth
	explicit.DirPipelineStall = queueing.PipelineStallLaneIndependent
	explicit.BankPipelineStall = queueing.PipelineStallLaneIndependent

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

	served := map[string]bool{}
	for _, msgID := range rec.requests {
		served[r.labels[msgID]] = true
	}
	require.Equal(t, map[string]bool{"a": true, "b": true, "c": true, "e": true}, served,
		"every request has a req_in task")
	require.Equal(t, map[string]int{"c": 1, "e": 1}, rec.waitsByLabel(t, r.labels),
		"C and E were refused a port and report it once; A got one, and B only queued behind them")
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

// TestBankIssueWindowBoundsTheScan fills the front of an eight-entry bank
// output with read hits that wait for the Top port, and puts an eviction that
// could proceed behind them.
func TestBankIssueWindowBoundsTheScan(t *testing.T) {
	for _, c := range []struct {
		window    int
		finalized bool
	}{
		{0, true},  // the whole queue, as before the setting existed
		{4, false}, // BankWidth entries: the eviction is the fifth
		{5, true},
		{8, true},
	} {
		sim := akitasim.MakeBuilder().Build()
		t.Cleanup(func() { require.NoError(t, sim.Terminate()) })

		spec := stageTestSpec()
		spec.BankIssueQueueCapacity = 8
		spec.BankIssueWindow = c.window
		comp := buildStageTestComp(sim, spec,
			Resources{Storage: mem.NewStorage(16 * mem.KB)}, makePorts(sim, "Cache", 1))
		top := comp.Ports.Top
		for top.CanSend() {
			top.Send(messaging.Msg{ID: comp.NewID(), Src: top.AsRemote(), Dst: "Source",
				Payload: memprotocol.WriteDoneRsp{}})
		}

		s := &comp.State
		s.Transactions = []transactionState{
			{Action: bankReadHit}, {Action: bankReadHit}, {Action: bankReadHit},
			{Action: bankReadHit}, {Action: bankEvict},
		}
		for idx := range s.Transactions {
			s.BankPostPipelineBufs[0].Push(idx)
		}
		s.BankInflightTransCounts[0] = len(s.Transactions)
		s.BankDownwardInflightTransCounts[0] = 1

		got := comp.Middlewares.Pipeline.bankStages[0].finalizeTrans()

		require.Equal(t, c.finalized, got, "window %d", c.window)
		if c.finalized {
			require.Equal(t, []int{0, 1, 2, 3}, s.BankPostPipelineBufs[0].Elements(), "window %d", c.window)
		} else {
			require.Equal(t, []int{0, 1, 2, 3, 4}, s.BankPostPipelineBufs[0].Elements(), "window %d", c.window)
		}
	}
}

// TestBankOutputNarrowerThanBankWidthIsRejected checks the lower bound that
// keeps the write buffer draining: a bank output window or queue that the up
// to BankWidth-1 evictions in flight could fill is not a valid configuration.
func TestBankOutputNarrowerThanBankWidthIsRejected(t *testing.T) {
	for _, width := range []int{2, 4} {
		for value := 0; value <= width+2; value++ {
			for name, set := range map[string]func(*Spec){
				"BankIssueWindow":        func(s *Spec) { s.BankIssueWindow = value },
				"BankIssueQueueCapacity": func(s *Spec) { s.BankIssueQueueCapacity = value },
			} {
				spec := stageTestSpec()
				spec.BankWidth = width
				set(&spec)
				err := validateSpec(spec)

				if value == 0 || value >= width {
					require.NoError(t, err, "%s %d with BankWidth %d", name, value, width)
					continue
				}

				require.ErrorContains(t, err, name, "%d with BankWidth %d", value, width)
				require.ErrorContains(t, err, "the write buffer cannot drain")
			}
		}
	}
}

// TestBankOutputSettingsKeepWriteBufferDraining runs the sequence that
// deadlocks a bank output narrower than BankWidth, with the settings that
// validation accepts. One dirty line per set is followed by a fetch into the
// other way of every set, and then by misses that must evict the dirty lines.
// The single-entry write buffer holds the evictions back, so one of them waits
// at the bank output when the fetched lines all return. Every request must
// still be answered, and the cache must drain.
func TestBankOutputSettingsKeepWriteBufferDraining(t *testing.T) {
	for name, modify := range map[string]func(*Spec){
		"default":                            func(*Spec) {},
		"window = BankWidth":                 func(s *Spec) { s.BankIssueWindow = s.BankWidth },
		"capacity = BankWidth":               func(s *Spec) { s.BankIssueQueueCapacity = s.BankWidth },
		"window = BankWidth, capacity = 8":   func(s *Spec) { s.BankIssueWindow, s.BankIssueQueueCapacity = s.BankWidth, 8 },
		"window = 8, capacity = 8":           func(s *Spec) { s.BankIssueWindow, s.BankIssueQueueCapacity = 8, 8 },
		"window = BankWidth, admit window 4": func(s *Spec) { s.BankIssueWindow, s.BankAdmitWindow = s.BankWidth, 4 },
	} {
		spec := DefaultSpec()
		spec.Bottom.Destinations = []messaging.RemotePort{"Lower"}
		spec.NumSets, spec.NumWays, spec.NumBanks = 8, 2, 1
		spec.NumReqPerCycle, spec.DirectoryWidth, spec.BankWidth = 2, 2, 3
		spec.DirLatency, spec.BankLatency = 2, 1
		spec.NumMSHREntries, spec.MaxInFlightFetches = 16, 16
		spec.MaxInFlightEvictions, spec.WriteBufferCapacity = 1, 1
		modify(&spec)

		run := runEvictionBehindFills(t, spec)

		require.Equal(t, run.total, run.answered, "%s: every request must be answered", name)
		require.True(t, run.drained, "%s: the cache must drain", name)
		require.True(t, run.contended, "%s: an eviction must wait at the bank output before a fill", name)
	}
}

// evictionRun is the outcome of runEvictionBehindFills.
type evictionRun struct {
	// answered and total count the requests answered and sent.
	answered, total int
	// drained reports that a Drain sent after the last answer was
	// acknowledged.
	drained bool
	// contended reports that, at the end of some cycle, an eviction at the
	// bank output had no room in the write buffer while a fetched line was
	// behind it in the bank or waited to enter the bank.
	contended bool
}

// runEvictionBehindFills drives the workload of
// TestBankOutputSettingsKeepWriteBufferDraining. Lower memory answers every
// request 80 cycles later, in order, and waits when the Bottom port is full.
func runEvictionBehindFills(t *testing.T, spec Spec) evictionRun {
	t.Helper()

	var run evictionRun

	const horizon, lowerDelay = 1500, 80
	r := newArbRig(t, spec)

	// Three lines for every set.
	lines := make([][]uint64, spec.NumSets)
	for addr, missing := lineA, spec.NumSets; missing > 0; addr += arbLine {
		set := cache.DirectorySetID(addr, arbLine, spec.NumSets)
		if len(lines[set]) == 3 {
			continue
		}
		if lines[set] = append(lines[set], addr); len(lines[set]) == 3 {
			missing--
		}
	}

	send := func(cycle uint64, write bool, addr uint64) {
		run.total++
		if write {
			r.put(cycle, "", addr, byte(run.total))
		} else {
			r.get(cycle, "", addr)
		}
	}
	for set := range spec.NumSets { // one dirty line per set
		send(uint64(1+set), true, lines[set][0])
	}
	for set := range spec.NumSets { // a fetch into the other way of every set
		send(uint64(100+set/2), false, lines[set][1])
	}
	for i := range 6 { // misses that must evict the dirty lines
		send(uint64(110+i/2), i%2 == 0, lines[i][2])
	}

	type lowerRsp struct {
		due uint64
		msg messaging.Msg
	}
	var lowerQueue []lowerRsp
	bottom := r.comp.Ports.Bottom
	drainSent := false

	step := func(cycle uint64) {
		for {
			if _, ok := r.top.RetrieveOutgoing(); !ok {
				break
			}
			run.answered++
		}
		if _, ok := r.ctrl.RetrieveOutgoing(); ok {
			run.drained = true
		}
		run.contended = run.contended || evictionWaitsBeforeFill(&r.comp.State)
		if run.answered == run.total && !drainSent {
			drainSent = true
			r.ctrl.Deliver(messaging.Msg{ID: r.sim.NewID(), Src: "Ctrl", Dst: r.ctrl.AsRemote(),
				Payload: memcontrolprotocol.Req{Command: memcontrolprotocol.CmdDrain}})
		}

		for {
			req, ok := bottom.RetrieveOutgoing()
			if !ok {
				break
			}
			var rsp any = memprotocol.WriteDoneRsp{}
			if read, isRead := req.Payload.(memprotocol.ReadReq); isRead {
				rsp = memprotocol.DataReadyRsp{Data: append([]byte(nil), r.lowerLine(read.Address)...)}
			}
			lowerQueue = append(lowerQueue, lowerRsp{due: cycle + lowerDelay, msg: messaging.Msg{
				ID: r.sim.NewID(), Src: "Lower", Dst: bottom.AsRemote(), RspTo: req.ID, Payload: rsp}})
		}
		in := bottom.IncomingBuf()
		for len(lowerQueue) > 0 && lowerQueue[0].due <= cycle && in.Size() < in.Capacity() {
			bottom.Deliver(lowerQueue[0].msg)
			lowerQueue = lowerQueue[1:]
		}
	}
	for cycle := uint64(1); cycle < horizon; cycle++ {
		r.at(cycle, func() { step(cycle) })
	}
	r.run()

	return run
}

// evictionWaitsBeforeFill reports whether bank 0 holds an eviction at its
// output that has no room in the write buffer, together with a fetched line
// that is in the bank or waits to enter it.
func evictionWaitsBeforeFill(s *state) bool {
	has := func(indices []int, actions ...action) bool {
		return slices.ContainsFunc(indices, func(idx int) bool {
			return slices.Contains(actions, s.Transactions[idx].Action)
		})
	}

	inBank := s.BankPostPipelineBufs[0].Elements()
	for _, stage := range s.BankPipelines[0].Stages() {
		inBank = append(inBank, stage.Item)
	}
	inBank = append(inBank, s.WriteBufferToBankBufs[0].Elements()...)

	return !s.WriteBufferBuf.CanPush() &&
		has(s.BankPostPipelineBufs[0].Elements(), bankEvict, bankEvictAndFetch, bankEvictAndWrite) &&
		has(inBank, bankWriteFetched)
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

func TestSliceLocalFillAndInvalidate(t *testing.T) {
	for _, mapping := range []cache.SetMapping{cache.SetMappingModulo, cache.SetMappingXOR} {
		t.Run(string(mapping), func(t *testing.T) { testSliceLocalFillAndInvalidate(t, mapping) })
	}
}

func testSliceLocalFillAndInvalidate(t *testing.T, mapping cache.SetMapping) {
	t.Helper()
	spec := arbSpec()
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
	spec := arbSpec()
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
	r.request(160, "partial miss", memprotocol.WriteReq{Address: partial, Data: []byte{0x33}}, 5)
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
			require.Equal(t, 1, copies)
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
	spec := arbSpec()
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
