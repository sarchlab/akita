package tlb

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem/vm/addrtransprotocol"
	"github.com/sarchlab/akita/v5/sim"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/sarchlab/akita/v5/sim/modeling"
	"github.com/sarchlab/akita/v5/sim/modeling/modelingtest"
	"github.com/stretchr/testify/require"
)

// A and B can miss together. A second A either merges immediately or
// holds C behind it until the original A fills.
func TestPendingPageLookup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stall bool
	}{
		{"merge by default", false}, {"stall", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sim.MakeBuilder().Build()
			t.Cleanup(func() { require.NoError(t, s.Terminate()) })
			spec := DefaultSpec()
			spec.Latency = 0
			if tc.stall {
				spec.StallOnMSHRHit = true
			}
			spec.Bottom.Destinations = []messaging.RemotePort{"Walker"}
			c := modeling.MakeBuilder[*Comp](spec).WithSimulation(s).Build("TLB")
			ports := defaultPorts(s, "TLB")
			c.BindPort("Top", ports.Top)
			c.BindPort("Bottom", ports.Bottom)
			c.BindPort("Control", ports.Control)
			plugNoopConn(c)
			require.NoError(t, s.Initialize())

			const pageA, pageB, pageC = 0x1000, 0x2000, 0x3000
			ids := make([]uint64, 0, 4)
			for _, addr := range []uint64{pageA, pageB, pageA, pageC} {
				id := c.NewID()
				ids = append(ids, id)
				c.Ports.Top.Deliver(messaging.Msg{ID: id, Src: "Requester", Dst: c.Ports.Top.AsRemote(),
					Payload: addrtransprotocol.Req{PID: 1, VAddr: addr}})
			}
			modelingtest.Tick(c)
			modelingtest.Tick(c)
			fetch := func(addr uint64) uint64 {
				t.Helper()
				m, ok := c.Ports.Bottom.RetrieveOutgoing()
				require.True(t, ok)
				require.Equal(t, addr, m.Payload.(addrtransprotocol.Req).VAddr)
				return m.ID
			}
			var third uint64
			first, second := fetch(pageA), fetch(pageB)
			if tc.stall {
				require.False(t, modelingtest.Tick(c))
				_, ok := c.Ports.Bottom.RetrieveOutgoing()
				require.False(t, ok)
			} else {
				third = fetch(pageC)
			}
			deliverBottomRsp(c, first, pageA)
			modelingtest.Tick(c)
			if tc.stall {
				third = fetch(pageC)
			}
			deliverBottomRsp(c, second, pageB)
			deliverBottomRsp(c, third, pageC)
			for range 5 {
				modelingtest.Tick(c)
			}
			var replies []uint64
			for r, ok := c.Ports.Top.RetrieveOutgoing(); ok; r, ok = c.Ports.Top.RetrieveOutgoing() {
				replies = append(replies, r.RspTo)
			}
			require.ElementsMatch(t, ids, replies)
			_, ok := c.Ports.Bottom.RetrieveOutgoing()
			require.False(t, ok)
		})
	}
}
