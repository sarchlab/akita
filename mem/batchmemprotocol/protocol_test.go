package batchmemprotocol_test

import (
	"bytes"
	"encoding/json"
	"math"
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/mem/batchmemprotocol"
	"github.com/sarchlab/akita/v5/mem/memcontrolprotocol"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/messaging/direct"
	"github.com/sarchlab/akita/v5/sim/messaging/twowaybuffered"
	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

type endpoint string

func (o endpoint) Name() string                           { return string(o) }
func (endpoint) NotifyRecv(messaging.Port)                {}
func (endpoint) NotifyPortFree(messaging.Port)            {}
func (o endpoint) BindPort(name string, p messaging.Port) { p.BindOwner(o, o.Name()+"."+name) }

func link(t *testing.T) (*sim.Simulation, messaging.Port, messaging.Port) {
	t.Helper()
	s := sim.MakeBuilder().Build()
	t.Cleanup(func() { require.NoError(t, s.Terminate()) })
	conn := direct.NewConnection("Link", s, timing.GHz)
	build := func(owner endpoint) messaging.Port {
		p := twowaybuffered.MakeBuilder().WithSimulation(s).
			WithSpec(twowaybuffered.Spec{IncomingCapacity: 1, OutgoingCapacity: 2}).Build()
		owner.BindPort("Port", p)
		s.RegisterPort(p)
		conn.BindPort(p)
		return p
	}
	a, b := build("A"), build("B")
	require.NoError(t, s.Initialize())
	return s, a, b
}

func TestBatchesAcrossDirectLink(t *testing.T) {
	s, a, b := link(t)
	read := messaging.Msg{ID: s.NewID(), Src: a.AsRemote(), Dst: b.AsRemote(), TrafficBytes: 12,
		Payload: memprotocol.ReadReq{Address: 16, AccessByteSize: 4}}
	write := messaging.Msg{ID: s.NewID(), Src: read.Src, Dst: read.Dst, TrafficBytes: 14,
		Payload: memprotocol.WriteReq{Address: 32, Data: []byte{4, 5}}}
	secondRead := read
	secondRead.ID = s.NewID()
	first := batchmemprotocol.NewReadReq(s.NewID(), []messaging.Msg{read, secondRead})
	second := batchmemprotocol.NewWriteReq(s.NewID(), []messaging.Msg{write})
	require.Equal(t, 24, first.TrafficBytes)
	a.Send(first)
	a.Send(second)
	require.NoError(t, s.Engine().(*timing.SerialEngine).RunUntil(0))
	require.Equal(t, 1, b.IncomingBuf().Size())
	require.Equal(t, 1, a.OutgoingBuf().Size(), "the next envelope must wait intact")
	path := filepath.Join(t.TempDir(), "blocked.tar.gz")
	require.NoError(t, s.SaveCheckpoint(path))
	s, a, b = link(t)
	require.NoError(t, s.LoadCheckpoint(path))
	got, ok := b.RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, first, got)
	require.IsType(t, memprotocol.ReadReq{}, got.Payload.(batchmemprotocol.BatchReadReq).Members[0].Payload)
	rsp := messaging.Msg{ID: s.NewID(), Src: b.AsRemote(), Dst: a.AsRemote(),
		RspTo: read.ID, Payload: memprotocol.DataReadyRsp{Data: []byte{1}}}
	secondRsp := rsp
	secondRsp.ID, secondRsp.RspTo = s.NewID(), secondRead.ID
	grouped := batchmemprotocol.NewDataReadyRsp(s.NewID(), first.ID, []messaging.Msg{rsp, secondRsp})
	b.Send(grouped)
	require.NoError(t, s.Run())
	got, ok = b.RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, second, got)
	require.IsType(t, memprotocol.WriteReq{}, got.Payload.(batchmemprotocol.BatchWriteReq).Members[0].Payload)
	got, ok = a.RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, grouped, got)
	require.Zero(t, a.OutgoingBuf().Size())
	require.Zero(t, b.IncomingBuf().Size())
}

func TestConstructorRejectsInvalidMembers(t *testing.T) {
	first := messaging.Msg{ID: 1, Src: "A", Dst: "B", TrafficBytes: 12, Payload: memprotocol.ReadReq{}}
	second := first
	second.ID = 2
	require.Panics(t, func() { batchmemprotocol.NewReadReq(3, nil) })
	for _, change := range []func(*messaging.Msg){
		func(m *messaging.Msg) { m.Src = "other" },
		func(m *messaging.Msg) { m.Dst = "other" },
		func(m *messaging.Msg) { m.ID = 0 },
		func(m *messaging.Msg) { m.ID = 3 },
		func(m *messaging.Msg) { m.RspTo = 4 },
		func(m *messaging.Msg) { m.TrafficBytes = math.MaxInt },
		func(m *messaging.Msg) { m.Payload = memprotocol.WriteReq{} },
		func(m *messaging.Msg) { m.Payload = memprotocol.DataReadyRsp{} },
		func(m *messaging.Msg) { m.Payload = memcontrolprotocol.Req{Command: memcontrolprotocol.CmdDrain} },
	} {
		bad := second
		change(&bad)
		require.Panics(t, func() { batchmemprotocol.NewReadReq(3, []messaging.Msg{first, bad}) })
	}
	second.Payload = memprotocol.WriteReq{}
	require.Panics(t, func() { batchmemprotocol.NewWriteReq(3, []messaging.Msg{second, first}) })
	first.RspTo, second.RspTo = 10, 11
	first.Payload = memprotocol.WriteDoneRsp{}
	second.Payload = memprotocol.DataReadyRsp{}
	require.Panics(t, func() { batchmemprotocol.NewWriteDoneRsp(3, 0, []messaging.Msg{first}) })
	require.Panics(t, func() { batchmemprotocol.NewWriteDoneRsp(3, 4, []messaging.Msg{first, second}) })
	require.Panics(t, func() { batchmemprotocol.NewDataReadyRsp(3, 4, []messaging.Msg{second, first}) })
}

func TestTypedBatchCodecAndRoles(t *testing.T) {
	require.ElementsMatch(t, []any{batchmemprotocol.BatchReadReq{}, batchmemprotocol.BatchWriteReq{}},
		batchmemprotocol.Requester.Sends())
	require.ElementsMatch(t, []any{batchmemprotocol.BatchDataReadyRsp{}, batchmemprotocol.BatchWriteDoneRsp{}},
		batchmemprotocol.Responder.Sends())

	data := messaging.Msg{ID: 1, Src: "B", Dst: "A", RspTo: 17, TrafficBytes: 5,
		Payload: memprotocol.DataReadyRsp{Data: []byte{5}}}
	ack := messaging.Msg{ID: 2, Src: "B", Dst: "A", RspTo: 18, TrafficBytes: 4, Payload: memprotocol.WriteDoneRsp{}}
	for _, rsp := range []messaging.Msg{
		batchmemprotocol.NewDataReadyRsp(20, 10, []messaging.Msg{data}),
		batchmemprotocol.NewWriteDoneRsp(21, 11, []messaging.Msg{ack}),
	} {
		encoded, err := json.Marshal(rsp)
		require.NoError(t, err)
		var decoded messaging.Msg
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		require.Equal(t, rsp, decoded)
		switch batch := decoded.Payload.(type) {
		case batchmemprotocol.BatchDataReadyRsp:
			require.Equal(t, data, batch.Members[0].Message(decoded.Src, decoded.Dst))
		case batchmemprotocol.BatchWriteDoneRsp:
			require.Equal(t, ack, batch.Members[0].Message(decoded.Src, decoded.Dst))
			wrong := bytes.Replace(encoded, []byte("memprotocol.WriteDoneRsp"), []byte("memprotocol.DataReadyRsp"), 1)
			require.ErrorContains(t, json.Unmarshal(wrong, &decoded), "expected memprotocol.WriteDoneRsp")
		default:
			t.Fatalf("unexpected decoded response %T", batch)
		}
	}
}

func TestReadBatchDecodeRejectsWriteAmongReads(t *testing.T) {
	first := messaging.Msg{ID: 1, Src: "TA", Dst: "ROB.Top", TrafficBytes: 12,
		Payload: memprotocol.ReadReq{Address: 128, AccessByteSize: 4}}
	second := first
	second.ID = 2
	req := batchmemprotocol.NewReadReq(3, []messaging.Msg{first, second})
	data, err := json.Marshal(req)
	require.NoError(t, err)
	readTag := []byte("memprotocol.ReadReq")
	require.Equal(t, 2, bytes.Count(data, readTag))
	i := bytes.LastIndex(data, readTag)
	// Keep the outer BatchReadReq and first member intact. Only the second
	// member's scalar type tag changes.
	bad := string(data[:i]) + "memprotocol.WriteReq" + string(data[i+len(readTag):])
	var decoded messaging.Msg
	require.ErrorContains(t, json.Unmarshal([]byte(bad), &decoded),
		"decoded member memprotocol.WriteReq, expected memprotocol.ReadReq")
	require.Equal(t, messaging.Msg{}, decoded)
}
