# Memory Agent Control Protocol

A uniform request/response protocol that lets external code start, stop,
quiesce, and reset every memory agent in Akita — caches, TLBs, MMU,
GMMU, MMU cache, address translator, ROB, ideal memory controller,
DRAM, simple banked memory, and the datamover — through one message
type on one well-known port.

The protocol primitives live in `mem/memcontrolprotocol/protocol.go`. The reusable state
enum, support matrix, and a `*testing.T` conformance harness live in
`mem/memcontrolprotocol/` (see [`mem/memcontrolprotocol/README.md`](memcontrolprotocol/README.md)).

Every memory agent implements its supported subset of the protocol. The
support matrix and the [per-component behavior](#per-component-behavior)
below describe the implemented state.

## TL;DR

- Every memory agent exposes a port named `Control`.
- That port carries `memcontrolprotocol.Req` in and `memcontrolprotocol.Rsp` out (by
  value, not pointers — handlers type-assert `msg.Payload.(memcontrolprotocol.Req)`).
- The request's `Command` field is one of eight verbs.
- The component runs the verb and replies on the same port.
- Running caches process address-filtered maintenance asynchronously. Paused
  caches acknowledge Invalidate synchronously.
- A component that does not implement a verb still replies, with
  `Success: false, Error: "unsupported"`.

## The eight verbs

Four verbs are **universal** — every memory agent supports them. Four
are **conditional**: Invalidate and Flush are supported by the agents
that hold private cache-of-memory state, Hold and Release by the agents
that translate accesses (address translators).

| Verb           | Universal? | What it does                                                                                                                            | Ack timing |
| -------------- | ---------- | --------------------------------------------------------------------------------------------------------------------------------------- | ---------- |
| **Pause**      | ✓          | Stop accepting new traffic and stop scheduling internal work. In-flight transactions stay where they are.                                | Sync       |
| **Drain**      | ✓          | Stop accepting new traffic; let in-flight transactions finish; end in the paused state.                                                  | Async      |
| **Enable**     | ✓          | Resume processing from paused.                                                                                                          | Sync       |
| **Reset**      | ✓          | Hard reset to post-build state: drop in-flight, clear queues, clear private caches, drain Top/Bottom queues. Legal from any state.       | Sync       |
| **Invalidate** | conditional | Drop entries from private cache state without writeback. Running data caches require an address filter (`Range` or nonempty `Addresses`). Other agents require Pause or Drain. | Async while running, otherwise sync       |
| **Flush**      | conditional | Write dirty private state back to backing memory. Clean entries stay valid. A running writeback cache accepts an address filter.                   | Async      |
| **Hold**       | conditional | Make the accesses to the pages of `Range` or `Addresses` (of `PID`) wait; other pages are not affected. Legal in any state, also during a Drain; does not block later verbs. | Async      |
| **Release**    | conditional | Send the accesses that wait on the pages of `Range` or `Addresses` for translation again, in arrival order. Legal in any state, also during a Drain. | Sync       |

### Sync vs async, more precisely

- **Sync** means the component sends the response in the same tick it
  receives the request. The caller sees `Success: true` (or
  `Success: false` for unsupported/illegal-state) on the very next
  outgoing message.
- **Async** means the request is accepted silently. The component
  acknowledges by sending the response when the underlying work is
  finished — Drain when all in-flight transactions have drained, Flush
  when all dirty data has been written back, Hold when no issued access
  to the held pages is outstanding, no translation of them is in
  flight, and every earlier Hold of one of the pages has been
  acknowledged.

### Why no `PauseAfter`/`InvalidateAfter`/`DiscardInflight`

The old `Req` carried modifier flags that encoded compound
operations: "Flush, then pause", "Flush, then invalidate", "Flush, but
discard in-flight rather than wait for it." These are now sequenced by
the caller:

| Old compound                                                  | New sequence                          |
| ------------------------------------------------------------- | ------------------------------------- |
| `Flush{PauseAfter: true}`                                     | `Drain` → `Flush` (stays paused)      |
| `Flush{InvalidateAfter: true}`                                | `Drain` → `Flush` → `Invalidate`      |
| `Flush{DiscardInflight: true, InvalidateAfter: true}`         | `Pause` → `Reset`                     |

The primitives compose. The protocol stays small.

## Conventions

1. **One control port per component.** Every memory agent exposes a
   port named `Control`. It carries `memcontrolprotocol.Req` in and
   `memcontrolprotocol.Rsp` out (by value). Workload requests (reads, writes,
   translations, data-move requests) use other ports (`Top`,
   `Bottom`, `Inside`, `Outside`, etc.), never `Control`.
2. **Component-owned execution states.** Each component defines its private
   control-state representation. The protocol defines observable guarantees,
   not a shared enum. Reset returns the component to its enabled behavior;
   implementations may use their own intermediate drain or flush stages.
3. **Unsupported verbs always reply.** A component that does not
   implement a verb sends `Rsp{Command: <verb>, Success:
   false, Error: memcontrolprotocol.ErrUnsupported}`. It never panics on a
   well-formed verb.
4. **Illegal-state verbs reply with a reason.** A running writeback cache accepts address-filtered Invalidate and Flush, and a running writethrough cache accepts address-filtered Invalidate. Other supported Invalidate and Flush requests require Pause or completed Drain. Issuing those while enabled returns `Success: false,
   Error: memcontrolprotocol.ErrMustBePausedOrDrained`.
5. **Control commands are processed serially.** A component handles one
   control command at a time, to completion, before it dequeues the next.
   While a Drain, Flush, or running Invalidate is in progress, the next command
   stays queued on the `Control` port until the earlier command acks.
   After running maintenance acks, accesses it deferred re-enter the ordinary
   directory input in arrival order before the cache accepts another command. There is
   no priority or preemption: a Reset queued behind an in-flight Drain
   waits for the Drain to finish and ack, then runs. Hold and Release are
   the exceptions: they are accepted while a Drain is in progress, because
   a Drain waits for the held accesses and only a Release lets them go.
   Issuing a new control
   command before the previous one has acked is therefore safe — it is
   buffered, not dropped — but the sender must wait for each ack to know
   when the command took effect.
6. **Control is serviced before the data path.** Within a single tick a
   component handles control messages before advancing its data pipeline,
   so a synchronous verb (Pause/Reset) takes effect that same tick before
   any further Top/Bottom traffic or in-flight work advances.
7. **Verbs are idempotent.** Pause-when-Paused, Enable-when-Enabled,
   and Drain-when-Paused all succeed without side effects.

## Wire format

```go
type Command int

const (
    CmdPause Command = iota
    CmdDrain
    CmdEnable
    CmdReset
    CmdInvalidate
    CmdFlush
    CmdHold
    CmdRelease
)

type AddressRange struct {
    Start uint64 // First byte.
    End   uint64 // One past the last byte; greater than Start.
}

type Req struct {
    Command   Command
    Addresses []uint64     // Deprecated: use HasRange and Range.
    PID       vm.PID       // Invalidate / Flush filter (zero = all PIDs); Hold / Release process.
    HasRange  bool         // Range is the address filter or the pages.
    Range     AddressRange // Must be the zero value unless HasRange is set.
}

type Rsp struct {
    Command Command
    Success bool
    Error   string // Empty on success. memcontrolprotocol.ErrUnsupported,
                   // memcontrolprotocol.ErrMustBePausedOrDrained,
                   // memcontrolprotocol.ErrCanceledByReset,
                   // memcontrolprotocol.ErrInvalidRange, or
                   // memcontrolprotocol.ErrAmbiguousAddressing on failure.
}
```

`Addresses`, `HasRange`, `Range`, and `PID` are only meaningful for
`CmdInvalidate`, `CmdFlush`, `CmdHold`, and `CmdRelease`. For the other verbs,
and for a verb that the component does not support, they are ignored.

### Addressing

A request names addresses in one of two ways.

- **Range** (`HasRange: true`). `Range` is the half-open byte interval
  `[Start, End)`. It selects every cache line or page that it intersects, so
  its endpoints need no alignment: a range of one byte selects the line or the
  page of that byte, and an `End` on a line or page boundary does not select
  the line or page that starts there. `End` is exclusive, so a range cannot
  include the byte at address 2^64 - 1.
- **Addresses** (deprecated). Each address selects the line or the page that
  contains it. For Invalidate and Flush, an empty list with no range selects
  every entry; for Hold and Release it selects nothing. This meaning is
  unchanged. Akita v6 will address by range only and remove `Addresses`; a v6
  request for every entry will name the whole range.

`PID` combines with both in the same way.

A component that supports the verb checks the addressing before anything else,
in every control state, and answers a request that is not valid at once with
`Success: false` and no effect:

| Request                                         | `Error`                  |
| ----------------------------------------------- | ------------------------ |
| `HasRange` with `End <= Start`, including `[0, 0)` | `ErrInvalidRange`        |
| A nonzero `Range` without `HasRange`             | `ErrInvalidRange`        |
| `HasRange` with a nonempty `Addresses`           | `ErrAmbiguousAddressing` |

A range is never expanded into its lines or pages, so a range of nearly the
whole address space costs a component work and state bounded by its own size.
See the per-component notes for what each one does.

## Support matrix (final state)

|                              | Pause | Drain | Enable | Reset | Invalidate | Flush | Hold | Release |
| ---------------------------- | ----- | ----- | ------ | ----- | ---------- | ----- | ---- | ------- |
| `cache/writeback`            | ✓     | ✓     | ✓      | ✓     | ✓          | ✓     | —    | —       |
| `cache/writethrough`    | ✓     | ✓     | ✓      | ✓     | ✓          | no-op | —    | —       |
| `vm/tlb`                     | ✓     | ✓     | ✓      | ✓     | ✓          | —     | —    | —       |
| `vm/mmuCache`                | ✓     | ✓     | ✓      | ✓     | ✓          | —     | —    | —       |
| `vm/mmu`                     | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |
| `vm/gmmu`                    | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |
| `vm/addresstranslator`       | ✓     | ✓     | ✓      | ✓     | —          | —     | ✓    | ✓       |
| `rob`                        | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |
| `batchrob`                     | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |
| `idealmemcontroller`         | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |
| `dram`                       | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |
| `simplebankedmemory`         | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |
| `datamover`                  | ✓     | ✓     | ✓      | ✓     | —          | —     | —    | —       |

Legend: **✓** = supported; **no-op** = supported (verb succeeds) but
does no work; **—** = unsupported (replies `Success: false,
Error: "unsupported"`).

The matrix corresponds directly to the `VerbSupport` each component
declares to `memcontroltest.RunContract`:

- `cache/writeback`, `cache/writethrough` → `memcontroltest.CacheLike()`
  (Universal + Invalidate + Flush).
- `vm/tlb`, `vm/mmuCache` → `memcontroltest.TranslationCacheLike()`
  (Universal + Invalidate; Flush is **not** supported because
  translations are never dirty).
- `vm/addresstranslator` → `memcontroltest.TranslatorLike()`
  (Universal + Hold + Release).
- everyone else → `memcontroltest.Universal()` (Pause, Drain, Enable, Reset).

`mshr` is not in the matrix — it is a substructure of a cache, not a
component. Its state is part of the enclosing cache and is wiped by the
cache's Reset.

`Flush` on the writethrough cache is a *supported* verb (the matrix
declares it via `CacheLike()`), but it is a no-op because writethrough
holds no dirty data: it acks `Success: true` immediately. Callers can
therefore issue Flush uniformly across paused cache types.

## Per-component behavior

This section records how each agent actually implements its verbs. The
universal verbs share a common shape everywhere, so it is stated once
here and only the component-specific details are repeated below:

- **Pause** (sync) sets the component to its paused state immediately;
  the data path stops accepting new traffic from its workload ports.
  In-flight work is frozen, not discarded.
- **Enable** (sync) returns the component to its running state and
  resumes processing. Traffic that queued while paused is processed once
  the data path runs again, not discarded.
- **Reset** (sync) is a hard reset: it discards in-flight transactions
  and internal queues and returns the component to its freshly-built
  shape. What exactly each component wipes (and deliberately preserves)
  is listed below.
- **Drain** (async) stops accepting new traffic, lets in-flight work
  finish, and acks once the component is quiescent — landing in the
  paused state. The per-component entry gives the exact quiescence
  condition.

Unsupported verbs reply `Success: false, Error: "unsupported"`.
Invalidate and Flush outside the supported states reply `Success: false,
Error: "must be paused or drained"`.

### Memory controllers

**`idealmemcontroller`** — `Universal`; state in `State.ControlState`
(a private component-local type).
- Drain acks once `len(State.InflightTransactions) == 0`.
- Reset discards `InflightTransactions`.

**`dram`** — `Universal`; `State.ControlState`.
- Drain acks once `len(State.Transactions) == 0`.
- Reset clears `Transactions`, rebuilds the sub-transaction queue,
  command queues, and per-bank states, and resets the refresh counters.

**`simplebankedmemory`** — `Universal`; `State.ControlState`.
- Drain acks once every bank's pipeline is empty, including requests whose
  responses are blocked in the final stage.
- Pause freezes pipeline time; the paused cycles do not count toward latency.
- Reset rebuilds all banks (fresh pipelines).

### Virtual-memory agents

**`vm/mmu`** — `Universal`; `State.ControlState`.
- Drain acks once `WalkingTranslations` is empty.
- Reset clears the in-flight walks and pending page-table-walker removals,
  and drains the Top port. The **shared page table** (owned by the
  simulation) is deliberately not touched.

**`vm/gmmu`** — `Universal`; `State.ControlState`.
- Drain acks once `WalkingTranslations` and `RemoteMemReqs` are empty.
- Reset clears in-flight walks and outstanding remote memory requests;
  the shared page table is not touched.

**`vm/addresstranslator`** — `TranslatorLike`; `State.ControlState`.
- Drain acks once `Transactions`, `InflightReqToBottom`, `HeldReqs`, and
  `ReplayReqs` are empty. Held and faulted accesses therefore need a
  Release, which is accepted while draining; the released accesses are
  translated again during the Drain.
- Reset clears them and the held pages, and drains the
  Top/Bottom/Translation ports. The Holds that are not acknowledged yet
  are canceled: after the Reset ack, each is answered with `Success:
  false, Error: memcontrolprotocol.ErrCanceledByReset`, in arrival order.
  These answers precede the successful ack of a valid Hold that arrives
  after the Reset. A Hold or a Release whose addressing is not valid is
  still answered at once (see below), so its failure can precede them.
- Hold marks the pages held. A new access to a held page waits in the
  held list without being translated; an access whose translation
  arrives after the Hold waits too. The held list uses no transaction
  slot, so accesses to other pages keep flowing. The Hold acks once no
  issued access to the pages is outstanding, no translation of them
  is in flight, and the earlier Holds that share a page with it have
  acked. Several Holds may wait at once, and the verbs after a
  Hold are processed while it waits. A range Hold holds every page that the
  range intersects. It is kept as an interval (`State.HeldRanges`), and the
  overlapping intervals of a process are merged. The pages stay held after
  the ack, until a Release.
- Hold acks keep the arrival order only among the Holds that share a page.
  Two Holds share a page when they have the same `PID` and select a common
  page. Pages of the translator's page size (`Spec.Log2PageSize`) are
  compared, not bytes, for every combination of `Range` and `Addresses`: a
  range and an address that name different bytes of one page share it, and
  a range whose `End` is on a page boundary does not share the page that
  starts there. A range is compared by its first and last page and is never
  expanded into its pages.
  - A Hold acks only after every earlier Hold that shares a page with it
    has acked, also when that earlier Hold is drained itself and only waits
    for a Hold before it.
  - A Hold that shares no page with the earlier Holds that still wait acks
    as soon as its own pages are drained, before them. A requester
    therefore matches Hold acks by `RspTo`, not by the order of its
    requests.
  - A full `Control` port delays the acks, not the Holds: the Holds are
    still accepted and their pages held, and the delayed acks are sent in
    arrival order when the port has room. The number of waiting Holds is
    not limited.
- Release clears the pages, both held and faulted (a translation
  answered with `addrtransprotocol.Rsp.Fault`), and sends their waiting
  accesses for translation again in arrival order. Releasing a page
  whose Hold has not acked is a protocol error. A Release need not repeat the
  addressing of the Hold: a range Release clears the pages held by address
  and the faulted pages in the range, and a Release of part of a held range,
  by range or by address, leaves the other pages of the range held.
- A Hold or a Release whose addressing is not valid is answered at once, also
  when earlier Holds are not acknowledged yet.
- A Release clears the `Faulted` mark only for the fault responses that
  have already arrived. A fault response still on its way through the TLBs
  marks the page again after the Release, and its access then waits for
  another Release. The fault response travels MMU → L2 TLB → L1 TLB →
  translator, while the `addrtransprotocol.PageFault` notification goes
  to the fault handler directly, so a Release can overtake the response.
  A fault handler must order the two, for example by sending a Hold of the
  page before the Release: the Hold acks only after the translation in
  flight has returned.

**`vm/tlb`** — `TranslationCacheLike` (Invalidate, no Flush); state is a
string in `State.TLBState` (`enable`/`pause`/`drain`).
- Drain lets the data path finish resolving in-flight misses (the MSHR
  empties and the final translation response is sent to the top) before
  the async ack.
- Reset is a hard reset to the freshly-built shape: it discards the MSHR
  (in-flight misses) and re-initializes the sets and pipeline, so cached
  translations and staged work are dropped.
- Invalidate marks cached entries matching the address (the pages of
  `Range` or `Addresses`) and `PID` filter invalid (empty filter = all). No
  writeback — translations are never dirty.
- Flush is unsupported.

**`vm/mmuCache`** — `TranslationCacheLike`; string state in
`State.CurrentState`.
- Drain lets the data path forward/quiesce queued work, then acks.
- Reset drains the ports and re-initializes the cache table, returning it
  to its freshly-built empty state.
- Invalidate drops cached page-walk entries matching the filter. Because
  the cache stores per-level VPN segments, an address filter can also
  drop sibling pages that share an upper-level segment — this is safe
  over-invalidation (it only forces re-walks), never incorrect. A range
  drops what the list of its pages would drop: at each level, the segments
  of the pages that the range intersects. It is computed from the two ends
  of the range in one pass over the cached blocks.
- Flush is unsupported.

### Caches

While running, both data caches accept Invalidate with an address filter: a
range or a nonempty address list.
The writeback cache also accepts address-filtered Flush. The cache aligns and
deduplicates addresses and sends a lookup for each distinct line through the
directory pipeline. A range of no more lines than the cache has sets does the
same for its lines, in ascending order, so it costs what the list of those
lines costs. A larger range sends one lookup per set instead, in set order,
and each lookup handles the lines of the range that reside in that set; the
work and the checkpointed state are bounded by the number of sets, whatever
the size of the range. PID zero matches all address spaces. A nonzero PID targets
only that address space. Other PIDs can access the same line address, and the
write buffer forwards data only for matching PID and address. Older matching reads
and stores finish first. Later matching accesses wait until the control ACK can
be sent. Other lines continue through the shared queues and pipeline. The
writeback cache also waits for lower-memory ACKs for matching evictions, even
when the victim has already left the directory. To preserve data when removing
a line, issue Flush, wait for its ACK, then issue Invalidate.

**`cache/writeback`** — `CacheLike`; state in `State.CacheState` (an int
holding `cacheState`: running / paused / draining / pre-flushing /
flushing).
- Drain acks once the cache is quiescent: no live (non-`Removed`)
  transactions, the write buffer is empty, and every per-bank in-flight
  counter is zero.
- Reset resets the directory and MSHR and clears all transactions,
  stage/bank buffers, pipelines, and flusher state.
- Invalidate drops blocks matching the address (the lines of `Range` or
  `Addresses`) and `PID` filter **without writeback** — dirty data is discarded silently,
  so Flush first if it must survive.
- Flush (async) writes back the dirty blocks matching the filter and
  marks exactly those clean; clean lines and blocks outside the filter
  stay valid.

**`cache/writethrough`** — `CacheLike`; two bools `State.IsPaused`
and `State.IsDraining`.
- Drain acks once every transaction is retired (`Removed`).
- Reset resets the directory and MSHR and clears transactions and
  buffers.
- Invalidate drops matching blocks (always clean; no writeback).
- Flush is a no-op while paused and acks `Success` immediately (no dirty data).
  Its addressing is still checked.

### Others

**`rob`** — `Universal`; `State.ControlState`. Pause freezes the
pipeline.
- Drain acks once `State.Transactions` is empty.
- Reset discards all in-flight transactions (releasing their receiver
  task IDs for tracing) and drains the Top/Bottom ports.

**`batchrob`** — `Universal`. Pause freezes admission, pending issue and retirement.
Drain finishes issuing the admitted members and returns their complete groups before
acknowledging. Reset discards both admitted and pending work and drains queued input.

**`datamover`** — `Universal`; `State.ControlState`.
- Drain acks once all accepted transfers finish (`State.Transactions` is empty).
- Reset discards all accepted transfers and their buffered data and drains the
  Top/Inside/Outside ports.

## Protocol constants and internal test helpers

```go
import "github.com/sarchlab/akita/v5/mem/memcontrolprotocol"

// Built-in tests only: mem/internal/memcontroltest.
// Per-component declaration of which verbs are supported.
memcontroltest.VerbSupport{...}
memcontroltest.Universal()                  // {Pause, Drain, Enable, Reset}
memcontroltest.CacheLike()                  // Universal + Invalidate + Flush
memcontroltest.TranslationCacheLike()       // Universal + Invalidate
memcontroltest.TranslatorLike()             // Universal + Hold + Release

// Verb classification.
memcontroltest.IsSyncVerb(memcontrolprotocol.CmdPause)     // true

// Error string constants on Rsp.
memcontrolprotocol.ErrUnsupported
memcontrolprotocol.ErrMustBePausedOrDrained
memcontrolprotocol.ErrCanceledByReset
```

## Implementing the protocol in a new component

1. Add a `Control` field to the component's `Ports` struct, tagged with the
   responder role; the system builder creates the port and binds it after Build:
   ```go
   type Ports struct {
       // ...
       Control messaging.Port `akita:"role=github.com/sarchlab/akita/v5/mem/memcontrolprotocol.responder"`
   }

   // during assembly:
   comp := modeling.MakeBuilder[*mycomp.Comp](mycomp.DefaultSpec()).
       // ...
       Build("MyComp")

   ```
2. Define a private control-state type in the component and store it in its
   checkpointed State. Its representation is not part of the protocol.
3. Add a control middleware that peeks the `Control` port, dispatches
   on `req.Command`, mutates `State.ControlState`, and sends the
   response per the sync/async timing rules.
4. For any verb you do not implement, reply with
   `Rsp{Success: false, Error: memcontrolprotocol.ErrUnsupported}`.
5. For Akita's built-in tests, declare the component's support matrix via a `VerbSupport` helper
   (`Universal()`, `CacheLike()`, or a literal).
6. Akita's built-in tests use the internal harness:
   ```go
   func TestControlContract(t *testing.T) {
       memcontroltest.RunContract(t, "mycomp", buildMyComp,
           memcontroltest.Universal())
   }
   ```
   External components cannot import `memcontroltest`. Their tests should send
   `memcontrolprotocol.Req` values through the Control port and check the
   resulting `Rsp` values against the same protocol guarantees.
7. Add component-specific behavior tests separately — the contract
   harness only enforces the protocol surface (verb roundtrip, ack
   timing, supported/unsupported response shape). It does **not** check
   that Reset actually wiped the directory, that Flush actually wrote
   dirty data, etc. Those are component-internal invariants and belong
   in the component's own test file.

## Conformance harness: `memcontroltest.RunContract`

```go
func RunContract(
    t *testing.T,
    name string,
    build memcontroltest.BuildFunc, // func() *memcontroltest.Harness
    matrix memcontroltest.VerbSupport,
)

type Harness struct {
    Comp        Controllable      // timing.Handler + Name(); driven by ticking.Events
    Sim         modeling.Simulation // the component's simulation; IDs come from it
    Ctrl        messaging.Port    // the component's Control port
    IsQuiescent func() bool       // optional, checked after Drain and Reset
    Teardown    func()            // optional, called after each subtest
}
```

For each of the eight verbs and the invalid zero command, the harness:

- rebuilds the component fresh (verb tests are independent of each
  other),
- delivers a `Req` for that verb to `Ctrl`,
- ticks the component until a `Rsp` comes out (or a tick budget
  expires — 64 ticks for sync verbs and unsupported verbs, 4096 ticks
  for async verbs),
- asserts `Command`, `RspTo`, `Success`, and `Error` match the protocol
  for `(verb, supported?)`.

A failure in any verb is reported as a separate subtest, so the output
points at exactly which verb the component handles wrong.

## See also

- `mem/memcontrolprotocol/protocol.go` — the request/response type definitions.
- [`mem/memcontrolprotocol/README.md`](memcontrolprotocol/README.md) — the `memcontrolprotocol` package
  overview (messages, verbs, and errors).
- `mem/memcontrolprotocol/errors.go` — conventional response errors.
- `mem/internal/memcontroltest/support.go` — built-in test support matrices.
- `mem/internal/memcontroltest/contract.go` — the internal `RunContract` harness.
