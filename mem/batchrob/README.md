# Batch reorder buffer

`batchrob.Comp` connects an upstream issuer of homogeneous memory batches to a
downstream unit that handles ordinary memory requests. A typical vector load
crosses these ports as follows:

| Port | Receives | Sends |
| --- | --- | --- |
| Top | `BatchReadReq`, `BatchWriteReq` | `BatchDataReadyRsp`, `BatchWriteDoneRsp` |
| Bottom | `DataReadyRsp`, `WriteDoneRsp` | `ReadReq`, `WriteReq` |
| Control | `memcontrolprotocol.Req` | `memcontrolprotocol.Rsp` |

Each Top envelope occupies one port slot. The ROB reserves one entry per member.
A group enters only when the remaining admission budget and the free entries
both fit the whole group. With width four, two pairs can enter in the same
tick. A pair followed by a triple leaves the triple queued until a later tick.
An empty group or one larger than either configured limit causes a panic.

Newly admitted members can issue that tick. The Bottom port sends individual
requests with fresh IDs in admission order and can send part of a group under
backpressure. Downstream replies can arrive in any order. The ROB checks a
reply's kind against its shadow request before recording completion.

Only the complete head group can retire. It needs sufficient remaining retirement
budget and one free Top port slot. Its envelope's `RspTo` identifies the original
request envelope. Its members match the original order and each member's `RspTo`
identifies the corresponding request. A singleton receives a one-member batch.
Admission, issue, downstream response processing, and retirement each have a
budget of `NumReqPerCycle` members per tick. Retirement precedes response
processing, so a reply arriving this tick can retire on the next one.

## Configuration

```go
spec := batchrob.DefaultSpec()
spec.BufferSize = 128
spec.NumReqPerCycle = 4
spec.Bottom = at.Ports.Top.AsRemote()
vectorROB := modeling.MakeBuilder[*batchrob.Comp](spec).
    WithSimulation(s).
    Build("VectorROB")
```

Bind Top, Bottom and Control with `BindPort` and connect them as usual. The
defaults are 1 GHz, 128 entries and four members per stage per tick.
Both `BufferSize` and `NumReqPerCycle` must be positive.

Pause freezes the data path. Drain finishes issuing every admitted member and
returns each complete group before acknowledging and pausing. Reset drops queued
input and all admitted members and closes their tracing tasks. Checkpoints preserve
group boundaries, pending shadow requests and partially completed responses.

See the [batch protocol](../batchmemprotocol/README.md) for construction and
trace parentage, and the [scalar ROB](../rob/README.md) for instruction or scalar
paths that exchange ordinary requests and replies.
