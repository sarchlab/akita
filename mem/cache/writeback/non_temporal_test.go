package writeback

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/stretchr/testify/require"
)

func TestNonTemporalInsertionAndPromotion(t *testing.T) {
	for _, test := range []struct {
		name               string
		lowPriority, reuse bool
		evicted            uint64
	}{
		{"ordinary insertion", false, false, 0},
		{"low priority", true, false, 2},
		{"promoted on reuse", true, true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := arbSpec()
			spec.NumWays = 3
			spec.InsertNonTemporalAtLRU = test.lowPriority
			spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingModulo, LineStride: 1}
			r := newArbRig(t, spec)
			line := func(n uint64) uint64 { return n * arbLine * uint64(spec.NumSets) }
			r.serveLower(1, 400, 4)
			for i, label := range []string{"first", "second", "third", "fourth"} {
				r.request(uint64(1+80*i), label, memprotocol.ReadReq{
					NonTemporal: true, Address: line(uint64(i)), AccessByteSize: arbLine}, 12)
			}
			if test.reuse {
				r.get(201, "reuse", line(2))
			}
			r.run()
			got := r.results()
			for i, label := range []string{"first", "second", "third", "fourth"} {
				addr := line(uint64(i))
				requireFilled(t, got[label].data, lowerValue(addr))
				_, _, hit := spec.SetIndexing.Lookup(&r.comp.State.DirectoryState, spec.NumSets, arbLine, 0, addr)
				require.Equal(t, uint64(i) != test.evicted, hit, label)
			}
		})
	}
}

func TestNonTemporalReadLeavesFreeWaysForOrdinaryFills(t *testing.T) {
	spec := arbSpec()
	spec.NumWays = 2
	spec.InsertNonTemporalAtLRU = true
	spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingModulo, LineStride: 1}
	r := newArbRig(t, spec)
	r.serveLower(1, 250, 4)
	r.request(1, "stream", memprotocol.ReadReq{NonTemporal: true, Address: 0, AccessByteSize: arbLine}, 12)
	r.get(80, "reuse", arbLine*uint64(spec.NumSets))
	r.run()
	for _, block := range r.comp.State.DirectoryState.Sets[0].Blocks {
		require.True(t, block.IsValid)
	}
}
