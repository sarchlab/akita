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
