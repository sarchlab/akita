# rob — Reorder Buffer

Package `rob` provides a reorder-buffer component for the Akita simulation
framework. It restores in-order responses on top of a downstream memory unit
that may complete requests out of order. The reorder buffer forwards each
request from its `Top` port to a single bottom unit through its `Bottom` port,
tracks the resulting transactions in FIFO order, and releases responses to the
`Top` port strictly in the order the requests arrived.

## How It Works

The ROB services control first, retires ready head entries, records incoming
downstream replies, and then admits and issues requests. Each data stage has
a budget of `NumReqPerCycle` entries per tick. Newly admitted requests may
issue that tick. A reply recorded this tick can retire on the next tick.

Both `NumReqPerCycle` and `BufferSize` must be positive.
The top port accepts ordinary reads and writes, homogeneous read batches built
with `batchmemprotocol.NewReadReq`, and homogeneous write batches built with
`batchmemprotocol.NewWriteReq`. One envelope occupies one port slot. Admission reserves
one ROB entry per member and requires room and admission budget for the
entire batch. With width four, two pairs can enter in one tick; a pair
followed by a triple leaves the triple queued for the next tick. An empty
batch or one larger than the configured width or buffer capacity is an error.
Ordinary requests retain their existing backpressure behavior and wait on the
top port until they can also issue.

All downstream requests are individual reads or writes with fresh IDs. The ROB
issues in order, including when a batch needs several ticks to leave. A drain
continues issuing already admitted requests. The ROB matches incoming data
and write acknowledgments by shadow request ID and retains them until the
head can retire.

By default, each head entry returns an individual reply. Set
`spec.BatchResponses = true` to receive a single reply envelope per original
batch. The ROB waits until the whole head group is ready, the retirement
budget fits it, and the top port has one free outgoing slot. The envelope's
`RspTo` identifies the original batch; each member's `RspTo` identifies its
original request. Read batches receive `BatchDataReadyRsp`; write batches
receive `BatchWriteDoneRsp`. The ROB rejects a downstream acknowledgment of
the wrong kind before completing that entry. A batch of one receives a batch of one. An ordinary request
always receives an ordinary reply.

## Key Types

```go
type Comp = ticking.Component[Spec, state, modeling.None, Ports, middlewares]
```

- **Spec** configures `Freq`, `BufferSize` (maximum in-flight entries),
  `NumReqPerCycle`, `BatchResponses`, and the `Bottom` remote port.
- **State** stores ordered entries, pending shadows, response data, group
  boundaries and control progress. Checkpoints preserve partial issue and
  partially completed groups.

The reorder buffer references no shared resources, so its Resources type is
`modeling.None` and the system builder does not call `WithResources`.

## Builder Pattern

The reorder buffer is a ticking component (`modeling/ticking`). The system
builder builds it with `modeling.MakeBuilder[*rob.Comp](spec)`: configuration is supplied as a whole
through `WithSpec` (start from `DefaultSpec()`), and the port instances
with `component.BindPort` after Build. The system builder creates each port with
`twowaybuffered.MakeBuilder`, choosing its buffer sizes, and names it
`component.BindPort("Field", port)`, which assigns `<instance>.<field>` and registers the port.

```go
spec := rob.DefaultSpec()
spec.BufferSize = 256
spec.Bottom = dramPort.AsRemote()

reorderBuffer := modeling.MakeBuilder[*rob.Comp](spec).
    WithSimulation(sim).
    Build("ROB")
reorderBuffer.BindPort("Top", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 8, OutgoingCapacity: 8}).
    Build())
reorderBuffer.BindPort("Bottom", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 8, OutgoingCapacity: 8}).
    Build())
reorderBuffer.BindPort("Control", twowaybuffered.MakeBuilder().
    WithSimulation(sim).
    WithSpec(twowaybuffered.Spec{IncomingCapacity: 8, OutgoingCapacity: 8}).
    Build())

topPort := reorderBuffer.Ports.Top
```

### Builder Methods

| Method | Description |
|---|---|
| `WithSimulation(r)` | Source of the engine and component registration (required). |
| `WithSpec(s)` | Full configuration; start from `DefaultSpec()`. Set `Bottom` to the downstream port. |
| `component.BindPort("Field", p)` | Bind each port after Build; its owner assigns the full name. |

## Ports

- **Top** — accepts `memprotocol.ReadReq` and `memprotocol.WriteReq`, returns
  `memprotocol.DataReadyRsp` and `memprotocol.WriteDoneRsp` in arrival order.
  The [batch memory protocol](../batchmemprotocol/README.md) allows scalar
  replies or homogeneous response batches on this port.
- **Bottom** — sends shadow `memprotocol.ReadReq`/`memprotocol.WriteReq` to the `Bottom` and
  receives `memprotocol.DataReadyRsp`/`memprotocol.WriteDoneRsp`.
- **Control** — accepts `memcontrolprotocol.Req` for pause, drain, enable and reset, returns `memcontrolprotocol.Rsp`.
