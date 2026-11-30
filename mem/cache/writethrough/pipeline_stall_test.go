package writethrough

import (
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/mem/cache"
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
func backedUpDirectorySpec(policy WritePolicy) Spec {
	spec := arbSpec(policy)
	spec.DirectoryWidth = 2

	return spec
}

// backUpDirectoryOutput fills the directory output queue behind a write to
// line C that waits for an outstanding read of C, then sends a read of B, a
// write to A, and a read of A, stagger cycles apart. With a stagger of one, or
// with a tag bank that starts one lookup per cycle, the write shares a
// pipeline lane with the read of B and the read of A has a lane of its own.
func backUpDirectoryOutput(r *arbRig, stagger uint64) {
	r.prime(lineA, lineB, lineC, lineD)
	r.get(100, "readC", lineC)
	r.put(100, "writeC", lineC, 0x22)
	r.get(100, "readD", lineD)
	r.get(106, "readB", lineB)
	r.put(106+stagger, "writeA", lineA, 0x11)
	r.get(106+2*stagger, "readA", lineA)
}

// requireBackedUp checks, at a cycle when the write to C still waits, that the
// directory output queue is full and the three later requests wait in front
// of it.
func requireBackedUp(t *testing.T, r *arbRig, name string) {
	t.Helper()

	r.at(114, func() {
		s := &r.comp.State
		require.Equal(t, s.DirPostBuf.Capacity(), s.DirPostBuf.Size(), "%s: output queue is full", name)
		require.Equal(t, 3, s.DirPipeline.Size()+s.DirBuf.Size(), "%s: three requests wait", name)
	})
}

func TestOrderedDirectoryPipelineKeepsSameLineOrder(t *testing.T) {
	for _, policy := range arbPolicies {
		for _, stall := range orderedStalls {
			for name, c := range map[string]struct {
				stagger  uint64
				tagBanks cache.TagBanks
			}{
				"arrivals on successive cycles":    {stagger: 1},
				"burst spread by a one-port bank":  {tagBanks: cache.TagBanks{NumBanks: 1, PortsPerBank: 1}},
				"both, with an admit window":       {stagger: 1, tagBanks: cache.TagBanks{NumBanks: 1, PortsPerBank: 1}},
				"arrivals in one cycle (unspread)": {},
			} {
				name = string(policy) + ", " + string(stall) + ", " + name
				spec := backedUpDirectorySpec(policy)
				spec.DirPipelineStall = stall
				spec.TagBanks = c.tagBanks
				if c.stagger == 1 && c.tagBanks.Enabled() {
					spec.DirAdmitWindow = 4
				}

				r := newArbRig(t, spec)
				backUpDirectoryOutput(r, c.stagger)
				r.serveLower(100, 400, 7)
				requireBackedUp(t, r, name)
				r.run()

				res := r.results()
				requireFilled(t, res["readA"].data, 0x11)
				requireFilled(t, res["readB"].data, lowerValue(lineB))
				requireFilled(t, res["readD"].data, lowerValue(lineD))
			}
		}
	}
}

func TestPipelineStallSettings(t *testing.T) {
	for _, stall := range append([]queueing.PipelineStall{""}, allStalls...) {
		spec := arbSpec(WritePolicyWriteAround)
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
	spec := arbSpec(WritePolicyWriteAround)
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
		spec := arbSpec(WritePolicyWriteAround)
		modify(&spec)
		require.ErrorContains(t, validateSpec(spec), name)
	}

	// A tag bank does not require an ordered directory pipeline.
	spec = arbSpec(WritePolicyWriteAround)
	spec.TagBanks = arbTagBanks()
	require.NoError(t, validateSpec(spec))
}

// TestPipelineStallsCompleteMixedWorkload runs hits, misses, same-line
// hazards, and write misses with every pair of pipeline stall behaviors.
// results fails unless every request is answered exactly once.
func TestPipelineStallsCompleteMixedWorkload(t *testing.T) {
	for _, policy := range arbPolicies {
		for _, dir := range allStalls {
			for _, bank := range allStalls {
				spec := arbSpec(policy)
				spec.DirectoryWidth, spec.BankWidth = 2, 2
				spec.DirPipelineStall, spec.BankPipelineStall = dir, bank
				r := newArbRig(t, spec)
				mixedWorkload(r)
				r.run()

				res := r.results()
				requireFilled(t, res["r3"].data, 0x11)
				requireFilled(t, res["r7"].data, 0x33)
				requireFilled(t, res["r8"].data, 0x22)
				requireFilled(t, res["r10"].data[:4], 0x44)
				requireFilled(t, res["r10"].data[4:], lowerValue(lineF))
			}
		}
	}
}

func TestPipelineStallSurvivesCheckpoint(t *testing.T) {
	for _, stall := range orderedStalls {
		path := filepath.Join(t.TempDir(), "ck.tar.gz")
		spec := backedUpDirectorySpec(WritePolicyWriteAround)
		spec.DirPipelineStall, spec.BankPipelineStall = stall, stall

		ref := newArbRig(t, spec)
		backUpDirectoryOutput(ref, 1)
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
		for addr, line := range ref.lower {
			resumed.lower[addr] = append([]byte(nil), line...)
		}

		ref.ticks, ref.sends = nil, nil
		for _, r := range []*arbRig{ref, resumed} {
			r.serveLower(115, 400, 7)
			r.run()
		}

		require.NotEmpty(t, ref.sends, stall)
		require.Equal(t, ref.sends, resumed.sends, stall)
		require.Equal(t, ref.ticks, resumed.ticks, stall)
	}
}
