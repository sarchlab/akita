// Package direct provides a connection that delivers messages
// between the ports plugged into it without latency.
package direct

import (
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/sarchlab/akita/v5/internal/assembly"
	"github.com/sarchlab/akita/v5/internal/componentcheckpoint"
	"github.com/sarchlab/akita/v5/internal/tickscheduler"
	"github.com/sarchlab/akita/v5/sim/hooking"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/modeling"
	"github.com/sarchlab/akita/v5/sim/timing"
)

// configuration retains the immutable frequency for checkpoint validation.
type configuration struct {
	Freq timing.Freq `json:"freq"`
}

// State holds mutable runtime state for the DirectConnection.
type State struct {
	NextPortID int `json:"next_port_id"`
}

type ports struct {
	ports   []messaging.Port
	portMap map[messaging.RemotePort]int

	// pending[i] marks that ports[i] may hold outgoing messages, so forward
	// only peeks at marked ports. NotifySend sets the mark and forward clears it
	// once it sees the port's outgoing buffer empty.
	//
	// The marks are deliberately not part of State, although they change at
	// run time: they are a skip hint derived from the port buffers, which the
	// ports checkpoint themselves. A set mark only means "look at this port",
	// so marking every port on LoadCheckpoint restores exactly.
	//
	// A mark is 1 when set and 0 when clear. The slice only grows during
	// setup, with plain appends; after that the elements are read and written
	// only through sync/atomic, because ports may notify from concurrently
	// running handlers.
	pending []uint32
}

func (p *ports) addPort(port messaging.Port, name messaging.RemotePort) {
	p.ports = append(p.ports, port)
	p.portMap[name] = len(p.ports) - 1

	p.pending = append(p.pending, 1)
}

func (p *ports) markAllPending() {
	for i := range p.pending {
		atomic.StoreUint32(&p.pending[i], 1)
	}
}

func (p *ports) getPortByName(name messaging.RemotePort) messaging.Port {
	portIndex, found := p.portMap[name]
	if !found {
		panic(fmt.Sprintf("port %s not found", name))
	}
	return p.ports[portIndex]
}

type connectionAssembly = assembly.Member

// Connection is an ideal connection that connects components without latency. It is
// a connection, not a component: ports plug into it during wiring. It ticks on
// secondary tick events, so it runs after the components of the same cycle.
type Connection struct {
	hooking.HookableBase
	connectionAssembly

	// State is the connection's mutable data, saved in checkpoints.
	State State

	lock       sync.Mutex
	name       string
	simulation modeling.Simulation
	spec       configuration
	ticks      *tickscheduler.Scheduler
	ports      ports
}

// Name returns the connection's name.
func (c *Connection) Name() string {
	return c.name
}

// BindPort adds a port and establishes its reverse connection attachment.
func (c *Connection) BindPort(port messaging.Port) {
	c.lock.Lock()
	defer c.lock.Unlock()

	assembly.RequireSetup(c.simulation)
	if port == nil || (reflect.ValueOf(port).Kind() == reflect.Pointer && reflect.ValueOf(port).IsNil()) {
		panic("direct: cannot bind a nil port")
	}
	if port.Owner() == nil {
		panic("direct: bind the port owner first")
	}
	if port.Connection() != nil {
		panic("direct: port already has a connection")
	}
	name := port.AsRemote()
	if _, exists := c.ports.portMap[name]; exists {
		panic("direct: duplicate port name")
	}
	assembly.RequireSameSimulation(c.simulation, port)
	port.BindConnection(c)
	c.ports.addPort(port, name)
}

// NotifyAvailable is called by a port to notify the connection can deliver again.
func (c *Connection) NotifyAvailable(_ messaging.Port) {
	// Retry delivery. Retrieving from a full outgoing queue wakes its owner.
	c.ticks.TickNow()
}

// NotifySend is called by a bound port when its outgoing buffer becomes
// non-empty. It marks the port for forwarding and starts ticking. The port is
// identified by name, so a port wrapper and the port it embeds are the same
// port. A nil port only starts ticking. A port panics unless its name is bound
// here and it is attached to this connection, so an unattached port that only
// shares a bound port's name cannot mark that port.
func (c *Connection) NotifySend(port messaging.Port) {
	if port != nil {
		name := port.AsRemote()
		portIndex, found := c.ports.portMap[name]
		if !found || port.Connection() != messaging.Connection(c) {
			panic(fmt.Sprintf(
				"direct: connection %q notified by port %q, which is not bound to it",
				c.name, name,
			))
		}
		atomic.StoreUint32(&c.ports.pending[portIndex], 1)
	}

	c.ticks.TickNow()
}

// Handle forwards messages on a tick and schedules the next tick if any
// message moved.
func (c *Connection) Handle(_ timing.Event) {
	if c.forward() {
		c.ticks.TickLater()
	}
}

// forward moves the messages waiting in the plugged-in ports to their
// destinations, starting from a round-robin port. It checks every port's
// mark but peeks only at the ports marked pending, in the same order as
// peeking at every port.
func (c *Connection) forward() bool {
	numPorts := len(c.ports.ports)
	madeProgress := false

	for i := range numPorts {
		portID := (i + c.State.NextPortID) % numPorts
		pending := &c.ports.pending[portID]
		if atomic.LoadUint32(pending) == 0 {
			continue
		}

		// Clear the mark before looking at the buffer, so a send that
		// arrives while the port is being drained keeps its mark.
		atomic.StoreUint32(pending, 0)
		moved, drained := c.forwardMany(c.ports.ports[portID])
		if !drained {
			atomic.StoreUint32(pending, 1)
		}
		madeProgress = moved || madeProgress
	}

	c.State.NextPortID = (c.State.NextPortID + 1) % numPorts

	return madeProgress
}

// forwardMany delivers the port's outgoing messages until the port is empty or
// the destination of its head message is full. drained reports that it saw
// the outgoing buffer empty.
func (c *Connection) forwardMany(port messaging.Port) (madeProgress, drained bool) {
	for {
		head, ok := port.PeekOutgoing()
		if !ok {
			return madeProgress, true
		}
		dst := head.Dst
		dstPort := c.ports.getPortByName(dst)
		if !dstPort.CanDeliver() {
			return madeProgress, false
		}

		dstPort.Deliver(head)
		madeProgress = true
		port.RetrieveOutgoing()
	}
}

// SaveCheckpoint writes the connection's State and tick-scheduler guard.
func (c *Connection) SaveCheckpoint(w io.Writer) error {
	return componentcheckpoint.Write(w, c.State, c.ticks)
}

// LoadCheckpoint restores the State and tick-scheduler guard (best effort). It
// marks every port pending, because the restored port buffers may hold
// messages regardless of the marks left from before the load.
func (c *Connection) LoadCheckpoint(r io.Reader) error {
	c.ports.markAllPending()
	return componentcheckpoint.Read(r, &c.State, c.ticks)
}
