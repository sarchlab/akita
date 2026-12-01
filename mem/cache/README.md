# cache — Shared Cache Building Blocks

Package `cache` provides the common data structures and helper operations used
by the concrete cache implementations in the Akita simulation framework. It is
the parent package for the cache components (such as
[`writethrough`](writethrough) and `writeback`) and does not itself
define a runnable component. Instead it supplies the serializable directory and
MSHR state plus the pure functions that operate on them, so every cache shares
the same set-associative lookup, LRU replacement, and miss-handling logic.

## How It Works

A cache implementation embeds a `DirectoryState` and an `MSHRState` inside its
own `State` struct. Each tick the implementation calls the free functions in
this package to look up blocks, pick eviction victims, track LRU order, and
coalesce outstanding misses. All state is plain JSON-serializable data (no
pointers or interfaces), so it satisfies `modeling.ValidateState` and can be
checkpointed.

## Directory set indexing

Both cache components keep the default address hash when
`Spec.SetIndexing.InterleavedSlices` is zero. For a router that stripes
individual cache lines across 16 slices, configure each slice with:

```go
spec := writeback.DefaultSpec()
spec.SetIndexing.InterleavedSlices = 16
```

Given `line = address / lineSize`, the router selects `line % 16` and the
directory selects `(line / 16) % NumSets`. Each slice thus uses consecutive
sets for consecutive lines routed to it. A value of one selects ordinary
modulo indexing on a single slice. The option applies to lookup, allocation,
hazard detection and targeted maintenance. Configure the upstream routing and
tag-bank arbitration separately. The count must match a router that stripes one
line at a time. A different count or stripe size can leave sets unreachable.
Use the default hash when the routing is unknown. The free directory helpers retain hash
indexing; custom cache components can call the methods on `cache.SetIndexing`
to use the policy in their own Spec.

## Key Types

### Directory state

```go
type BlockState struct {
    PID          uint32
    Tag          uint64   // cache-line-aligned address
    WayID, SetID int
    CacheAddress uint64   // offset into the backing storage
    IsValid      bool
    IsDirty      bool
    ReadCount    int      // outstanding readers (blocks eviction)
    IsLocked     bool     // a fetch/write is in flight
    DirtyMask    []bool
}

type SetState struct {
    Blocks   []BlockState
    LRUOrder []int        // way IDs, LRU first … MRU last
}

type DirectoryState struct {
    Sets []SetState
}
```

### MSHR state

```go
type MSHREntryState struct {
    PID                uint32
    Address            uint64
    TransactionIndices []int   // transactions coalesced onto this miss
    BlockSetID, BlockWayID int
    HasBlock           bool
    ReadReq, DataReady messaging.Msg
    Data               []byte
    // …HasReadReq / HasDataReady flags
}

type MSHRState struct {
    Entries []MSHREntryState
}
```

## Directory Operations

| Function | Purpose |
|---|---|
| `DirectoryReset(ds, numSets, numWays, blockSize)` | Initialize an empty directory with default LRU ordering. |
| `SetIndexing.SetID`, `Lookup`, `FindVictim`, `LineHazard` | Use the configured set mapping for directory operations. |
| `DirectoryLookup(ds, numSets, blockSize, pid, addr)` | Find the `(setID, wayID, found)` for a cache-line-aligned `pid+addr`. |
| `DirectoryFindVictim(ds, numSets, blockSize, addr)` | Pick an eviction victim in LRU order, skipping locked ways and ways with `ReadCount > 0`. |
| `DirectoryVisit(ds, setID, wayID)` | Move a way to the MRU position. |

`DirectoryLookup` maps an address to a set via
`addr / blockSize % numSets` and matches on `IsValid && Tag == addr && PID`.

## MSHR Operations

These delegate to the lower-level `mem/mshr` package, keeping cache state in the
serializable `MSHRState` form.

| Function | Purpose |
|---|---|
| `MSHRQuery(ms, pid, addr)` | Return `(entryIdx, found)` for a matching outstanding miss. |
| `MSHRAdd(ms, capacity, pid, addr)` | Allocate a new entry (panics if full). |
| `MSHRRemove(ms, pid, addr)` | Remove the matching entry (panics if absent). |
| `MSHRIsFull(ms, capacity)` | Report whether capacity has been reached. |

## Queue Arbitration

The cache stages serve their queues through these helpers, so both cache
components arbitrate the same way.

| Function or type | Purpose |
|---|---|
| `ScanWindow(buf, window, visit)` | Visit the first `window` entries of a queue oldest first; `visit` takes, skips, or stops at each entry, and taken entries are removed. A window below one is FIFO. |
| `LineHazard(ds, ms, numSets, blockSize, pid, addr, isWrite)` | Report, without changing state, whether an access must wait for an earlier access to its line: a read hit on a locked block, or a write hit on a block that is locked or has readers. |
| `BlockedLines` | The lines whose accesses a scan has skipped, so that younger accesses to them in the scanned queue stay behind the skipped ones. |
| `TagBanks` | Spec record for tag lookup ports: number of banks, ports per bank per cycle, and the line-number-to-bank mapping (`modulo` with a shift, or selected `bits`). |
| `TagPortState` | State record that counts the lookups each bank has started in the current cycle; `Acquire` takes a port. |
| `QueueCapacity(configured, derived)` | The capacity of an arbitrated queue: the configured value, or the width-derived default when it is zero. |

## Related Packages

- [`writethrough`](writethrough) — a unified GPU cache supporting the
  write-around, write-evict, and write-through policies.
- `writeback` — a write-back cache built on the same directory and MSHR helpers.
- `mem/mshr` — the underlying miss-status-handling-register primitives.
