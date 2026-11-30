package writethrough

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	akitasim "github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/messaging/twowaybuffered"
	"github.com/sarchlab/akita/v5/sim/modeling"
	"github.com/stretchr/testify/require"
)

// TestPartialWriteMissRetryKeepsIDSequence pins the IDs a write-through cache
// draws when a partial-line write miss finds room on Bottom for its
// write-through but not for its fetch. The transaction then stays in the
// directory stage, and the next issue slot of the same cycle retries the
// fetch, which draws IDs before it finds Bottom full. Dropping that retry
// would shift every later message and task ID.
func TestPartialWriteMissRetryKeepsIDSequence(t *testing.T) {
	sim := akitasim.MakeBuilder().WithTaskTracking().Build()
	t.Cleanup(func() { require.NoError(t, sim.Terminate()) })

	spec := DefaultSpec()
	spec.Bottom.Destinations = []messaging.RemotePort{"Lower"}
	spec.WritePolicy = WritePolicyWriteThrough
	require.GreaterOrEqual(t, spec.NumReqPerCycle, 2, "the retry needs a second issue slot")

	comp := modeling.MakeBuilder[*Comp](spec).
		WithSimulation(sim).
		WithResources(Resources{Storage: mem.NewStorage(spec.ByteSize())}).
		Build("Cache")
	port := func(outgoing int) messaging.Port {
		return twowaybuffered.MakeBuilder().WithSimulation(sim).
			WithSpec(twowaybuffered.Spec{IncomingCapacity: 4, OutgoingCapacity: outgoing}).Build()
	}
	comp.BindPort("Top", port(4))
	comp.BindPort("Bottom", port(1)) // room for the write-through only
	comp.BindPort("Control", port(4))
	for _, p := range []messaging.Port{comp.Ports.Top, comp.Ports.Bottom, comp.Ports.Control} {
		(&ccNoopConn{}).BindPort(p)
	}
	require.NoError(t, sim.Initialize())

	const addr = uint64(0x1004)
	data := []byte{1, 2, 3, 4}
	msg := messaging.Msg{ID: comp.NewID(), Src: "Agent", Dst: comp.Ports.Top.AsRemote(),
		Payload: memprotocol.WriteReq{Address: addr, Data: data}}
	s := &comp.State
	s.Transactions = []transactionState{{
		ID: comp.NewID(), HasWrite: true, WriteMeta: msg, WriteAddress: addr,
		WriteData: data, WriteDirtyMask: []bool{true, true, true, true},
		RecvTaskID: comp.TaskTracker().StartReqIn(comp, msg),
	}}
	s.DirPostBuf.Push(0)
	dir := comp.Middlewares.Pipeline.directoryStage

	require.True(t, dir.processPostPipeline(), "sending the write-through is progress")
	afterWrite := comp.NewID()

	trans := &s.Transactions[0]
	require.True(t, trans.HasWriteToBottom)
	require.False(t, trans.HasReadToBottom)
	require.Equal(t, 1, s.DirPostBuf.Size(), "the transaction waits for its fetch")
	sent, ok := comp.Ports.Bottom.RetrieveOutgoing()
	require.True(t, ok)
	require.IsType(t, memprotocol.WriteReq{}, sent.Payload)

	require.True(t, dir.processPostPipeline())
	afterFetch := comp.NewID()

	require.True(t, trans.HasReadToBottom)
	require.Zero(t, s.DirPostBuf.Size())

	// Recorded with this test on the cache before arbitration windows. Without
	// the same-cycle retry both values are lower.
	require.Equal(t, uint64(11), afterWrite, "the next ID after the write-through and the retried fetch")
	require.Equal(t, uint64(18), afterFetch, "the next ID after the fetch is issued")
}
