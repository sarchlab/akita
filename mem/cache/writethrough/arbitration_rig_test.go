package writethrough

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem/memcontrolprotocol"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/hooking"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/stretchr/testify/require"
)

const arbLine = 64

// Lines used by the arbitration tests. With arbTagBanks, lineA, lineC and
// lineE use tag bank 0, and lineB and lineD use tag bank 1.
const (
	lineA uint64 = 0x1000
	lineB uint64 = 0x1040
	lineC uint64 = 0x1080
	lineD uint64 = 0x10C0
	lineE uint64 = 0x1100
	lineF uint64 = 0x1140
)

// arbSpec is a small cache that takes four requests per cycle, looks a line
// up in two cycles, and reads or writes a bank in twenty.
func arbSpec(policy WritePolicy) Spec {
	spec := DefaultSpec()
	spec.Bottom.Destinations = []messaging.RemotePort{"Lower"}
	spec.WritePolicy = policy
	spec.NumSets, spec.NumWays = 16, 4
	spec.NumMSHREntries = 8

	return spec
}

var arbPolicies = []WritePolicy{
	WritePolicyWriteAround, WritePolicyWriteEvict, WritePolicyWriteThrough,
}

// arbResult is the response to one labeled request.
type arbResult struct {
	cycle uint64
	data  []byte
}

// arbRig drives the cache with labeled requests and a lower memory that
// answers every fetch and write a fixed number of cycles later.
type arbRig struct {
	*sleepRig

	t          *testing.T
	lower      map[uint64][]byte
	labels     map[uint64]string
	ctrlCycles []uint64

	// lowerReads counts the fetches lower memory took, and lowerWrites maps
	// the address of a write to the cycle in which lower memory took it.
	lowerReads  int
	lowerWrites map[uint64]uint64
}

func newArbRig(t *testing.T, spec Spec) *arbRig {
	t.Helper()

	r := &arbRig{
		sleepRig:    newSleepRig(t, spec, 64),
		t:           t,
		lower:       map[uint64][]byte{},
		labels:      map[uint64]string{},
		lowerWrites: map[uint64]uint64{},
	}
	r.ctrl.AcceptHook(ctrlSendRecorder{r})

	return r
}

// ctrlSendRecorder records the cycle of every control response.
type ctrlSendRecorder struct{ r *arbRig }

func (c ctrlSendRecorder) Func(ctx hooking.HookCtx) {
	if ctx.Pos == messaging.HookPosPortMsgSend {
		r := c.r
		r.ctrlCycles = append(r.ctrlCycles, r.comp.Spec.Freq.Cycle(r.engine.CurrentTime()))
	}
}

// lowerValue is the byte that fills a line of lower memory before any write.
func lowerValue(addr uint64) byte {
	return byte(addr/arbLine) | 0x80
}

func (r *arbRig) lowerLine(addr uint64) []byte {
	addr -= addr % arbLine
	line, ok := r.lower[addr]
	if !ok {
		line = make([]byte, arbLine)
		for i := range line {
			line[i] = lowerValue(addr)
		}
		r.lower[addr] = line
	}

	return line
}

func (r *arbRig) request(cycle uint64, label string, payload any, bytes int) {
	r.at(cycle, func() {
		id := r.sim.NewID()
		r.labels[id] = label
		r.top.Deliver(messaging.Msg{
			ID: id, Src: "Agent", Dst: r.top.AsRemote(), TrafficBytes: bytes, Payload: payload,
		})
	})
}

// get reads the whole line at addr.
func (r *arbRig) get(cycle uint64, label string, addr uint64) {
	r.request(cycle, label, memprotocol.ReadReq{Address: addr, AccessByteSize: arbLine}, 12)
}

// put writes value to the whole line at addr.
func (r *arbRig) put(cycle uint64, label string, addr uint64, value byte) {
	r.putBytes(cycle, label, addr, value, arbLine)
}

// putBytes writes value to the first size bytes at addr.
func (r *arbRig) putBytes(cycle uint64, label string, addr uint64, value byte, size int) {
	data := make([]byte, size)
	for i := range data {
		data[i] = value
	}
	r.request(cycle, label, memprotocol.WriteReq{Address: addr, Data: data}, 12+size)
}

// invalidate asks the running cache to invalidate the line at addr.
func (r *arbRig) invalidate(cycle, addr uint64) {
	r.at(cycle, func() {
		r.ctrl.Deliver(messaging.Msg{
			ID: r.sim.NewID(), Src: "Ctrl", Dst: r.ctrl.AsRemote(),
			Payload: memcontrolprotocol.Req{
				Command: memcontrolprotocol.CmdInvalidate, Addresses: []uint64{addr},
			},
		})
	})
}

// serveLower lets lower memory take the requests of every cycle in
// [from, to) and answer each one delay cycles later.
func (r *arbRig) serveLower(from, to, delay uint64) {
	for cycle := from; cycle < to; cycle++ {
		r.at(cycle, func() { r.answerLower(cycle + delay) })
	}
}

func (r *arbRig) answerLower(at uint64) {
	bottom := r.bottom

	for {
		req, ok := bottom.RetrieveOutgoing()
		if !ok {
			return
		}

		var rsp any
		bytes := 4

		switch payload := req.Payload.(type) {
		case memprotocol.ReadReq:
			r.lowerReads++
			offset := payload.Address % arbLine
			line := r.lowerLine(payload.Address)
			data := append([]byte(nil), line[offset:offset+payload.AccessByteSize]...)
			rsp, bytes = memprotocol.DataReadyRsp{Data: data}, len(data)+4
		case memprotocol.WriteReq:
			r.lowerWrites[payload.Address] = r.comp.Spec.Freq.Cycle(r.engine.CurrentTime())
			offset := payload.Address % arbLine
			line := r.lowerLine(payload.Address)
			for i, b := range payload.Data {
				if payload.DirtyMask == nil || payload.DirtyMask[i] {
					line[offset+uint64(i)] = b
				}
			}
			rsp = memprotocol.WriteDoneRsp{}
		default:
			r.t.Fatalf("unexpected request to lower memory: %T", req.Payload)
		}

		r.at(at, func() {
			bottom.Deliver(messaging.Msg{
				ID: r.sim.NewID(), Src: "Lower", Dst: bottom.AsRemote(), RspTo: req.ID,
				TrafficBytes: bytes, Payload: rsp,
			})
		})
	}
}

// prime makes the given lines resident and idle before cycle 100.
func (r *arbRig) prime(lines ...uint64) {
	for i, line := range lines {
		r.get(uint64(1+i), "", line)
	}
	r.serveLower(0, 100, 5)
}

func (r *arbRig) run() {
	require.NoError(r.t, r.engine.Run())
}

// results returns the response of every labeled request, by label. Each
// request must have been answered exactly once.
func (r *arbRig) results() map[string]arbResult {
	out := map[string]arbResult{}
	labeled := 0
	for _, label := range r.labels {
		if label != "" {
			labeled++
		}
	}

	for _, cycle := range r.sends {
		rsp, ok := r.top.RetrieveOutgoing()
		require.True(r.t, ok)

		label := r.labels[rsp.RspTo]
		if label == "" {
			continue
		}

		require.NotContains(r.t, out, label, "a request must be answered once")

		res := arbResult{cycle: cycle}
		if ready, isRead := rsp.Payload.(memprotocol.DataReadyRsp); isRead {
			res.data = ready.Data
		}
		out[label] = res
	}

	require.Len(r.t, out, labeled, "every request must be answered")

	return out
}

// cycles returns only the response cycle of every labeled request.
func (r *arbRig) cycles() map[string]uint64 {
	out := map[string]uint64{}
	for label, res := range r.results() {
		out[label] = res.cycle
	}

	return out
}

func requireFilled(t *testing.T, data []byte, value byte) {
	t.Helper()
	require.NotEmpty(t, data)
	for _, b := range data {
		require.Equal(t, value, b)
	}
}
