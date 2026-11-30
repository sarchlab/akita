package writeback

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/queueing"
	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

var (
	orderedStalls = []queueing.PipelineStall{
		queueing.PipelineStallLastStageBlocking, queueing.PipelineStallGlobal,
	}
	allStalls = []queueing.PipelineStall{
		queueing.PipelineStallLaneIndependent,
		queueing.PipelineStallLastStageBlocking,
		queueing.PipelineStallGlobal,
	}
)

// backedUpDirectorySpec has a two-lane, two-stage directory pipeline in front
// of a two-entry directory output queue.
func backedUpDirectorySpec() Spec {
	spec := arbSpec()
	spec.DirectoryWidth = 2
	spec.DirLatency = 2

	return spec
}

// backUpDirectoryOutput fills the directory output queue behind a write to
// line C that waits for an outstanding read of C. It then sends a read of B
// at cycle 106, a write to A writeDelay cycles later, and a read of A
// readDelay cycles later.
//
// With independent lanes the read of A can leave the directory pipeline
// before the write in two ways. With delays of one and two, the write joins
// the lane of the read of B and the read of A takes the other lane. With
// delays of one and one, the write and the read start their lookups together
// behind the read of B: the write joins its lane, the read takes the other,
// and when the read of B leaves, the write cannot follow in the same step.
func backUpDirectoryOutput(r *arbRig, writeDelay, readDelay uint64) {
	r.prime(lineA, lineB, lineC, lineD)
	r.get(100, "readC", lineC)
	r.put(100, "writeC", lineC, 0x22)
	r.get(100, "readD", lineD)
	r.get(106, "readB", lineB)
	r.put(106+writeDelay, "writeA", lineA, 0x11)
	r.get(106+readDelay, "readA", lineA)
}

// requireBackedUp checks, at a cycle when the write to C still waits, that the
// directory output queue is full and the three later requests wait in front
// of it.
func requireBackedUp(t *testing.T, r *arbRig, name string) {
	t.Helper()

	r.at(114, func() {
		s := &r.comp.State
		require.Equal(t, s.DirPostPipelineBuf.Capacity(), s.DirPostPipelineBuf.Size(),
			"%s: output queue is full", name)
		require.Equal(t, 3, s.DirPipeline.Size()+s.DirStageBuf.Size(), "%s: three requests wait", name)
	})
}

// requireSplitLanes checks, at the same cycle, that the write to A waits in
// the lane of the read of B and that the read of A has the other lane to
// itself. That is the state in which independent lanes let the read leave
// first; last-stage blocking moves items inside their lanes in the same way.
func requireSplitLanes(t *testing.T, r *arbRig, name string) {
	t.Helper()

	r.at(114, func() {
		s := &r.comp.State
		lanes := map[string]int{}
		for _, stage := range s.DirPipeline.Stages() {
			trans := &s.Transactions[stage.Item]
			id := trans.ReadMeta.ID
			if trans.HasWrite {
				id = trans.WriteMeta.ID
			}
			lanes[r.labels[id]] = stage.Lane
		}
		require.Equal(t, map[string]int{"readB": 0, "writeA": 0, "readA": 1}, lanes, name)
	})
}

func TestOrderedDirectoryPipelineKeepsSameLineOrder(t *testing.T) {
	oneLookupPerCycle := cache.TagBanks{NumBanks: 1, PortsPerBank: 1}

	for _, stall := range orderedStalls {
		for name, c := range map[string]struct {
			writeDelay, readDelay uint64
			tagBanks              cache.TagBanks
			admitWindow           int
			// splitLanes marks the cases in which, with independent lanes,
			// the write shares a lane with the read of B and the read of A
			// has a lane of its own.
			splitLanes bool
		}{
			"lookups on successive cycles":                   {writeDelay: 1, readDelay: 2, splitLanes: true},
			"write and read together behind an older lookup": {writeDelay: 1, readDelay: 1, splitLanes: true},
			"burst spread by a one-port bank":                {tagBanks: oneLookupPerCycle},
			"successive cycles, one-port bank, admit window 4": {
				writeDelay: 1, readDelay: 2, tagBanks: oneLookupPerCycle, admitWindow: 4,
			},
			"arrivals in one cycle": {},
		} {
			name = string(stall) + ", " + name
			spec := backedUpDirectorySpec()
			spec.DirPipelineStall = stall
			spec.TagBanks = c.tagBanks
			spec.DirAdmitWindow = c.admitWindow

			r := newArbRig(t, spec)
			backUpDirectoryOutput(r, c.writeDelay, c.readDelay)
			requireBackedUp(t, r, name)
			if c.splitLanes && stall == queueing.PipelineStallLastStageBlocking {
				requireSplitLanes(t, r, name)
			}
			r.run()

			res := r.results()
			requireFilled(t, res["readA"].data, 0x11)
			requireFilled(t, res["readB"].data, lowerValue(lineB))
			requireFilled(t, res["readD"].data, lowerValue(lineD))
		}
	}
}

func TestPipelineStallSettings(t *testing.T) {
	for _, stall := range append([]queueing.PipelineStall{""}, allStalls...) {
		spec := arbSpec()
		spec.NumBanks = 2
		spec.DirPipelineStall, spec.BankPipelineStall = stall, stall
		require.NoError(t, validateSpec(spec), string(stall))

		c := &Comp{}
		c.Spec = spec
		c.State.Initialize(c)

		want := stall
		if want == "" {
			want = queueing.PipelineStallLaneIndependent
		}
		require.Equal(t, want, c.State.DirPipeline.Stall())
		for i := range c.State.BankPipelines {
			require.Equal(t, want, c.State.BankPipelines[i].Stall())
		}
	}

	// The two pipelines are configured separately.
	spec := arbSpec()
	spec.DirPipelineStall = queueing.PipelineStallGlobal
	spec.BankPipelineStall = queueing.PipelineStallLastStageBlocking
	c := &Comp{}
	c.Spec = spec
	c.State.Initialize(c)
	require.Equal(t, queueing.PipelineStallGlobal, c.State.DirPipeline.Stall())
	require.Equal(t, queueing.PipelineStallLastStageBlocking, c.State.BankPipelines[0].Stall())

	for name, modify := range map[string]func(*Spec){
		"DirPipelineStall":  func(s *Spec) { s.DirPipelineStall = "rigid" },
		"BankPipelineStall": func(s *Spec) { s.BankPipelineStall = "ordered" },
	} {
		spec := arbSpec()
		modify(&spec)
		require.ErrorContains(t, validateSpec(spec), name)
	}

	// A tag bank does not require an ordered directory pipeline.
	spec = arbSpec()
	spec.TagBanks = arbTagBanks()
	require.NoError(t, validateSpec(spec))
}

// TestPipelineStallsCompleteMixedWorkload runs hits, misses, same-line
// hazards, and evictions with every pair of pipeline stall behaviors. results
// fails unless every request is answered exactly once.
func TestPipelineStallsCompleteMixedWorkload(t *testing.T) {
	for _, dir := range allStalls {
		for _, bank := range allStalls {
			spec := arbSpec()
			spec.DirectoryWidth, spec.DirLatency = 2, 2
			spec.DirPipelineStall, spec.BankPipelineStall = dir, bank
			r := newArbRig(t, spec)
			mixedWorkload(r)
			r.run()

			res := r.results()
			requireFilled(t, res["r3"].data, 0x11)
			requireFilled(t, res["r7"].data, 0x33)
			requireFilled(t, res["r8"].data, 0x22)
		}
	}
}

// TestPipelineStallsKeepWriteBufferDraining runs the eviction-behind-fills
// sequence, which needs the bank to keep a way open for returning fills, with
// every pair of pipeline stall behaviors, for a one-stage bank and for a
// three-stage bank whose output window is spelled out as BankWidth.
func TestPipelineStallsKeepWriteBufferDraining(t *testing.T) {
	for _, bankLatency := range []int{1, 3} {
		for _, dir := range allStalls {
			for _, bank := range allStalls {
				spec := DefaultSpec()
				spec.Bottom.Destinations = []messaging.RemotePort{"Lower"}
				spec.NumSets, spec.NumWays, spec.NumBanks = 8, 2, 1
				spec.NumReqPerCycle, spec.DirectoryWidth, spec.BankWidth = 2, 2, 3
				spec.DirLatency, spec.BankLatency = 2, bankLatency
				spec.NumMSHREntries, spec.MaxInFlightFetches = 16, 16
				spec.MaxInFlightEvictions, spec.WriteBufferCapacity = 1, 1
				spec.DirPipelineStall, spec.BankPipelineStall = dir, bank
				if bankLatency > 1 {
					spec.BankIssueWindow = spec.BankWidth
				}

				run := runEvictionBehindFills(t, spec)
				name := fmt.Sprintf("bank latency %d, directory %s, bank %s", bankLatency, dir, bank)

				require.True(t, run.contended, "%s: an eviction must wait at the bank output before a fill", name)
				require.Equal(t, run.total, run.answered, "%s: every request must be answered", name)
				require.True(t, run.drained, "%s: the cache must drain", name)
			}
		}
	}
}

func TestPipelineStallSurvivesCheckpoint(t *testing.T) {
	for _, stall := range orderedStalls {
		path := filepath.Join(t.TempDir(), "ck.tar.gz")
		spec := backedUpDirectorySpec()
		spec.DirPipelineStall, spec.BankPipelineStall = stall, stall

		ref := newArbRig(t, spec)
		backUpDirectoryOutput(ref, 1, 2)
		stop := timing.VTimeInPicoSec(114) * spec.Freq.Period()
		require.NoError(t, ref.engine.RunUntil(stop))
		require.NotZero(t, ref.comp.State.DirPipeline.Size(), "%s: requests wait in the pipeline", stall)
		require.NoError(t, ref.sim.SaveCheckpoint(path))

		resumed := newArbRig(t, spec)
		require.NoError(t, resumed.sim.LoadCheckpoint(path))
		require.Equal(t, stall, resumed.comp.State.DirPipeline.Stall())
		require.Equal(t, stall, resumed.comp.State.BankPipelines[0].Stall())
		require.Equal(t, ref.comp.State.DirPipeline.Stages(), resumed.comp.State.DirPipeline.Stages())
		resumed.labels = ref.labels

		ref.ticks, ref.sends = nil, nil
		ref.run()
		resumed.run()

		require.NotEmpty(t, ref.sends, stall)
		require.Equal(t, ref.sends, resumed.sends, stall)
		require.Equal(t, ref.ticks, resumed.ticks, stall)
	}
}
