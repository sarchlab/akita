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

Both cache components default to `cache.SetMappingHash`. An omitted `Mapping`
also uses hash indexing. To select modulo indexing for a router that stripes
individual lines across 16 slices, configure each cache with:

```go
spec := writeback.DefaultSpec()
spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingModulo, LineStride: 16}
```

Given `line = address / lineSize`, the router selects `line % 16` and the
directory selects `(line / 16) % NumSets`. Modulo requires a positive
`LineStride` measured in global cache lines. Use 1 for ordinary modulo and
match the router's slice count when it stripes one line at a time. A different
stride can leave sets unreachable. Hash indexing takes no stride parameter.
To select each output bit by parity, use one mask per output bit on
the absolute line number, least significant bit first. For example, a
pair of 128-byte lines can share a destination, while the first line
bit and a tag bit select the low set bit.

```go
mapper := mem.AddressMapper{
    Destinations: []messaging.RemotePort{"A", "B"},
    InterleavingSize: 128, XORMasks: []uint64{2},
}
spec.NumSets = 4
spec.Log2BlockSize = 7
spec.SetIndexing = cache.SetIndexing{Mapping: cache.SetMappingXOR}
spec.SetXORMasks = []uint64{1 | 8, 4}
```

The mapper applies its masks to the stripe number and the cache uses
the line number. Omit `LineStride` when specifying `SetXORMasks`. Both
mappings require a power-of-two count and unit size, and independent masks.
Validate the combined routing and directory coverage separately.
Both cache Specs expose the masks as the top-level `set_xor_masks` field.
The `SetIndexing` record remains comparable. Use `spec.SetSelector()` for
lookups, victim selection and hazards when XOR is enabled. Custom caches can
bind a mask slice using `index.WithXORMasks(masks)` and must validate the
resulting selector with `ValidateForGeometry` before use. Hash and modulo
mappings reject nonempty masks.

Configure upstream routing and tag-bank arbitration separately.
The free directory helpers retain hash
indexing. Custom cache components can call the methods on `cache.SetIndexing`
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
| `SetIndexing.SetID`, `Lookup`, `FindVictim`, `LineHazard` | Use hash or modulo indexing for directory operations. |
| `DirectoryLookup(ds, numSets, blockSize, pid, addr)` | Find the `(setID, wayID, found)` for a cache-line-aligned `pid+addr`. |
| `DirectoryFindVictim(ds, numSets, blockSize, addr)` | Pick an eviction victim in LRU order, skipping locked ways and ways with `ReadCount > 0`. |
| `DirectoryVisit(ds, setID, wayID)` | Move a way to the MRU position. |

`DirectoryLookup` selects the set using the default hash (`DirectorySetID`).
`SetIndexing.Lookup` supports hash and modulo. `SetSelector.Lookup` also
supports XOR when bound to the mask slice. All three look for a valid block
with the requested address and PID in the selected set.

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

## Non-temporal reads

A `memprotocol.ReadReq` may carry a `NonTemporal` reuse hint. By default
both cache types keep normal insertion and retention. A write-back cache
forwards the fetcher's hint on its lower read. With
`InsertNonTemporalAtLRU` enabled, it first uses a free way, then inserts
the line ahead of resident lines in replacement order. A hit still
promotes the line. The first request determines insertion for a shared fill.

A write-through cache with `DiscardNonTemporalFills` enabled completes the
fetch and bank access normally, then drops the copy if all requesters
sharing the fill are non-temporal readers. Hits, fills shared with a
temporal reader, and merged writes retain the line.
