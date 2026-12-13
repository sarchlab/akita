package cache

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem/vm"
)

// TestDirectorySetID_FullCoverageBehindInterleaver is the regression test for
// issue #402: a cache placed behind a low-bit interleaver must still reach
// every one of its sets. For each geometry it walks the addresses an
// AddressMapper would route to a single slice (those with
// address/stripe % numSlices == 0) across the footprint needed to fill that
// slice, and asserts the set index covers all numSets. A naive low-bit index —
// or a fixed-shift XOR fold — leaves a fraction of the sets unreachable here.
func TestDirectorySetID_FullCoverageBehindInterleaver(t *testing.T) {
	const blockSize = 64

	cases := []struct {
		numSets   int
		ways      int
		numSlices int
		stripe    uint64
	}{
		{256, 16, 16, 128},  // the issue's 256 KB/16-way slice
		{4096, 16, 16, 128}, // 4 MB slice — where a fixed-shift fold halves capacity
		{8192, 16, 16, 64},  // 8 MB slice, 64 B stripe
		{4096, 16, 8, 64},   // fewer/finer slices
		{1024, 16, 32, 256}, // more slices, coarser stripe
	}

	for _, c := range cases {
		footprint := uint64(c.numSets*c.ways*blockSize) * uint64(c.numSlices)
		seen := make(map[int]struct{}, c.numSets)

		for addr := uint64(0); addr < footprint; addr += blockSize {
			if (addr/c.stripe)%uint64(c.numSlices) != 0 {
				continue // routed to another slice
			}
			seen[DirectorySetID(addr, blockSize, c.numSets)] = struct{}{}
		}

		if len(seen) != c.numSets {
			t.Errorf("numSets=%d ways=%d slices=%d stripe=%d: reached %d/%d sets",
				c.numSets, c.ways, c.numSlices, c.stripe, len(seen), c.numSets)
		}
	}
}

func TestDirectoryLookup_Found(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 2, 64)

	// Place a valid block at the set addr=64 maps to, way 0.
	wantSet := DirectorySetID(64, 64, 4)
	ds.Sets[wantSet].Blocks[0].IsValid = true
	ds.Sets[wantSet].Blocks[0].Tag = 64
	ds.Sets[wantSet].Blocks[0].PID = uint32(vm.PID(5))

	setID, wayID, found := DirectoryLookup(&ds, 4, 64, vm.PID(5), 64)

	if !found {
		t.Fatal("expected to find block")
	}

	if setID != wantSet {
		t.Errorf("setID: got %d, want %d", setID, wantSet)
	}

	if wayID != 0 {
		t.Errorf("wayID: got %d, want 0", wayID)
	}
}

func TestDirectoryLookup_NotFound(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 2, 64)

	setID, wayID, found := DirectoryLookup(&ds, 4, 64, vm.PID(1), 64)

	if found {
		t.Fatal("expected not to find block")
	}

	if setID != DirectorySetID(64, 64, 4) {
		t.Errorf("setID: got %d, want %d", setID, DirectorySetID(64, 64, 4))
	}

	if wayID != -1 {
		t.Errorf("wayID: got %d, want -1", wayID)
	}
}

func TestDirectoryLookup_WrongPID(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 2, 64)

	wantSet := DirectorySetID(64, 64, 4)
	ds.Sets[wantSet].Blocks[0].IsValid = true
	ds.Sets[wantSet].Blocks[0].Tag = 64
	ds.Sets[wantSet].Blocks[0].PID = uint32(vm.PID(5))

	_, _, found := DirectoryLookup(&ds, 4, 64, vm.PID(99), 64)

	if found {
		t.Fatal("expected not to find block with wrong PID")
	}
}

func TestDirectoryLookup_InvalidBlock(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 2, 64)

	// Block matches tag+PID but is invalid
	wantSet := DirectorySetID(64, 64, 4)
	ds.Sets[wantSet].Blocks[0].IsValid = false
	ds.Sets[wantSet].Blocks[0].Tag = 64
	ds.Sets[wantSet].Blocks[0].PID = uint32(vm.PID(5))

	_, _, found := DirectoryLookup(&ds, 4, 64, vm.PID(5), 64)

	if found {
		t.Fatal("expected not to find invalid block")
	}
}

func TestDirectoryFindVictim(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 2, 64)

	// Default LRU order: [0, 1], so victim should be way 0
	setID, wayID := DirectoryFindVictim(&ds, 4, 64, 64)

	if setID != DirectorySetID(64, 64, 4) {
		t.Errorf("setID: got %d, want %d", setID, DirectorySetID(64, 64, 4))
	}

	if wayID != 0 {
		t.Errorf("wayID: got %d, want 0 (LRU)", wayID)
	}
}

func TestDirectoryFindVictim_AfterVisit(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 2, 64)

	// Visit way 0 so it becomes MRU; way 1 becomes LRU
	DirectoryVisit(&ds, DirectorySetID(64, 64, 4), 0)

	_, wayID := DirectoryFindVictim(&ds, 4, 64, 64)

	if wayID != 1 {
		t.Errorf("wayID: got %d, want 1 (LRU after visiting 0)", wayID)
	}
}

func TestDirectoryFindVictim_SkipsLocked(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 4, 64)

	// LRUOrder starts [0,1,2,3]. Lock way 0, busy-read way 1.
	wantSet := DirectorySetID(64, 64, 4)
	ds.Sets[wantSet].Blocks[0].IsLocked = true
	ds.Sets[wantSet].Blocks[1].ReadCount = 1

	_, wayID := DirectoryFindVictim(&ds, 4, 64, 64)

	if wayID != 2 {
		t.Errorf("wayID: got %d, want 2 (first unlocked/idle way)", wayID)
	}
}

func TestDirectoryFindVictim_AllBusyFallsBackToLRU(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 4, 2, 64)

	// Every way busy — caller still gets LRUOrder[0] so it can stall.
	wantSet := DirectorySetID(64, 64, 4)
	ds.Sets[wantSet].Blocks[0].IsLocked = true
	ds.Sets[wantSet].Blocks[1].ReadCount = 1

	_, wayID := DirectoryFindVictim(&ds, 4, 64, 64)

	if wayID != ds.Sets[wantSet].LRUOrder[0] {
		t.Errorf("wayID: got %d, want %d (LRU fallback)",
			wayID, ds.Sets[wantSet].LRUOrder[0])
	}
}

func TestDirectoryVisit(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 2, 4, 64)

	// Initial LRU order: [0, 1, 2, 3]
	// Visit way 1 → should become MRU
	DirectoryVisit(&ds, 0, 1)

	lru := ds.Sets[0].LRUOrder
	if len(lru) != 4 {
		t.Fatalf("LRU length: got %d, want 4", len(lru))
	}

	if lru[len(lru)-1] != 1 {
		t.Errorf("MRU: got %d, want 1", lru[len(lru)-1])
	}

	if lru[0] != 0 {
		t.Errorf("LRU: got %d, want 0", lru[0])
	}
}

func TestDirectoryVisit_MultipleTimes(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 1, 3, 64)

	// Initial: [0, 1, 2]
	DirectoryVisit(&ds, 0, 0) // [1, 2, 0]
	DirectoryVisit(&ds, 0, 1) // [2, 0, 1]

	lru := ds.Sets[0].LRUOrder
	expected := []int{2, 0, 1}

	for i, v := range expected {
		if lru[i] != v {
			t.Errorf("LRU[%d]: got %d, want %d", i, lru[i], v)
		}
	}
}

func TestDirectoryReset(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 2, 4, 64)

	if len(ds.Sets) != 2 {
		t.Fatalf("expected 2 sets, got %d", len(ds.Sets))
	}

	for i, set := range ds.Sets {
		if len(set.Blocks) != 4 {
			t.Errorf("set %d: expected 4 blocks, got %d", i, len(set.Blocks))
		}

		if len(set.LRUOrder) != 4 {
			t.Errorf("set %d: expected 4 LRUOrder entries, got %d",
				i, len(set.LRUOrder))
		}

		for j, block := range set.Blocks {
			if block.IsValid {
				t.Errorf("set %d block %d: should not be valid", i, j)
			}

			if block.SetID != i {
				t.Errorf("set %d block %d: SetID got %d, want %d",
					i, j, block.SetID, i)
			}

			if block.WayID != j {
				t.Errorf("set %d block %d: WayID got %d, want %d",
					i, j, block.WayID, j)
			}

			expectedAddr := uint64(i*4+j) * 64
			if block.CacheAddress != expectedAddr {
				t.Errorf("set %d block %d: CacheAddress got %d, want %d",
					i, j, block.CacheAddress, expectedAddr)
			}
		}

		for j, wayID := range set.LRUOrder {
			if wayID != j {
				t.Errorf("set %d LRUOrder[%d]: got %d, want %d",
					i, j, wayID, j)
			}
		}
	}
}

func TestDirectoryReset_Overwrite(t *testing.T) {
	var ds DirectoryState
	DirectoryReset(&ds, 2, 2, 64)

	// Modify some state
	ds.Sets[0].Blocks[0].IsValid = true
	ds.Sets[0].Blocks[0].Tag = 999

	// Reset again
	DirectoryReset(&ds, 2, 2, 64)

	if ds.Sets[0].Blocks[0].IsValid {
		t.Error("block should be invalid after reset")
	}

	if ds.Sets[0].Blocks[0].Tag != 0 {
		t.Error("block tag should be zero after reset")
	}
}

// A contiguous 4 MiB working set must fit exactly in 16 line-striped slices
// of 128 sets, 16 ways and 128-byte lines.
func TestSliceLocalDirectoryCapacity(t *testing.T) {
	for _, mapping := range []SetMapping{SetMappingModulo, SetMappingXOR} {
		t.Run(string(mapping), func(t *testing.T) { testSliceLocalDirectoryCapacity(t, mapping) })
	}
}

func testSliceLocalDirectoryCapacity(t *testing.T, mapping SetMapping) {
	t.Helper()
	const slices, sets, ways, block = 16, 128, 16, 128
	index := SetIndexing{Mapping: mapping, LineStride: slices}.WithXORMasks(nil)
	if mapping == SetMappingXOR {
		index = SetIndexing{Mapping: mapping}.WithXORMasks(
			[]uint64{16 | 2048, 32 | 4096, 64 | 8192, 128 | 16384, 256, 512, 1024})
	}
	var directories [slices]DirectoryState
	for i := range directories {
		DirectoryReset(&directories[i], sets, ways, block)
	}
	const lines = slices * sets * ways
	for lap := 0; lap < 2; lap++ {
		for i := 0; i < lines; i++ {
			// An odd stride visits every line in the power-of-two working set once.
			line := (i * 113) % lines
			addr := uint64(line * block)
			ds := &directories[line%slices]
			set, way, ok := index.Lookup(ds, sets, block, 1, addr)
			if ok != (lap == 1) {
				t.Fatalf("lap %d line %d: hit=%v", lap+1, line, ok)
			}
			if !ok {
				set, way = index.FindVictim(ds, sets, block, addr)
				b := &ds.Sets[set].Blocks[way]
				b.Tag, b.PID, b.IsValid = addr, 1, true
			}
			DirectoryVisit(ds, set, way)
		}
	}
	t.Logf("all %d lines hit on the second pass", lines)
}

func TestXORSetIndexing(t *testing.T) {
	xor := SetIndexing{Mapping: SetMappingXOR}
	index := xor.WithXORMasks([]uint64{1 | 4, 2 | 8})
	if err := index.ValidateForGeometry(4, 128); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{0, 1, 2, 3, 1, 0, 3, 2, 2, 3, 0, 1, 3, 2, 1, 0} {
		if got := index.SetID(uint64(i*128+127), 128, 4); got != want {
			t.Errorf("line %d: got set %d, want %d", i, got, want)
		}
	}
	for _, bad := range []SetSelector{
		xor.WithXORMasks(nil),
		xor.WithXORMasks([]uint64{1}),
		SetIndexing{Mapping: SetMappingXOR, LineStride: 2}.WithXORMasks([]uint64{1, 2}),
		SetIndexing{Mapping: SetMappingModulo, LineStride: 2}.WithXORMasks([]uint64{1, 2}),
		SetIndexing{Mapping: SetMappingHash}.WithXORMasks([]uint64{1, 2}),
		SetIndexing{}.WithXORMasks([]uint64{1, 2}),
		xor.WithXORMasks([]uint64{1, 1 << 60}),
	} {
		if bad.ValidateForGeometry(4, 128) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestSetIndexingMapping(t *testing.T) {
	const addr, block, sets = 448, 64, 16
	for _, tc := range []struct {
		index SetIndexing
		want  int
	}{
		{SetIndexing{}, DirectorySetID(addr, block, sets)},
		{SetIndexing{Mapping: SetMappingHash}, DirectorySetID(addr, block, sets)},
		{SetIndexing{Mapping: SetMappingModulo, LineStride: 1}, 7},
		{SetIndexing{Mapping: SetMappingModulo, LineStride: 3}, 2},
	} {
		if err := tc.index.Validate(); err != nil {
			t.Fatal(err)
		}
		if got := tc.index.SetID(addr, block, sets); got != tc.want {
			t.Errorf("%+v: got set %d, want %d", tc.index, got, tc.want)
		}
	}
	for _, bad := range []SetIndexing{
		{Mapping: "typo"}, {LineStride: 4}, {Mapping: SetMappingHash, LineStride: 1}, {Mapping: SetMappingModulo},
		{Mapping: SetMappingXOR},
	} {
		if bad.Validate() == nil {
			t.Errorf("unexpectedly accepted %+v", bad)
		}
	}
}

// SetIndexing is used as a comparable configuration value by existing builders.
func TestSetIndexingRemainsComparable(t *testing.T) {
	var zero SetIndexing
	if zero != (SetIndexing{}) {
		t.Fatal("unexpected nonzero indexing")
	}
	old := SetIndexing{Mapping: SetMappingModulo, LineStride: 16}
	byIndex := map[SetIndexing]int{old: 1}
	same := SetIndexing{Mapping: SetMappingModulo, LineStride: 16}
	other := SetIndexing{Mapping: SetMappingModulo, LineStride: 1}
	if old == zero || byIndex[same] != 1 || byIndex[other] != 0 {
		t.Fatal("set mapping equality must include the stride")
	}
}

func TestXORLineHazard(t *testing.T) {
	const block = 128
	const sets = 4
	const addr = 5 * block
	var ds DirectoryState
	var ms MSHRState
	DirectoryReset(&ds, sets, 2, block)
	// Line 5 has even parity under the first mask and maps to set zero.
	b := &ds.Sets[0].Blocks[0]
	b.Tag, b.IsValid, b.IsLocked = addr, true, true
	index := SetIndexing{Mapping: SetMappingXOR}.WithXORMasks([]uint64{1 | 4, 2 | 8})
	if !index.LineHazard(&ds, &ms, sets, block, 0, addr, false) {
		t.Fatal("a locked line must block a reader in its XOR-selected set")
	}
	b.IsLocked = false
	b.ReadCount = 1
	if index.LineHazard(&ds, &ms, sets, block, 0, addr, false) || !index.LineHazard(&ds, &ms, sets, block, 0, addr, true) {
		t.Fatal("an outstanding reader should block only the write")
	}
}
