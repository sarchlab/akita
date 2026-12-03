package messaging

import (
	"github.com/sarchlab/akita/v5/sim/naming"
)

// A Connection is responsible for delivering messages to its destination.
type Connection interface {
	naming.Named

	// BindPort attaches an owned, named port during setup. Implementations
	// reject ports incompatible with their transport before changing bindings.
	BindPort(port Port)
	NotifyAvailable(port Port)

	// NotifySend is called by a bound port, with itself as the argument, when
	// its outgoing buffer changes from empty to non-empty. A connection may
	// rely on it to learn which ports have messages to forward, so a port
	// must not skip it on that transition. A port that wraps another port may
	// notify with the wrapped port; connections identify the source by its
	// AsRemote name.
	NotifySend(port Port)
}
