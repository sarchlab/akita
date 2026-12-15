package tlb

import (
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/mem/memcontrolprotocol"
	"github.com/sarchlab/akita/v5/mem/vm"
	"github.com/sarchlab/akita/v5/mem/vm/addrtransprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

func TestMissTimingSpec(t *testing.T) {
	for _, set := range []func(*Spec){
		func(s *Spec) { s.LookupWidth = -1 },
		func(s *Spec) { s.LookupWidth = s.NumReqPerCycle + 1 },
		func(s *Spec) { s.MissIssueInterval = -1 },
		func(s *Spec) { s.ReplayLatency = -1 },
		func(s *Spec) { s.ReplayLatency = 1 },
	} {
		s := DefaultSpec()
		s.Bottom.Destinations = append(s.Bottom.Destinations, "Walker")
		require.NoError(t, validateSpec(s))
		set(&s)
		require.Error(t, validateSpec(s))
	}
}

func TestPendingReplayCheckpoint(t *testing.T) {
	rig := func() *sleepRig {
		return configuredSleepRig(t, 0, 8, func(s *Spec) {
			s.StallOnMSHRHit = true
			s.AllocateOnMiss = true
			s.MissIssueInterval = 5
			s.ReplayLatency = 8
			s.LookupWidth = 1
		})
	}
	r := rig()
	const a, b, hit = 0x3000, 0x4000, 0x1000
	for _, v := range []uint64{a, b, a, hit} {
		r.translate(5, v)
	}
	// First admission at cycle 6. Two misses can issue at 7 and 12.
	var first, second uint64
	for _, cy := range []uint64{7, 11, 12} {
		r.at(cy, func() {
			m, ok := r.comp.Ports.Bottom.RetrieveOutgoing()
			if cy == 11 {
				require.False(t, ok)
				return
			}
			require.True(t, ok)
			if cy == 7 {
				first = m.ID
				require.Equal(t, uint64(a), m.Payload.(addrtransprotocol.Req).VAddr)
			} else {
				second = m.ID
				require.Equal(t, uint64(b), m.Payload.(addrtransprotocol.Req).VAddr)
			}
		})
	}
	r.at(20, func() { deliverBottomRsp(r.comp, first, a) })
	r.at(22, func() { deliverBottomRsp(r.comp, second, b) })
	stop := timing.VTimeInPicoSec(26) * r.comp.Spec.Freq.Period()
	require.NoError(t, r.engine.RunUntil(stop))
	require.Equal(t, []uint64{22, 24}, r.sends)
	require.Equal(t, timing.VTimeInPicoSec(29)*r.comp.Spec.Freq.Period(), r.comp.State.ReplayAt)
	path := filepath.Join(t.TempDir(), "replay.tar.gz")
	require.NoError(t, r.sim.SaveCheckpoint(path))
	resumed := rig()
	require.NoError(t, resumed.sim.LoadCheckpoint(path))
	r.sends = nil
	require.NoError(t, r.engine.Run())
	require.NoError(t, resumed.engine.Run())
	require.Equal(t, []uint64{29, 30}, r.sends)
	require.Equal(t, r.sends, resumed.sends)
}

func TestMissReservationSurvivesReorderedFills(t *testing.T) {
	r := configuredSleepRig(t, 1, 8, func(s *Spec) { s.NumWays = 2; s.AllocateOnMiss = true })
	// The initially resident pages are 1 and 2. Page 3 evicts 1 on issue,
	// so the following access to 1 must miss despite both fills being pending.
	const a, b, c = 0x3000, 0x1000, 0x4000
	r.translate(5, a)
	r.translate(5, b)
	r.at(12, func() {
		first, ok := r.comp.Ports.Bottom.RetrieveOutgoing()
		require.True(t, ok)
		second, ok := r.comp.Ports.Bottom.RetrieveOutgoing()
		require.True(t, ok)
		deliverBottomRsp(r.comp, second.ID, b)
		deliverBottomRsp(r.comp, first.ID, a)
	})
	r.translate(20, c)
	require.NoError(t, r.engine.Run())
	// B was allocated last, even though A returned last.
	_, _, found := setLookup(&r.comp.State.Sets[0], 1, a)
	require.False(t, found)
	_, p, found := setLookup(&r.comp.State.Sets[0], 1, b)
	require.True(t, found && p.Valid)
	_, p, found = setLookup(&r.comp.State.Sets[0], 1, c)
	require.True(t, found && !p.Valid)
}

func TestDisplacedReservationRepliesWithoutOverwritingNewerMapping(t *testing.T) {
	r := configuredSleepRig(t, 1, 8, func(s *Spec) { s.NumWays = 2; s.AllocateOnMiss = true })
	for _, v := range []uint64{0x3000, 0x4000, 0x5000} {
		r.translate(5, v)
	}
	r.at(12, func() {
		ids := make([]uint64, 0, 3)
		for range 3 {
			m, ok := r.comp.Ports.Bottom.RetrieveOutgoing()
			require.True(t, ok)
			ids = append(ids, m.ID)
		}
		deliverBottomRsp(r.comp, ids[2], 0x5000)
		deliverBottomRsp(r.comp, ids[1], 0x4000)
		deliverBottomRsp(r.comp, ids[0], 0x3000)
	})
	require.NoError(t, r.engine.Run())
	require.Len(t, r.sends, 3)
	_, _, found := setLookup(&r.comp.State.Sets[0], 1, 0x3000)
	require.False(t, found)
	_, p, found := setLookup(&r.comp.State.Sets[0], 1, 0x5000)
	require.True(t, found && p.Valid)
}

func TestResetForgetsIssueAndReplayTimers(t *testing.T) {
	r := configuredSleepRig(t, 0, 8, func(s *Spec) {
		s.AllocateOnMiss = true
		s.MissIssueInterval = 60
		s.ReplayLatency = 8
		s.StallOnMSHRHit = true
	})
	r.translate(5, 0x3000)
	r.translate(5, 0x3000)
	r.command(10, memcontrolprotocol.CmdReset)
	require.NoError(t, r.engine.Run())
	require.Zero(t, r.comp.State.NextMiss)
	require.Zero(t, r.comp.State.ReplayAt)
	require.False(t, r.comp.State.WaitingForFill)
	require.Empty(t, r.comp.State.MSHREntries)
}

func TestFaultedReservationRetriesAsMiss(t *testing.T) {
	r := configuredSleepRig(t, 1, 8, func(s *Spec) {
		s.AllocateOnMiss = true
		s.StallOnMSHRHit = true
		s.ReplayLatency = 2
	})
	const addr = 0x3000
	r.translate(5, addr)
	r.translate(5, addr)
	r.at(15, func() {
		fetch, ok := r.comp.Ports.Bottom.RetrieveOutgoing()
		require.True(t, ok)
		r.comp.Ports.Bottom.Deliver(messaging.Msg{
			ID: r.comp.NewID(), Src: fetch.Dst, Dst: fetch.Src, RspTo: fetch.ID,
			Payload: addrtransprotocol.Rsp{Page: vm.Page{PID: 1, VAddr: addr}, Fault: true},
		})
	})
	r.at(25, func() {
		_, page, found := setLookup(&r.comp.State.Sets[0], 1, addr)
		require.True(t, found)
		require.False(t, page.Valid)
		retry, ok := r.comp.Ports.Bottom.RetrieveOutgoing()
		require.True(t, ok)
		deliverBottomRsp(r.comp, retry.ID, addr)
	})
	require.NoError(t, r.engine.Run())
	require.Len(t, r.sends, 2)
	for _, fault := range []bool{true, false} {
		reply, ok := r.top.RetrieveOutgoing()
		require.True(t, ok)
		require.Equal(t, fault, reply.Payload.(addrtransprotocol.Rsp).Fault)
	}
	_, page, found := setLookup(&r.comp.State.Sets[0], 1, addr)
	require.True(t, found && page.Valid)
}
