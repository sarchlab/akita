package batchprotocol_test

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/messaging/batchprotocol"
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
	members := []messaging.Msg{read, write}
	first := batchprotocol.New(s.NewID(), members)
	require.Equal(t, 26, first.TrafficBytes)
	read.ID = s.NewID()
	members[0] = read // A sender can reuse the input slice to construct the next batch.
	second := batchprotocol.New(s.NewID(), members[:1])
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
	require.NotEqual(t, read.ID, first.Payload.(batchprotocol.BatchMessage).Members[0].ID)
	rsp := messaging.Msg{ID: s.NewID(), Src: b.AsRemote(), Dst: a.AsRemote(),
		RspTo: first.Payload.(batchprotocol.BatchMessage).Members[0].ID, Payload: memprotocol.DataReadyRsp{Data: []byte{1}}}
	b.Send(rsp)
	require.NoError(t, s.Run())
	got, ok = b.RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, second, got)
	got, ok = a.RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, rsp, got)
	require.Zero(t, a.OutgoingBuf().Size())
	require.Zero(t, b.IncomingBuf().Size())
}

func TestBatchMetadata(t *testing.T) {
	first := messaging.Msg{ID: 1, Src: "B", Dst: "A", RspTo: 10, TrafficBytes: 4}
	second := messaging.Msg{ID: 2, Src: "B", Dst: "A", RspTo: 11, TrafficBytes: 8}
	envelope := batchprotocol.New(3, []messaging.Msg{first, second})
	require.Equal(t, first.Src, envelope.Src)
	require.Equal(t, first.Dst, envelope.Dst)
	require.Equal(t, first.RspTo, envelope.RspTo)
	require.Equal(t, 12, envelope.TrafficBytes)
	require.True(t, messaging.PayloadRegistered(envelope.Payload))
	require.Equal(t, []messaging.Msg{first, second}, envelope.Payload.(batchprotocol.BatchMessage).Members)
	require.Panics(t, func() { batchprotocol.New(1, nil) })
	require.Panics(t, func() { batchprotocol.New(first.ID, []messaging.Msg{first}) })
	for _, change := range []func(*messaging.Msg){
		func(m *messaging.Msg) { m.Src = "other" },
		func(m *messaging.Msg) { m.Dst = "other" },
		func(m *messaging.Msg) { m.TrafficBytes = math.MaxInt },
		func(m *messaging.Msg) { m.Payload = struct{ Invalid int }{} },
	} {
		bad := second
		change(&bad)
		require.Panics(t, func() { batchprotocol.New(3, []messaging.Msg{first, bad}) })
	}
}
