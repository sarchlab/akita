# Batched memory requests and replies

The requester sends `BatchReadReq` or `BatchWriteReq`. The responder can return
ordinary `memprotocol.DataReadyRsp` and `memprotocol.WriteDoneRsp` messages or
their grouped equivalents, `BatchDataReadyRsp` and `BatchWriteDoneRsp`.
A group occupies one transport slot. All members share the envelope's route.
Each retains its ID, byte count, response correlation, and concrete scalar
payload. The envelope's traffic size is the sum of its members' sizes.

Use the constructor for the scalar messages you have:

```go
group := batchmemprotocol.NewReadReq(s.NewID(), reads) // reads is []messaging.Msg
port.Send(group)
```

Use `NewWriteReq` for writes. Each constructor checks the kind of every member
and requires a nonempty batch. Allocate a fresh ID for every member and envelope.
Construct a grouped reply with `NewDataReadyRsp(s.NewID(), group.ID, replies)`
or `NewWriteDoneRsp`. Set each scalar reply's `RspTo` to the corresponding
request member's ID. An upstream requester can also accept individual replies.

Each of the four registered payloads has a `Members` slice of its own
concrete scalar kind. Use `member.Message(group.Src, group.Dst)` to obtain an
ordinary `messaging.Msg` for a single member. Checkpoints verify every member's
scalar type tag when decoding it.

For tracing, start a `req_out` on the sender for each member and for its
envelope before sending. The envelope task parents the transport and buffer
tasks for the outgoing group and its grouped reply. Each member task parents
its corresponding ROB `req_in`. End each member task when its reply arrives
and the envelope task once the entire group has completed.
