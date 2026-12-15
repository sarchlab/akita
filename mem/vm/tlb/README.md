# tlb — Translation Lookaside Buffer

Package `tlb` provides a translation lookaside buffer for the Akita simulation
framework. It is part of the virtual-memory subsystem: it caches recent
virtual-to-physical address translations so that repeated translations hit
locally, and forwards misses down to the MMU (or another translation provider).

## How It Works

The TLB is a set-associative cache of `vm.Page` entries keyed by `(PID, VAddr)`.
Translation requests arrive on the `Top` port as `addrtransprotocol.Req` messages and
flow through a fixed-latency pipeline before lookup:

1. **Insert / pipeline** — Incoming requests are accepted into a
   `queueing.FastPipeline` that imposes `Latency` cycles. Up to `NumReqPerCycle`
   requests move per tick. A latency of zero bypasses the pipeline. The TLB
   sleeps while requests only travel and ticks again when one is ready.
2. **Lookup** — On exit from the pipeline the request is looked up in the set
   selected by `vAddr / 2^Log2PageSize % NumSets`. The lookup stage normally
   accepts `NumReqPerCycle` requests each tick. Set `LookupWidth` to a smaller
   positive number to narrow that stage while retaining the input bandwidth
   and buffer capacity.
   - **Hit** (entry present and `Valid`): a `addrtransprotocol.Rsp` carrying the
     `vm.Page` is sent back on `Top`, and the matched way is marked
     most-recently-used.
   - **MSHR hit** occurs when a miss for this `(PID, VAddr)` is outstanding.
     By default the lookup joins that miss. With `StallOnMSHRHit` enabled,
     it waits at the head of the queue and retries when the translation
     returns. Lookups behind it wait in admission order across all lanes.
     `ReplayLatency` adds cycles between that response and the retry.
     Independent fills can still complete. A successful fill allows the
     waiting lookup to hit. A fault leaves it to retry as a miss.
   - **Miss**: an MSHR entry is allocated and a `addrtransprotocol.Req` is forwarded
     on the `Bottom` port to the translation provider resolved by
     the Spec routing value. A positive `MissIssueInterval` spaces successful
     downstream sends by at least that many cycles. Hits can still proceed
     before the next miss reaches the head.
3. **Fill / respond** — By default, responses on `Bottom` evict an LRU way, install
   the page, and replay every request queued in the matching MSHR entry back to
   `Top`. A fault response (`addrtransprotocol.Rsp.Fault`) is forwarded to the
   queued requests but not filled.

With `AllocateOnMiss`, each successful miss issue replaces the LRU way
with an invalid tag and marks it most recently used. The response makes
the matching tag valid without updating its replacement order a second
time. A fault leaves the tag invalid. If a younger allocation has displaced
the tag, the original requests still receive their responses and the newer
allocation remains intact. A pending lookup held by `StallOnMSHRHit` can
then miss again.

All five optional controls default to zero or false. `LookupWidth` limits
lookups per cycle independently of pipeline admission. Zero uses
`NumReqPerCycle`. Timing values are
nonnegative integers, and a nonzero `ReplayLatency` requires
`StallOnMSHRHit`. Checkpoints retain the active replay, issue deadlines and
reservations. Reset clears them. Issue and replay deadlines use absolute
simulation time, which continues to advance during a pause. A stalled
lookup may retry as soon as its translation is installed and its replay
deadline is reached. The original response may still be waiting to be
delivered. A faulted reservation remains invalid until replacement.

Replacement order within each set is tracked by `lruset.Set`; in-flight misses
are tracked by the shared `mshr` package.

## Key Types

- `Spec` — immutable configuration (frequency, geometry, latency, MSHR size).
- `State` — mutable runtime data: per-set blocks and LRU order, MSHR entries, the
  request pipeline, and flush bookkeeping. The TLB runs a small state machine:
  `enable`, `drain`, `pause`, and `flush`.
- `Resources` — empty. Routing uses `mem.AddressMapper` values in Spec (Bottom).
  Middleware calls their `Find` methods directly; Resources has no routing override.
- `Ports` — the `Top`, `Bottom`, and `Control` ports.
- `Middlewares` — `Ctrl` (control commands) and `TLB` (lookup, misses, and
  responses), run in that order every cycle.
- `Comp` — `ticking.Component[Spec, state, Resources, Ports, middlewares]`, a
  ticking component.

## Builder Pattern

```go
spec := tlb.DefaultSpec()
spec.NumSets = 64
spec.NumWays = 4
spec.NumMSHREntries = 8
spec.StallOnMSHRHit = true // Wait for a pending page before serving later lookups.
spec.Bottom.Destinations = []messaging.RemotePort{"MMU.Top"}

t := modeling.MakeBuilder[*tlb.Comp](spec).
    WithSimulation(sim).
    Build("L2TLB")
t.BindPort("Top", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 4, OutgoingCapacity: 4}).
    Build())
t.BindPort("Bottom", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 4, OutgoingCapacity: 4}).
    Build())
t.BindPort("Control", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 4, OutgoingCapacity: 4}).
    Build())
```

| Method | Description |
|---|---|
| `WithSimulation(r)` | Source of the engine and component registration (required) |
| `WithSpec(s)` | Full configuration; start from `DefaultSpec()` and tweak |
| `WithResources(Resources{})` | Optional empty Resources |
| `component.BindPort("Field", p)` | Bind each port after Build; its owner assigns the full name. |

## Ports

The system builder creates each port with `twowaybuffered.MakeBuilder`, choosing its
buffer sizes, and calls `component.BindPort("Field", port)` after Build.
After all connections are bound, `simulation.Initialize()` creates State and
middlewares and freezes the topology.

- **Top**: accepts `addrtransprotocol.Req`, returns `addrtransprotocol.Rsp`.
- **Bottom**: forwards `addrtransprotocol.Req` on a miss, receives `addrtransprotocol.Rsp`.
- **Control**: accepts `memcontrolprotocol.Req` (enable / drain / pause / flush / reset)
  and returns `memcontrolprotocol.Rsp` for flush and reset.

## Processing width and internal buffering

`NumReqPerCycle` sets lookup/pipeline width and the calculated output queue
capacity; the default is four and the width must be positive. The output queue
has no public capacity override. `NumSets` and `NumWays` specify TLB geometry;
`NumMSHREntries` independently sets the capacity for outstanding translation
misses.
