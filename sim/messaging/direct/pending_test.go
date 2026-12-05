package direct

import (
	"bytes"
	"fmt"
	"testing"

	akitasim "github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/messaging/twowaybuffered"
	"github.com/sarchlab/akita/v5/sim/timing"
	"github.com/stretchr/testify/require"
)

// countingPort wraps a buffered port the way a model-specific port does: the
// connection binds the wrapper, but the embedded port's Send notifies the
// connection with the embedded pointer. It counts the connection's visits.
type countingPort struct {
	*twowaybuffered.Port

	peeks int
}

func (p *countingPort) PeekOutgoing() (messaging.Msg, bool) {
	p.peeks++
	return p.Port.PeekOutgoing()
}

type pendingFixture struct {
	sim   *akitasim.Simulation
	conn  *Connection
	ports []*countingPort
}

// newPendingFixture binds numPorts wrapped ports to one connection and runs
// one forward pass, which clears the marks the ports received when bound.
func newPendingFixture(
	t *testing.T,
	numPorts, incomingCapacity int,
) *pendingFixture {
	t.Helper()

	f := &pendingFixture{sim: akitasim.MakeBuilder().Build()}
	f.conn = NewConnection("Conn", f.sim, timing.GHz)

	for i := range numPorts {
		port := &countingPort{Port: twowaybuffered.MakeBuilder().
			WithSimulation(f.sim).
			WithSpec(twowaybuffered.Spec{
				IncomingCapacity: incomingCapacity,
				OutgoingCapacity: 4,
			}).
			Build()}
		port.BindOwner(&bindingOwner{}, fmt.Sprintf("Owner%d.Port", i))
		f.conn.BindPort(port)
		f.ports = append(f.ports, port)
	}

	require.False(t, f.conn.forward())
	for i, port := range f.ports {
		require.Equal(t, 1, port.peeks, "newly bound port %d is visited", i)
	}
	f.resetPeeks()

	return f
}

func (f *pendingFixture) resetPeeks() {
	for _, port := range f.ports {
		port.peeks = 0
	}
}

func (f *pendingFixture) peeks() []int {
	peeks := make([]int, len(f.ports))
	for i, port := range f.ports {
		peeks[i] = port.peeks
	}

	return peeks
}

func (f *pendingFixture) send(src, dst int) messaging.Msg {
	msg := messaging.Msg{
		ID:      f.sim.NewID(),
		Src:     f.ports[src].AsRemote(),
		Dst:     f.ports[dst].AsRemote(),
		Payload: testMsg{},
	}
	f.ports[src].Send(msg)

	return msg
}

func TestForwardSkipsPortsWithoutPendingMessages(t *testing.T) {
	f := newPendingFixture(t, 8, 4)

	require.False(t, f.conn.forward())
	require.Equal(t, []int{0, 0, 0, 0, 0, 0, 0, 0}, f.peeks())

	// Send notifies with the embedded port, not the bound wrapper.
	msg := f.send(3, 5)

	require.True(t, f.conn.forward())
	// One peek finds the message and one finds the buffer empty.
	require.Equal(t, []int{0, 0, 0, 2, 0, 0, 0, 0}, f.peeks())
	delivered, ok := f.ports[5].RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, msg.ID, delivered.ID)

	f.resetPeeks()
	require.False(t, f.conn.forward())
	require.Equal(t, []int{0, 0, 0, 0, 0, 0, 0, 0}, f.peeks())
}

func TestForwardKeepsRoundRobinOrderAmongPendingPorts(t *testing.T) {
	f := newPendingFixture(t, 4, 1)
	f.conn.State.NextPortID = 2

	// Ports 1 and 3 compete for the single slot of port 0. Starting from
	// port 2, port 3 comes first.
	f.send(1, 0)
	fromPort3 := f.send(3, 0)

	require.True(t, f.conn.forward())
	delivered, ok := f.ports[0].RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, fromPort3.ID, delivered.ID)
	require.Equal(t, 3, f.conn.State.NextPortID)
}

func TestForwardKeepsPortPendingWhileDestinationIsFull(t *testing.T) {
	f := newPendingFixture(t, 3, 1)

	first := f.send(0, 1)
	second := f.send(0, 1)

	require.True(t, f.conn.forward())
	require.Equal(t, 1, f.ports[0].OutgoingBuf().Size())

	// The destination is full. The source stays marked without a new
	// notification, so each pass looks at it again.
	f.resetPeeks()
	require.False(t, f.conn.forward())
	require.Equal(t, []int{1, 0, 0}, f.peeks())
	require.Equal(t, 1, f.ports[0].OutgoingBuf().Size())

	delivered, ok := f.ports[1].RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, first.ID, delivered.ID)

	require.True(t, f.conn.forward())
	delivered, ok = f.ports[1].RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, second.ID, delivered.ID)

	f.resetPeeks()
	require.False(t, f.conn.forward())
	require.Equal(t, []int{0, 0, 0}, f.peeks())
}

func TestNotifySendPanicsForUnboundPort(t *testing.T) {
	f := newPendingFixture(t, 2, 4)

	stranger := twowaybuffered.MakeBuilder().WithSimulation(f.sim).Build()
	stranger.BindOwner(&bindingOwner{}, "Stranger.Port")

	require.PanicsWithValue(t,
		`direct: connection "Conn" notified by port "Stranger.Port", `+
			`which is not bound to it`,
		func() { f.conn.NotifySend(stranger) })
	require.NotPanics(t, func() { f.conn.NotifySend(nil) })

	require.False(t, f.conn.forward())
	require.Equal(t, []int{0, 0}, f.peeks())
}

func TestNotifySendPanicsForUnattachedPortWithBoundName(t *testing.T) {
	f := newPendingFixture(t, 2, 4)

	// The impostor has the name of bound port 0, so BindPort rejects it and
	// it stays unattached.
	impostor := twowaybuffered.MakeBuilder().WithSimulation(f.sim).Build()
	impostor.BindOwner(&bindingOwner{}, string(f.ports[0].AsRemote()))
	require.Panics(t, func() { f.conn.BindPort(impostor) })
	require.Nil(t, impostor.Connection())

	require.PanicsWithValue(t,
		`direct: connection "Conn" notified by port "Owner0.Port", `+
			`which is not bound to it`,
		func() { f.conn.NotifySend(impostor) })

	// A port attached to another connection under the same name is also
	// rejected.
	other := NewConnection("Other", f.sim, timing.GHz)
	other.BindPort(impostor)
	require.Panics(t, func() { f.conn.NotifySend(impostor) })

	// Neither notification marked the bound port of that name.
	require.False(t, f.conn.forward())
	require.Equal(t, []int{0, 0}, f.peeks())
}

func TestLoadCheckpointMarksEveryPortPending(t *testing.T) {
	f := newPendingFixture(t, 3, 4)

	msg := f.send(0, 2)

	var savedPort, savedConn bytes.Buffer
	require.NoError(t, f.ports[0].SaveCheckpoint(&savedPort))
	require.NoError(t, f.conn.SaveCheckpoint(&savedConn))

	// Run past the checkpoint: the message is delivered and no port is
	// marked any more.
	require.True(t, f.conn.forward())
	_, ok := f.ports[2].RetrieveIncoming()
	require.True(t, ok)
	require.False(t, f.conn.forward())

	// Restoring the port puts the message back without a notification.
	require.NoError(t, f.ports[0].LoadCheckpoint(&savedPort))
	require.NoError(t, f.conn.LoadCheckpoint(&savedConn))
	require.Equal(t, 1, f.ports[0].OutgoingBuf().Size())

	f.resetPeeks()
	require.True(t, f.conn.forward())
	require.Equal(t, []int{2, 1, 1}, f.peeks())
	delivered, ok := f.ports[2].RetrieveIncoming()
	require.True(t, ok)
	require.Equal(t, msg.ID, delivered.ID)
}
