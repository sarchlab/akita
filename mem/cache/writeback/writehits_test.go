package writeback

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/sarchlab/akita/v5/mem/memcontrolprotocol"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/stretchr/testify/require"
)

func TestSameLineWriteHitInterval(t *testing.T) {
	for _, interval := range []int{0, 1, 2, 30} {
		spec := arbSpec()
		spec.SameLineWriteHitInterval = interval
		spec.DirIssueWindow = 4
		r := newArbRig(t, spec)
		r.prime(lineA, lineB)
		r.put(100, "first", lineA, 1)
		r.put(100, "second", lineA, 2)
		r.put(100, "independent", lineB, 3)
		r.get(100, "read", lineA)
		r.put(100, "third", lineA, 4)
		r.get(100, "last", lineA)
		r.run()
		got := r.results()
		require.Equal(t, got["first"].cycle, got["independent"].cycle)
		gap := interval
		if gap == 0 {
			gap = spec.BankLatency + 2
		}
		require.Equal(t, uint64(gap), got["second"].cycle-got["first"].cycle, "interval %d", interval)
		require.Equal(t, byte(2), got["read"].data[0])
		require.Equal(t, byte(4), got["last"].data[0])
		require.Less(t, got["read"].cycle, got["third"].cycle)
	}
}

func TestWriteHitsKeepDirectoryOrderUnderPressure(t *testing.T) {
	spec := backedUpDirectorySpec()
	spec.SameLineWriteHitInterval = 1
	r := newArbRig(t, spec)
	backUpDirectoryOutput(r, 1, 2)
	requireBackedUp(t, r, "enabled")
	requireSplitLanes(t, r, "enabled")
	r.run()
	got := r.results()
	require.Less(t, got["writeA"].cycle, got["readA"].cycle)
	require.Equal(t, byte(0x11), got["readA"].data[0])
}

func TestPipelinedWritesPreserveIndependentReadTiming(t *testing.T) {
	run := func(interval int) map[string]uint64 {
		spec := backedUpDirectorySpec()
		spec.SameLineWriteHitInterval = interval
		r := newArbRig(t, spec)
		r.prime(lineA, lineB, lineC, lineD)
		r.get(100, "readC", lineC)
		r.put(100, "writeC", lineC, 0x22)
		r.get(100, "readD", lineD)
		r.get(106, "readB", lineB)
		r.get(107, "olderA", lineA)
		r.get(108, "youngerA", lineA)
		requireBackedUp(t, r, "read-read")
		r.run()
		return r.cycles()
	}
	baseline := run(0)
	require.Less(t, baseline["youngerA"], baseline["olderA"])
	require.Equal(t, baseline, run(1), "independent reads retain their original issue timing")
}

func TestWriteHitsKeepBankOrderUnderPressure(t *testing.T) {
	spec := arbSpec()
	spec.NumBanks, spec.BankWidth, spec.BankLatency = 1, 2, 2
	spec.SameLineWriteHitInterval = 1
	r := newSleepRig(t, spec, 2)
	r.write(1, lineA, 0)
	r.write(1, lineE, 7) // The two ACKs block Top.
	r.write(25, lineB, 4)
	r.write(25, lineC, 5) // Fill the bank output queue.
	r.write(50, lineD, 6)
	r.write(51, lineA, 1) // Behind D in lane 0.
	r.write(52, lineA, 2) // Ready in lane 1 before the preceding A.
	r.at(70, func() {
		s := &r.comp.State
		require.Equal(t, 2, s.BankPostPipelineBufs[0].Size())
		lanes := map[byte]int{}
		for _, stage := range s.BankPipelines[0].Stages() {
			lanes[s.Transactions[stage.Item].WriteData[0]] = stage.Lane
		}
		require.Equal(t, map[byte]int{6: 0, 1: 0, 2: 1}, lanes)
	})
	var ids []uint64
	// Release two output slots together so D and a ready head in another
	// lane can drain before D's lane advances again.
	for n := range 7 {
		r.at(uint64(80+3*(n/2)), func() {
			msg, ok := r.top.RetrieveOutgoing()
			require.True(t, ok)
			ids = append(ids, msg.RspTo)
		})
	}
	require.NoError(t, r.engine.Run())
	require.Less(t, ids[5], ids[6], "the older A write must receive its ACK first")
	set, way, found := spec.SetIndexing.Lookup(&r.comp.State.DirectoryState, spec.NumSets, arbLine, 0, lineA)
	require.True(t, found)
	block := r.comp.State.DirectoryState.Sets[set].Blocks[way]
	require.Equal(t, byte(2), r.comp.Resources.Storage.Read(block.CacheAddress, 1)[0])
}

func TestWriteMissRetainsExclusiveOwnership(t *testing.T) {
	spec := arbSpec()
	spec.SameLineWriteHitInterval = 1
	r := newArbRig(t, spec)
	r.put(1, "allocate", lineA, 1)
	r.put(1, "hit0", lineA, 2)
	r.put(1, "hit1", lineA, 3)
	r.get(1, "read", lineA)
	r.run()
	got := r.results()
	require.Equal(t, uint64(spec.BankLatency+2), got["hit0"].cycle-got["allocate"].cycle)
	require.Equal(t, got["hit0"].cycle+1, got["hit1"].cycle)
	require.Equal(t, byte(3), got["read"].data[0])
}

func TestOverlapMaskedWritesAndFlush(t *testing.T) {
	spec := arbSpec()
	spec.SameLineWriteHitInterval = 1
	r := newArbRig(t, spec)
	r.prime(lineA)
	r.serveLower(100, 300, 5)
	r.request(100, "w0", memprotocol.WriteReq{Address: lineA, Data: []byte{1, 2, 3}}, 15)
	r.request(100, "w1", memprotocol.WriteReq{
		Address: lineA, Data: []byte{4, 5, 6}, DirtyMask: []bool{false, true, false},
	}, 15)
	r.put(100, "independent", lineB, 7)
	r.request(100, "w2", memprotocol.WriteReq{Address: lineA + 3, Data: []byte{8}}, 13)
	r.at(110, func() {
		r.ctrl.Deliver(messaging.Msg{
			ID: r.sim.NewID(), Src: "Ctrl", Dst: r.ctrl.AsRemote(),
			Payload: memcontrolprotocol.Req{Command: memcontrolprotocol.CmdFlush, Addresses: []uint64{lineA}},
		})
	})
	r.run()
	got := r.results()
	require.Equal(t, got["w0"].cycle+1, got["w1"].cycle)
	require.Less(t, got["w1"].cycle, got["w2"].cycle)
	require.Equal(t, []byte{1, 5, 3, 8}, r.lowerLine(lineA)[:4])
	require.Len(t, r.ctrlCycles, 1)
	require.Greater(t, r.ctrlCycles[0], got["w2"].cycle)
}

func TestWriteHitsHoldWayUntilLastAck(t *testing.T) {
	spec := arbSpec()
	spec.NumWays, spec.NumSets = 1, 1
	spec.SameLineWriteHitInterval = 2
	spec.DirIssueWindow = 4
	r := newArbRig(t, spec)
	r.prime(lineA)
	r.serveLower(100, 300, 5)
	r.put(100, "first", lineA, 1)
	r.put(100, "second", lineA, 2)
	r.get(100, "replacement", lineB)
	r.run()
	got := r.results()
	require.Equal(t, got["first"].cycle+2, got["second"].cycle)
	require.Less(t, got["second"].cycle, got["replacement"].cycle)
	require.Equal(t, byte(2), r.lowerLine(lineA)[0])
}

func TestWriteHitsCheckpointUnderResponseBackpressure(t *testing.T) {
	spec := arbSpec()
	spec.SameLineWriteHitInterval = 2
	r := newSleepRig(t, spec, 1)
	// Allocate the line with a full-line store; its ACK keeps Top full.
	r.write(1, lineA, 0)
	for i := range 3 {
		r.write(uint64(40+i), lineA, byte(i+1))
	}
	require.NoError(t, r.engine.Run())
	require.Len(t, r.sends, 1)
	set, way, found := spec.SetIndexing.Lookup(&r.comp.State.DirectoryState, spec.NumSets, arbLine, 0, lineA)
	require.True(t, found)
	slot := set*spec.NumWays + way
	require.Equal(t, 3, r.comp.State.WriteHits[slot].Pending)
	path := filepath.Join(t.TempDir(), "checkpoint.tar.gz")
	require.NoError(t, r.sim.SaveCheckpoint(path))
	resumed := newSleepRig(t, spec, 1)
	require.NoError(t, resumed.sim.LoadCheckpoint(path))
	require.Equal(t, r.comp.State.WriteHits, resumed.comp.State.WriteHits)
	r.sends = nil
	replies := make([][]uint64, 0, 2)
	for _, rig := range []*sleepRig{r, resumed} {
		var ids []uint64
		for n := range 4 {
			rig.at(uint64(150+3*n), func() {
				msg, ok := rig.top.RetrieveOutgoing()
				require.True(t, ok)
				ids = append(ids, msg.RspTo)
			})
		}
		require.NoError(t, rig.engine.Run())
		require.True(t, slices.IsSorted(ids))
		replies = append(replies, ids)
		require.Zero(t, rig.comp.State.WriteHits[slot].Pending)
		block := rig.comp.State.DirectoryState.Sets[set].Blocks[way]
		require.False(t, block.IsLocked)
		require.Equal(t, byte(3), rig.comp.Resources.Storage.Read(block.CacheAddress, 1)[0])
	}
	require.Equal(t, replies[0], replies[1])
	require.Equal(t, r.sends, resumed.sends)
}
