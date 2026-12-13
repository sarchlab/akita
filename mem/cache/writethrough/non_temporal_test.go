package writethrough

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/stretchr/testify/require"
)

func TestDiscardNonTemporalFills(t *testing.T) {
	for _, c := range []struct {
		name                                       string
		discard, nt, temporalWaiter, prime, retain bool
	}{
		{"ordinary cache", false, true, false, false, true},
		{"ordinary read", true, false, false, false, true},
		{"non-temporal fill", true, true, false, false, false},
		{"temporal waiter", true, true, true, false, true},
		{"resident hit", true, true, false, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := arbSpec(arbPolicies[0])
			spec.DiscardNonTemporalFills = c.discard
			r := newArbRig(t, spec)
			if c.prime {
				r.prime(lineA)
			}
			r.serveLower(100, 300, 24)
			r.request(100, "read", memprotocol.ReadReq{NonTemporal: c.nt, Address: lineA, AccessByteSize: arbLine}, 12)
			if c.temporalWaiter {
				r.get(108, "shared", lineA)
			}
			r.run()
			got := r.results()
			requireFilled(t, got["read"].data, lowerValue(lineA))
			if c.temporalWaiter {
				requireFilled(t, got["shared"].data, lowerValue(lineA))
			}
			_, _, hit := spec.SetIndexing.Lookup(&r.comp.State.DirectoryState, spec.NumSets, arbLine, 0, lineA)
			require.Equal(t, c.retain, hit)
		})
	}
}
