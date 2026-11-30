package cache

import (
	"encoding/json"
	"testing"

	"github.com/sarchlab/akita/v5/sim/queueing"
	"github.com/stretchr/testify/require"
)

func scanBuffer(items ...int) queueing.Buffer[int] {
	buf := queueing.MakeBuffer[int](len(items))
	for _, item := range items {
		buf.Push(item)
	}

	return buf
}

func TestScanWindowIsFIFOByDefault(t *testing.T) {
	for _, window := range []int{-1, 0, 1} {
		buf := scanBuffer(10, 11, 12)
		var visited []int
		taken := ScanWindow(&buf, window, func(pos, item int) ScanVerdict {
			require.Zero(t, pos)
			visited = append(visited, item)
			if item == 11 {
				return ScanSkip
			}

			return ScanTake
		})

		require.Equal(t, 1, taken)
		require.Equal(t, []int{10, 11}, visited, "a skipped head hides the entries behind it")
		require.Equal(t, []int{11, 12}, buf.Elements())
	}
}

func TestScanWindowBypassesSkippedEntriesWithinTheWindow(t *testing.T) {
	buf := scanBuffer(10, 11, 12, 13, 14)
	var positions []int
	taken := ScanWindow(&buf, 2, func(pos, item int) ScanVerdict {
		positions = append(positions, pos)
		if item == 10 || item == 13 {
			return ScanSkip
		}

		return ScanTake
	})

	require.Equal(t, 2, taken, "11 and 12 pass the skipped head; 14 is outside the window")
	require.Equal(t, []int{0, 1, 1, 1}, positions)
	require.Equal(t, []int{10, 13, 14}, buf.Elements())
}

func TestScanWindowStopsWithoutVisitingYoungerEntries(t *testing.T) {
	buf := scanBuffer(10, 11, 12)
	var visited []int
	taken := ScanWindow(&buf, 3, func(_, item int) ScanVerdict {
		visited = append(visited, item)
		if item == 11 {
			return ScanStop
		}

		return ScanSkip
	})

	require.Zero(t, taken)
	require.Equal(t, []int{10, 11}, visited)
	require.Equal(t, []int{10, 11, 12}, buf.Elements())
}

func TestScanWindowDeeperThanQueue(t *testing.T) {
	buf := scanBuffer(10, 11)
	taken := ScanWindow(&buf, 8, func(int, int) ScanVerdict { return ScanTake })

	require.Equal(t, 2, taken)
	require.Zero(t, buf.Size())
}

func TestQueueCapacityDefaultsToDerivedSize(t *testing.T) {
	require.Equal(t, 4, QueueCapacity(0, 4))
	require.Equal(t, 9, QueueCapacity(9, 4))
	require.Equal(t, 2, QueueCapacity(2, 4))
}

func TestLineHazard(t *testing.T) {
	const numSets, numWays, blockSize = 4, 2, 64
	const addr = 0x1000

	newDirectory := func(configure func(*BlockState)) *DirectoryState {
		ds := &DirectoryState{}
		DirectoryReset(ds, numSets, numWays, blockSize)
		setID := DirectorySetID(addr, blockSize, numSets)
		block := &ds.Sets[setID].Blocks[1]
		block.IsValid, block.Tag, block.PID = true, addr, 7
		configure(block)

		return ds
	}
	idle := func(*BlockState) {}
	locked := func(b *BlockState) { b.IsLocked = true }
	reading := func(b *BlockState) { b.ReadCount = 2 }

	for _, c := range []struct {
		name      string
		configure func(*BlockState)
		mshr      bool
		pid       uint32
		addr      uint64
		isWrite   bool
		want      bool
	}{
		{"read of an idle line", idle, false, 7, addr, false, false},
		{"write to an idle line", idle, false, 7, addr, true, false},
		{"read of a locked line", locked, false, 7, addr, false, true},
		{"write to a locked line", locked, false, 7, addr, true, true},
		{"read of a line with readers", reading, false, 7, addr, false, false},
		{"write to a line with readers", reading, false, 7, addr, true, true},
		{"access that joins an outstanding miss", locked, true, 7, addr, true, false},
		{"miss", locked, false, 7, addr + blockSize, true, false},
		{"another address space", locked, false, 8, addr, true, false},
	} {
		ds := newDirectory(c.configure)
		ms := &MSHRState{}
		if c.mshr {
			MSHRAdd(ms, 4, 7, addr)
		}
		before, err := json.Marshal([]any{ds, ms})
		require.NoError(t, err)

		got := LineHazard(ds, ms, numSets, blockSize, vmPID(c.pid), c.addr, c.isWrite)

		require.Equal(t, c.want, got, c.name)
		after, err := json.Marshal([]any{ds, ms})
		require.NoError(t, err)
		require.JSONEq(t, string(before), string(after), "LineHazard must not change state")
	}
}

func TestBlockedLinesKeysOnAddressSpaceAndLine(t *testing.T) {
	var blocked BlockedLines
	require.False(t, blocked.Has(1, 0x40))

	blocked.Add(1, 0x40)

	require.True(t, blocked.Has(1, 0x40))
	require.False(t, blocked.Has(2, 0x40))
	require.False(t, blocked.Has(1, 0x80))
}
