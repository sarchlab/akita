package writethrough

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem/cache"
	"github.com/sarchlab/akita/v5/mem/memprotocol"
	"github.com/sarchlab/akita/v5/sim/messaging"
	"github.com/stretchr/testify/require"
)

// putFrom writes value to the first size bytes at addr, as a request from src.
func (r *arbRig) putFrom(cycle uint64, src messaging.RemotePort, label string, addr uint64, value byte, size int) {
	data := make([]byte, size)
	for i := range data {
		data[i] = value
	}

	r.at(cycle, func() {
		id := r.sim.NewID()
		r.labels[id] = label
		r.top.Deliver(messaging.Msg{
			ID: id, Src: src, Dst: r.top.AsRemote(), TrafficBytes: 12 + size,
			Payload: memprotocol.WriteReq{Address: addr, Data: data},
		})
	})
}

// residentLines returns which of the lines the directory holds.
func (r *arbRig) residentLines(lines ...uint64) map[uint64]bool {
	spec := r.comp.Spec
	out := map[uint64]bool{}

	for _, line := range lines {
		_, _, out[line] = spec.SetIndexing.Lookup(&r.comp.State.DirectoryState, spec.NumSets, arbLine, 0, line)
	}

	return out
}

// A write-through cache with write-evict for one requester: the writes of that
// requester drop the lines they hit and allocate nothing, and reach lower
// memory with the bytes they carry. The writes of another requester and the
// reads keep the policy of the cache.
func TestSourceWritePolicyEvictsForOneRequester(t *testing.T) {
	const host = messaging.RemotePort("Host")
	// One set holds the four lines of setLines; cold is a fifth line of it.
	const setStride = 16 * arbLine
	const cold, coldPart = lineA + 4*setStride, lineB
	setLines := []uint64{lineA, lineA + setStride, lineA + 2*setStride, lineA + 3*setStride}
	hit, hitPart, kept, other := setLines[0], setLines[1], setLines[2], setLines[3]

	spec := arbSpec(WritePolicyWriteThrough)
	spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingModulo, LineStride: 1}
	spec.SourceWritePolicies = []SourceWritePolicy{{Source: host, Policy: WritePolicyWriteEvict}}
	r := newArbRig(t, spec)
	r.prime(setLines...)
	r.serveLower(100, 600, 5)

	var reads int
	r.at(100, func() { reads = r.lowerReads })
	r.putFrom(100, host, "host hit", hit, 0x11, arbLine)
	r.putFrom(130, host, "host partial hit", hitPart+3, 0x22, 10)
	r.putFrom(160, host, "host miss", cold, 0x33, arbLine)
	r.putFrom(190, host, "host partial miss", coldPart+3, 0x44, 10)
	r.putBytes(220, "other hit", other, 0x55, 10)
	// Check the directory before the reads below can allocate anything.
	r.at(290, func() {
		require.Equal(t, map[uint64]bool{
			hit: false, hitPart: false, cold: false, coldPart: false, kept: true, other: true,
		}, r.residentLines(hit, hitPart, cold, coldPart, kept, other))
		require.Equal(t, reads, r.lowerReads, "a write of the requester must not fetch its line")
	})
	r.get(300, "hit", hit)
	r.get(330, "partial hit", hitPart)
	r.get(360, "miss", cold)
	r.get(390, "partial miss", coldPart)
	r.get(420, "other", other)
	r.run()

	res := r.results()
	// Lower memory answers a write five cycles after it takes it, and the
	// requester gets its answer after that.
	for label, address := range map[string]uint64{
		"host hit": hit, "host partial hit": hitPart + 3, "host miss": cold, "host partial miss": coldPart + 3,
	} {
		taken, ok := r.lowerWrites[address]
		require.True(t, ok, "%s must reach lower memory", label)
		require.Greater(t, res[label].cycle, taken+5, label)
	}
	requireFilled(t, res["hit"].data, 0x11)
	requireFilled(t, res["miss"].data, 0x33)
	for label, c := range map[string]struct {
		line  uint64
		value byte
	}{"partial hit": {hitPart, 0x22}, "partial miss": {coldPart, 0x44}} {
		data := res[label].data
		require.Len(t, data, arbLine, label)
		requireFilled(t, data[:3], lowerValue(c.line))
		requireFilled(t, data[3:13], c.value)
		requireFilled(t, data[13:], lowerValue(c.line))
	}
	data := res["other"].data
	requireFilled(t, data[:10], 0x55)
	requireFilled(t, data[10:], lowerValue(other))
	// The reads brought the four lines of the requester back in.
	require.Equal(t, map[uint64]bool{hit: true, hitPart: true, cold: true, coldPart: true},
		r.residentLines(hit, hitPart, cold, coldPart))
}

// Every pair of a cache policy and a requester's policy: the requester's
// writes follow its own policy and another requester's follow the cache's.
func TestSourceWritePolicyReplacesEveryPolicy(t *testing.T) {
	const special = messaging.RemotePort("Special")
	// resident tells whether a full-line write leaves its line in the cache
	// after a hit and after a miss.
	resident := map[WritePolicy][2]bool{
		WritePolicyWriteAround:  {true, false},
		WritePolicyWriteEvict:   {false, false},
		WritePolicyWriteThrough: {true, true},
	}

	for _, base := range arbPolicies {
		for _, own := range arbPolicies {
			spec := arbSpec(base)
			spec.SourceWritePolicies = []SourceWritePolicy{{Source: special, Policy: own}}
			r := newArbRig(t, spec)
			r.prime(lineA, lineB)
			r.serveLower(100, 400, 5)
			r.putFrom(100, special, "special hit", lineA, 0x11, arbLine)
			r.putFrom(130, special, "special miss", lineC, 0x22, arbLine)
			r.put(160, "plain hit", lineB, 0x33)
			r.put(190, "plain miss", lineD, 0x44)
			r.at(280, func() {
				require.Equal(t, map[uint64]bool{
					lineA: resident[own][0], lineC: resident[own][1],
					lineB: resident[base][0], lineD: resident[base][1],
				}, r.residentLines(lineA, lineB, lineC, lineD), "cache %s, requester %s", base, own)
			})
			for i, line := range []uint64{lineA, lineC, lineB, lineD} {
				r.get(uint64(300+30*i), string(rune('a'+i)), line)
			}
			r.run()

			res := r.results()
			for i, value := range []byte{0x11, 0x22, 0x33, 0x44} {
				requireFilled(t, res[string(rune('a'+i))].data, value)
			}
		}
	}
}

func TestSourceWritePolicyValidation(t *testing.T) {
	for want, policies := range map[string][]SourceWritePolicy{
		"names no source":                {{Policy: WritePolicyWriteEvict}},
		`unsupported write policy ""`:    {{Source: "Host"}},
		`unsupported write policy "lru"`: {{Source: "Host", Policy: "lru"}},
		`lists source "Host" twice`: {
			{Source: "Host", Policy: WritePolicyWriteEvict}, {Source: "Host", Policy: WritePolicyWriteAround},
		},
	} {
		spec := arbSpec(WritePolicyWriteThrough)
		spec.SourceWritePolicies = policies
		require.ErrorContains(t, validateSpec(spec), want)
	}

	spec := arbSpec(WritePolicyWriteThrough)
	spec.SourceWritePolicies = []SourceWritePolicy{
		{Source: "Host", Policy: WritePolicyWriteEvict}, {Source: "Mover", Policy: WritePolicyWriteAround},
	}
	require.NoError(t, validateSpec(spec))
	require.Equal(t, WritePolicyWriteEvict, spec.writePolicyOf("Host"))
	require.Equal(t, WritePolicyWriteAround, spec.writePolicyOf("Mover"))
	require.Equal(t, WritePolicyWriteThrough, spec.writePolicyOf("Agent"))
}
