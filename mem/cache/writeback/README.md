# writeback — Write-Back Cache Component

Package `writeback` provides a configurable write-back cache for the Akita
simulation framework. Dirty cache lines are written to lower-level memory only
on eviction, reducing write traffic through the memory hierarchy.

## How It Works

The cache is organized as a pipeline of stages, each executing every tick:

```
TopPort ──► TopParser ──► DirectoryStage ──► BankStage ──► (response)
                              │                   ▲
                              ▼                   │
                          MSHRStage ◄── WriteBufferStage ──► BottomPort
```

| Stage | Role |
|---|---|
| **TopParser** | Receives `memprotocol.ReadReq` and `memprotocol.WriteReq` from the top port, creates internal transactions, and pushes them into the directory stage buffer. |
| **DirectoryStage** | Looks up the set-associative directory. On a hit, routes to the bank stage. On a miss, allocates an MSHR entry and sends the transaction to the write buffer for fetching/eviction. |
| **BankStage** | Performs the actual data read/write through a latency pipeline. Handles hits, evictions, and fetched-data writes. Sends responses back through the top port. |
| **MSHRStage** | Processes completed MSHR entries when fetched data returns. Replays all waiting transactions that targeted the same cache line. |
| **WriteBufferStage** | Manages outstanding fetches and evictions to/from lower-level memory via the bottom port. Tracks inflight fetch and eviction counts. |

The cache's behavior is three middlewares, run in this order every cycle:

- `Ctrl` handles Pause, Drain, Enable, Reset, Invalidate, and address-filtered
  Flush while running. Running maintenance shares the directory pipeline and
  orders matching accesses across the ACK. An address filter is a byte range
  or a list of addresses; a range larger than the number of sets is handled
  with one lookup per set.
- `Flusher` handles Flush: once the cache is paused, it writes the dirty blocks
  that match the request's address/PID filter back to lower memory and marks
  them clean.
- `Pipeline` runs the data pipeline above; it does nothing while the cache is
  paused.

## Key Types

- `Spec` — immutable configuration: frequency, geometry, latencies, MSHR/buffer
  capacities, inflight limits, and address mapping. Port buffer sizes are chosen
  by the system builder when it creates the port instances, not in the spec.
- `State` — mutable runtime data: the directory state, MSHR state, all
  inter-stage buffers and pipelines, the transaction list, and inflight
  counters. Fully JSON-serializable, as required by the `State` constraint.
- `Resources` — the backing `*mem.Storage` (required). Destination ports and
  mapping parameters belong to Spec, including range and fallback configuration.
- `Ports` — the `Top`, `Bottom`, and `Control` ports.
- `Middlewares` — `Ctrl`, `Flusher`, and `Pipeline`, run in that order every
  cycle.
- `Comp` — `ticking.Component[Spec, state, Resources, Ports, middlewares]`, a
  ticking component.

```go
type Spec struct {
    Freq                timing.Freq // Operating frequency
    NumReqPerCycle      int         // Requests processed per cycle
    Log2BlockSize       uint64      // Cache line size = 1 << Log2BlockSize
    BankLatency         int         // Cycles per bank read/write
    DirLatency          int         // Directory steps; NumReqPerCycle steps run per cycle
    NumWays             int         // Ways per set
    NumBanks            int         // Positive number of banks
    NumMSHREntries      int         // MSHR capacity
    NumSets             int         // Number of sets in the directory
    WriteBufferCapacity int         // Max lines in the write buffer
    MaxInFlightFetches  int         // Concurrent fetches to lower memory
    MaxInFlightEvictions int         // Concurrent evictions to lower memory

    // Routing is read directly from Spec.
    Bottom mem.AddressMapper // destinations, interleaving, optional range/fallback

    SetIndexing cache.SetIndexing // omitted mapping uses the default hash

    // Optional arbitration settings; zero values keep the previous timing.
    SameLineWriteHitInterval int            // directory issue spacing for hits to one line (cycles)
    TagBanks                 cache.TagBanks // tag lookup ports per bank
    DirAdmitWindow, DirIssueWindow   int
    BankAdmitWindow, BankIssueWindow int
    DirAdmitQueueCapacity, DirIssueQueueCapacity   int
    BankAdmitQueueCapacity, BankIssueQueueCapacity int
    DirPipelineStall, BankPipelineStall queueing.PipelineStall // "" is lane-independent
}
```

See [Directory and bank arbitration](#directory-and-bank-arbitration) for the
last group.

The directory has `NumSets` sets. Its byte capacity is
`NumSets * NumWays * (1 << Log2BlockSize)`, available as `Spec.ByteSize()`.

## Builder Pattern

Start from `DefaultSpec()`, tweak the fields you need, and pass the
whole spec to `WithSpec`. Wiring comes from `WithSimulation` (which provides
the engine and registers the component), `WithResources` (the backing storage
only), and `component.BindPort` after Build (the port instances).

```go
spec := writeback.DefaultSpec()
spec.NumSets = 256 // 64 KiB with four ways and 64-byte lines
spec.NumWays = 4
spec.Log2BlockSize = 6 // 64-byte lines
spec.NumMSHREntries = 16
spec.Bottom.Destinations = []messaging.RemotePort{"DRAM.Top"}

cache := modeling.MakeBuilder[*writeback.Comp](spec).
    WithSimulation(sim).
    WithResources(writeback.Resources{
        Storage:             mem.NewStorage(spec.ByteSize()),
    }).
    Build("L1Cache")
cache.BindPort("Top", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 8, OutgoingCapacity: 8}).
    Build())
cache.BindPort("Bottom", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 8, OutgoingCapacity: 8}).
    Build())
cache.BindPort("Control", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 8, OutgoingCapacity: 8}).
    Build())

topPort := cache.Ports.Top
```

| Method | Description |
|---|---|
| `WithSimulation(r)` | Source of the engine and component registration (required) |
| `WithSpec(s)` | Full configuration; start from `DefaultSpec()` and tweak |
| `WithResources(Resources{...})` | Backing storage (required) |
| `component.BindPort("Field", p)` | Bind each port after Build; its owner assigns the full name. |

`Initialize` panics if `Resources.Storage` is nil; the cache no longer creates a
default storage. Size the storage to hold at least `Spec.ByteSize()` bytes.

### Default Configuration

| Parameter | Default |
|---|---|
| Frequency | 1 GHz |
| Block size | 64 bytes (log2 = 6) |
| Way associativity | 4 |
| Banks | 1 |
| Total size | 512 KB |
| Bank latency | 10 cycles |
| Requests per cycle | 1 |
| MSHR entries | 16 |
| Write buffer capacity | 1024 |
| Max inflight fetch / eviction | 128 / 128 |
| Interleaving size | 4096 |

## Cache States

The cache operates in one of six states (the `cacheState` constants):

- **Running** — normal operation, processing read/write requests
- **Draining** — finishing in-flight transactions before pausing
- **PreFlushing** — preparing for a flush operation
- **Flushing** — evicting dirty blocks to lower memory
- **Paused** — pipeline halted (after Pause, Drain, or a paused Flush)
- **Invalid** — uninitialized

## Ports

The system builder creates each port with `twowaybuffered.MakeBuilder`, choosing its
buffer sizes, and calls `component.BindPort("Field", port)` after Build.
After all connections are bound, `simulation.Initialize()` creates State and
middlewares and freezes the topology.

- **Top**: accepts `memprotocol.ReadReq` and `memprotocol.WriteReq`, returns `memprotocol.DataReadyRsp`
  and `memprotocol.WriteDoneRsp`.
- **Bottom**: issues `memprotocol.ReadReq` (fetches) and `memprotocol.WriteReq` (evictions) to
  lower-level memory.
- **Control**: accepts `memcontrolprotocol.Req` for pause/drain/enable/reset/
  invalidate/flush operations, returns `memcontrolprotocol.Rsp`.

## Processing widths and internal buffering

`NumReqPerCycle` controls stage dispatch. `DirectoryWidth` and `BankWidth`
control pipeline admission width, in entries per cycle. Internal request queues
use `NumReqPerCycle`; the directory output queue uses `DirectoryWidth`, and each
bank output queue uses `BankWidth`. Queue sizes are calculated at initialization;
only the four arbitrated queues can be resized (see
[Directory and bank arbitration](#directory-and-bank-arbitration)). The default
sizes hold one processing batch and may stall under contention. Geometry and widths must be positive; pipeline latencies
must be nonnegative, and a latency of zero bypasses that pipeline. The cache
sleeps while transactions only travel through its pipelines and ticks again
when one is ready; pipeline time stops while it is paused.

`NumSets` and `NumWays` define geometry. `NumMSHREntries` remains the public
capacity for outstanding cache-line misses; it is separate from the internal
MSHR work queue.

`WriteBufferCapacity` remains the public capacity for buffered cache lines.
`BankWidth` must be at least two: the existing bank admission policy reserves
an upward lane. Defaults are request width one and directory/bank width two;
the directory output queue now holds two entries instead of one.

## Directory and bank arbitration

`SameLineWriteHitInterval` controls ordinary write hits to a resident line.
At zero (the default), the next write waits for the preceding write's ACK.
A positive value lets the directory issue another write to the same line's bank
input queue after that many cache cycles when the queue has space. For example,
with an interval of two, writes can issue on cycles 10, 12 and 14. Bank width,
backpressure and latency still determine when each write completes. At bank
exit the cache applies each byte mask and sends a separate ACK in issue order.
Reads, replacement and maintenance wait for outstanding writes to that line.
Different lines have independent issue intervals.

The directory and each bank take entries from an input queue and, after the
pipeline, from an output queue. By default the directory queues and the bank
input queue are served in order, so an entry that cannot proceed holds back
the entries behind it; the bank output queue already looks past an entry whose
destination has no room. The settings below add a modeled resource (tag lookup
ports) and let a stage serve the oldest entry that can proceed among the first
entries of a queue. Every zero value keeps the default behavior and timing.

### Tag banks

For set placement, see [directory set indexing](../README.md#directory-set-indexing).

`TagBanks` models the lookup ports of the tag array. A directory lookup needs
a port of the tag bank that holds its line's tag, and each bank starts
`PortsPerBank` lookups per cycle. Reads and writes both take a port; a
maintenance lookup does not. A request whose bank has no port left this cycle
waits in the directory input queue. The lookup's own latency (`DirLatency`)
is unchanged, and the wait is recorded once per request as a
`<cache>.tag_port` hardware-resource milestone on its `req_in` task.

```go
spec.TagBanks = cache.TagBanks{
    NumBanks:     4, // zero disables tag-bank contention
    PortsPerBank: 1,
    Mapping:      cache.TagBankMappingModulo, // or TagBankMappingBits
    Shift:        1,                          // bank = (line >> Shift) % NumBanks
}
```

The bank depends only on the cache-line number (`address >> Log2BlockSize`),
so all accesses to a line use the same bank. `TagBankMappingBits` instead
builds the bank index from the line-number bit positions in `Bits` (least
significant index bit first) and needs `log2(NumBanks)` of them. Choose the
mapping for the modeled device in the platform configuration.

### Arbitration windows

| Setting | Queue | An entry may pass |
|---|---|---|
| `DirAdmitWindow` | directory input | requests that wait for a tag lookup port |
| `DirIssueWindow` | directory output | requests that wait for an earlier access to their own line |
| `BankAdmitWindow` | bank input (from the directory) | evictions and fetches held back on their way to the write buffer |
| `BankIssueWindow` | bank output | entries whose destination has no room |

A window of N lets the stage choose among the first N entries of the queue.
The oldest entry that can proceed goes first, and the existing per-step and
per-cycle budgets (`NumReqPerCycle`) still apply. For the first three
windows, zero and one are FIFO. The bank output has always looked past
blocked entries: `BankIssueWindow` zero looks at the whole queue, and a
positive value bounds the look-ahead.

A positive `BankIssueWindow` must be at least `BankWidth`, and so must a
positive `BankIssueQueueCapacity`; `Initialize` rejects smaller values. The
bank keeps up to `BankWidth - 1` evictions in flight. An eviction at the bank
output waits for room in the write buffer, and the write buffer only drains
once the fetched lines behind that eviction leave the bank. A fill therefore
has to be visible, and have a slot, past the evictions. A FIFO bank output
would deadlock.

`DirAdmitWindow` only matters with tag banks. Requests of one bank leave the
directory input queue in the order they entered it.

`DirIssueWindow` passes only a line-local hazard: a read hit on a locked
block, or a write hit on a block that is locked or still has readers. Younger
accesses to the same line that are in the directory output queue stay behind
the waiting one, so the window does not let a later read pass an earlier write
there. It keeps same-line order only among the entries of this queue; see
[Pipeline stall behavior](#pipeline-stall-behavior) for the order in which
entries reach it.
Every other reason to wait (full MSHR, full bank
buffer, busy victim, a line whose eviction is in flight) stalls the queue as
before, and a maintenance lookup is served only at the head of the queue.

`BankAdmitWindow` concerns the two gates on the way down to the write buffer:
a full write buffer is not fed, and one bank lane stays reserved for up-going
transactions. In FIFO order these gates hold back every transaction from the
directory. With a window above one they hold back only evictions and fetches,
and the read and write hits behind those within the window enter the bank.
Transactions from the write buffer keep their priority.

### Queue capacities

The four arbitrated queues have a capacity setting each, because the number
of entries a stage can choose from is part of the modeled design:

| Setting | Queue | Zero means |
|---|---|---|
| `DirAdmitQueueCapacity` | directory input | `NumReqPerCycle` |
| `DirIssueQueueCapacity` | directory output | `DirectoryWidth` |
| `BankAdmitQueueCapacity` | each bank's input | `NumReqPerCycle` |
| `BankIssueQueueCapacity` | each bank's output | `BankWidth` |

A positive `BankIssueQueueCapacity` must be at least `BankWidth`, for the
reason given above. The other three capacities only need to be positive.

The capacity bounds how many entries a window can see: a window deeper than
its queue is allowed and sees no more entries. `BankAdmitWindow` is more than
a depth, though. A value above one also changes which transactions the two
downward gates hold back, and that applies even to a one-entry queue: a read
or write hit at the head waits behind the gates with a window of one and
enters the bank with a window of two. The other internal queues keep their
width-derived sizes.

### Pipeline stall behavior

`DirPipelineStall` and `BankPipelineStall` select what the directory pipeline
and the bank pipelines do when the queue behind them has no room. Both take
the same values, and both default to the first one.

| Value | Behavior when the output queue is backed up |
|---|---|
| `"lane-independent"` (default, also `""`) | The pipeline's lanes drain independently. A request can leave it before an older request that is in another lane. |
| `"last-stage-blocking"` | Requests move inside their lanes in the same way, but leave the pipeline only in the order they entered it. |
| `"global-stall"` | The pipeline is rigid: all requests in it move together. A cycle that ends with a ready request still in the pipeline stalls it; a stalled pipeline moves nothing and accepts nothing until every ready request has left. Requests leave in the order they entered. |

The three behave alike while the output queue has room. The `sim/queueing`
package README gives the exact rules under "Stall behavior". A stage with a
latency of zero has no pipeline, so its setting has no effect.

With the default write hit interval of zero and `"lane-independent"`, a younger
lookup can pass an older one whenever it becomes able to leave first in
another lane. A younger read that is issued before an older write to the same
line then returns the old data. It takes a directory pipeline of at least two
lanes and two stages and a backed-up directory output queue. Two ways to get
there:

- A write and a read start their lookups on successive cycles behind an older
  lookup. The write joins the older lookup's lane and the read takes the next
  lane.
- A write and a read start their lookups together while an older, unrelated
  lookup is still in the first lane. The write queues behind it and the read
  takes the next lane. When the older lookup leaves, the write cannot follow
  it in the same step, but the read can leave.

So starting two lookups together does not keep their order. The write-back
directory also runs `NumReqPerCycle` steps per cycle, so requests that arrive
in one cycle can start their lookups in different steps.

Tag banks make this more likely because they can start lookups that arrive
together in different cycles. A configuration that uses a zero interval and enables
`TagBanks` should therefore normally choose `"last-stage-blocking"` or
`"global-stall"` for `DirPipelineStall`. The cache does not enforce that.
The arbitration windows keep same-line order only among the entries they see
in their own queue; they do not restore an order that the pipeline has
changed.

A positive `SameLineWriteHitInterval` orders each same-line pair containing
a write at the directory pipeline exit. Two reads of the same line and
accesses to independent lines still follow the selected stall behavior.
Maintenance lookups keep their place relative to every other lookup.

With a zero interval, an exclusive write holds its way through bank completion.
With a positive interval, several writes can occupy independent bank lanes for
one way. They drain in issue order, even under output backpressure. Unrelated
writes can still leave first. Reads and replacement wait for the last write.
