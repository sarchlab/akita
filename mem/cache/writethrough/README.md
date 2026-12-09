# writethrough — Unified GPU Cache

Package `writethrough` provides a set-associative, banked, pipelined cache
component for the Akita simulation framework. Despite the name, it is a unified
GPU cache that supports three write policies selected by a single spec field:
`write-around` (default), `write-evict`, and `write-through`. It sits between an
upper-level requester (its `Top` port) and lower-level memory (its `Bottom`
port), serving hits locally and forwarding misses downstream.

## How It Works

Each incoming `memprotocol.ReadReq`/`memprotocol.WriteReq` becomes a `transactionState` that
flows through a multi-stage pipeline, driven once per tick by `pipelineMW`:

```
Top ──► intake ──► directory(+MSHR) ──► bank(s) ──► respond ──► Top
                          │                  ▲
                          └──► Bottom ──► bottomParser
```

1. **intake** — Accepts requests from `Top` (up to `NumReqPerCycle`/tick,
   capped by `MaxInFlightRequests`), creates a transaction, and pushes it into
   the directory buffer.
2. **directory** — After a `DirLatency`-cycle pipeline, looks the line up in the
   shared `cache.DirectoryState` and `cache.MSHRState`. Read hits go to a bank;
   read misses allocate an MSHR entry and fetch from `Bottom` (coalescing
   duplicate misses). Writes dispatch to the active write policy.
3. **bank** — One or more banks apply a `BankLatency`-cycle pipeline, then read
   or write the backing `mem.Storage` and unlock the directory block.
4. **bottomParser** — Parses `memprotocol.DataReadyRsp`/`memprotocol.WriteDoneRsp` from `Bottom`,
   fills MSHR entries, and merges coalesced data.
5. **respond** — Returns `memprotocol.DataReadyRsp`/`memprotocol.WriteDoneRsp` to `Top` once a
   transaction's bank, fetch, and lower-memory dependencies are all satisfied.

A separate control middleware, `Ctrl`, runs before the pipeline every cycle and
handles the commands on the `Control` port (see [Ports](#ports)).

## Write Policies

| `WritePolicy` | On a write hit | On a write miss |
|---|---|---|
| `write-around` | Write line locally and write through to `Bottom`. | Write straight through to `Bottom`; line is not allocated. |
| `write-evict` | Write through to `Bottom` and invalidate the local line. | Write through to `Bottom`; line is not allocated. |
| `write-through` | Write line locally and write through to `Bottom`. | Allocate a victim line; partial writes fetch-and-merge through `Bottom`, full-line writes install directly. |

### A policy for one requester

`SourceWritePolicies` gives the writes that arrive from a listed port a policy
of their own. The writes of every other requester follow `WritePolicy`, and
reads are not affected. A cache in front of memory can so keep what its usual
requesters write and drop the lines that a copy engine writes around them:

```go
spec.WritePolicy = writethrough.WritePolicyWriteThrough
spec.SourceWritePolicies = []writethrough.SourceWritePolicy{
    {Source: "DMA.ToMem", Policy: writethrough.WritePolicyWriteEvict},
}
```

Each entry names a source and one of the three policies, and a source is
listed once. The policy is chosen when the directory handles the write, from
the `Src` of the request. A write to a line that is being fetched is merged
into the fetched line whatever its policy, as before. A line that a
`write-evict` write drops keeps its place in the replacement order of its set
until it is replaced.

## Key Types

- **Spec** — immutable config: `Freq`, `Log2BlockSize`, `NumWays`,
  `NumSets`, `NumBanks`, `NumMSHREntries`, `NumReqPerCycle`,
  `MaxInFlightRequests`, `BankLatency`, `DirLatency`, `WritePolicy`,
  `SourceWritePolicies`, the address-mapper fields, [`SetIndexing`](../README.md#directory-set-indexing), and the optional
  [arbitration settings](#directory-and-bank-arbitration): `TagBanks`, the four
  `...Window` fields, the four `...QueueCapacity` fields, and the two
  `...PipelineStall` fields. `NumSets` specifies the directory geometry;
  `Spec.ByteSize()` reports its byte capacity. An empty
  `WritePolicy` means `write-around`.
- **State** — mutable runtime: `cache.DirectoryState`, `cache.MSHRState`, the
  flat `Transactions` list, the directory/bank `queueing.Buffer`/`FastPipeline`
  stages, the pause and drain flags, and the in-progress control command.
- **Resources** — the backing `*mem.Storage` (required; at least `Spec.ByteSize()`
  bytes). Destinations and mapping choices are immutable Spec configuration:
  `Bottom mem.AddressMapper` (destinations, interleaving size, and optional
  range/fallback). Middleware routes directly through this Spec value.
- **Ports** — the `Top`, `Bottom`, and `Control` ports.
- **Middlewares** — `Ctrl` (control commands) and `Pipeline` (the data
  pipeline), run in that order every cycle.
- **Comp** — `ticking.Component[Spec, state, Resources, Ports, middlewares]`, a
  ticking component.

## Builder Pattern

Configuration is supplied as a whole through `WithSpec` (start from
`DefaultSpec()`); the engine and registration come from
`WithSimulation`; storage comes from
`WithResources`; the port instances come from `component.BindPort` after Build.

```go
spec := writethrough.DefaultSpec()
spec.WritePolicy = "write-through"
spec.NumSets = 512 // 256 KiB with eight ways and 64-byte lines
spec.NumWays = 8
spec.Bottom.Destinations = []messaging.RemotePort{"DRAM.Top"}

cache := modeling.MakeBuilder[*writethrough.Comp](spec).
    WithSimulation(sim).
    WithResources(writethrough.Resources{
        Storage:       mem.NewStorage(spec.ByteSize()),
    }).
    Build("L2Cache")
cache.BindPort("Top", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 16, OutgoingCapacity: 16}).
    Build())
cache.BindPort("Bottom", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 16, OutgoingCapacity: 16}).
    Build())
cache.BindPort("Control", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 16, OutgoingCapacity: 16}).
    Build())

topPort := cache.Ports.Top
```

### Builder Methods

| Method | Description |
|---|---|
| `WithSimulation(r)` | Source of the engine and component registration (required). |
| `WithSpec(s)` | Full configuration; start from `DefaultSpec()`. |
| `WithResources(r)` | Backing storage (required). |
| `component.BindPort("Field", p)` | Bind each port after Build; its owner assigns the full name. |

## Ports

The system builder creates each port with `twowaybuffered.MakeBuilder`, choosing its
buffer sizes, and calls `component.BindPort("Field", port)` after Build.
After all connections are bound, `simulation.Initialize()` creates State and
middlewares and freezes the topology.

- **Top** — accepts `memprotocol.ReadReq` and `memprotocol.WriteReq`, returns
  `memprotocol.DataReadyRsp` and `memprotocol.WriteDoneRsp`.
- **Bottom** — sends `memprotocol.ReadReq`/`memprotocol.WriteReq` to lower memory and receives
  `memprotocol.DataReadyRsp`/`memprotocol.WriteDoneRsp`.
- **Control** — accepts `memcontrolprotocol.Req` (Pause, Drain, Enable, Reset,
  address-filtered Invalidate while running, and Invalidate or Flush while paused), returns `memcontrolprotocol.Rsp`.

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

## Directory and bank arbitration

The directory and each bank take entries from an input queue and, after the
pipeline, from an output queue. By default each of these queues is served in
order, so an entry that cannot proceed holds back the entries behind it. The
settings below add a modeled resource (tag lookup ports) and let a stage serve
the oldest entry that can proceed among the first entries of a queue. Every
zero value keeps the default timing.

### Tag banks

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
| `BankAdmitWindow` | bank input | nothing: a bank entry never waits on its own |
| `BankIssueWindow` | bank output | nothing: a bank entry never waits on its own |

A window of N lets the stage choose among the first N entries of the queue;
zero and one are FIFO. The oldest entry that can proceed goes first, and the
existing per-cycle budgets (`NumReqPerCycle`) still apply.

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
buffer, busy victim, full `Bottom` port) stalls the queue as before, and a
maintenance lookup is served only at the head of the queue.

The bank windows exist so that this cache and the write-back cache take the
same settings. They do not change this cache's timing.

### Queue capacities

The four arbitrated queues have a capacity setting each, because the number
of entries a stage can choose from is part of the modeled design:

| Setting | Queue | Zero means |
|---|---|---|
| `DirAdmitQueueCapacity` | directory input | `NumReqPerCycle` |
| `DirIssueQueueCapacity` | directory output | `DirectoryWidth` |
| `BankAdmitQueueCapacity` | each bank's input | `NumReqPerCycle` |
| `BankIssueQueueCapacity` | each bank's output | `BankWidth` |

The capacity bounds how many entries a window can see: a window deeper than
its queue is allowed and sees no more entries. The other internal queues keep
their width-derived sizes.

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

The order matters for the directory. With `"lane-independent"`, a younger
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
  it in the same cycle, but the read can leave.

So starting two lookups together does not keep their order.

This is how the cache behaved before the setting existed, and no other
setting causes it. Tag banks make it more likely, because they start lookups
that arrive together in different cycles. A configuration that enables
`TagBanks` should therefore normally choose `"last-stage-blocking"` or
`"global-stall"` for `DirPipelineStall`. The cache does not enforce that.
The arbitration windows keep same-line order only among the entries they see
in their own queue; they do not restore an order that the pipeline has
changed.

The bank pipelines carry no such hazard: a block is locked while a write to
it is in a bank, so two accesses whose order matters are never in a bank
pipeline together. `BankPipelineStall` is there to model the bank's timing
under backpressure.
