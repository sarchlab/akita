# Proposed v5 task event subscriptions

A duration observer can compute a completed interval from a single `TaskEnded`
callback. Today it embeds `NopObserver` and registers for four events. The
tracker still dispatches the other three callbacks. Let observers register
the functions they use, while the simulation's tracker continues to own the
lifecycle of every task admitted by its source selection.

## Public API

Add the following to `sim/tasks`:

```go
type EventHandlers struct {
    TaskStarted    func(Task)
    TaskEnded      func(Task)
    TagAdded       func(Tag)
    MilestoneAdded func(Milestone)
}

func (t *Tracker) SubscribeEvents(h EventHandlers, scopes ...naming.Named)
```

Register a method directly, for example:

```go
tracker.SubscribeEvents(tasks.EventHandlers{TaskEnded: busy.TaskEnded}, cu)
```

Each non-nil field subscribes to one event. Registering several handlers in one
call gives them the same scopes and registration order. The tracker copies the
handlers at registration. An empty handler set is a programming error and
panics before registration, consistent with the existing nil-observer check.

Keep the exact v5 signatures of `Tracker.Subscribe`, `Observer`, and
`NopObserver`. The existing method accepts the same arguments, validates them
as today, and registers all four observer methods through the same internal
path. This includes external observers that embed `NopObserver` and override
any subset of its methods. Existing applications can upgrade and migrate one
call site at a time.

## Lifecycle and delivery

- On start, resolve parentage, assign the ID and timestamp, and save the
  admitted task once in the simulation's tracker. On end, resolve the ID,
  add the end time, and deliver the complete v5 `Task` to end subscribers.
  Subscription choices never suppress task creation, correlation, or event ID
  allocation. The producer-side selection introduced in #633 still applies.
- Keep subscription indexes for each event, organized by global, component,
  and port scopes. Index the callbacks during registration under the tracker
  lock. For an event, use its index and the existing ordered scope merge.
  Match against the starting owner even if another component ends the task.
  A subscription matching both a port and its component fires once. Two
  separate registrations each fire, in registration order, including when
  legacy and selective registrations are interleaved.
- Resolve subscribers at delivery time. An observer added after a start can
  receive the original interval at end. Earlier events are never replayed.
  Preserve the existing per-task ordering, synchronization and callback
  re-entry rules.
- Visualization keeps its four-event subscription throughout the run.
  Starting and stopping recording changes the DB observer's recording window.
  It can still write an end with the original start time and finish a task it
  was recording when the window closed. Tags and milestones retain their
  current window semantics.
- Checkpoint the same open records, scope identities and correlation data.
  Subscriptions belong to the rebuilt simulation. A restored end contains the
  saved ID, parent and start time; `Detail` is nil after restore as in v5.

## Adopting the API

| Consumer | Events to subscribe to | State it needs |
| --- | --- | --- |
| Average, total and busy time; kernel dispatch recorder | End | Aggregates, merged intervals or output rows. The tracker supplies both timestamps. |
| Cache/TLB hit-rate report | Tag | One count per tag name in each reported component. Repeated tags on one task each count. |
| General-purpose `TagCountTracer` | Start, tag, end | Its distinct-task count still needs per-task tag membership. Preserve its public counting semantics. |
| CPI stack | Start and end | Start can change the active stall attribution before the task ends. |
| DB visualization | All four | Recording-window state and observed tags and milestones. |

Migrate callers with proven event requirements first. For downstream tracers
that currently save starts, check whether seeing that start is itself a
condition for counting an end, especially across late registration and restore.
For example, MGPUSim's DRAM reporter currently ignores tasks whose starts it
missed. An end-only conversion needs to settle that reporting behavior and
handle missing restored detail. The Akita API can ship independently of this
migration.

## Acceptance for implementation

1. Compile an external-package legacy observer, a caller passing
   `[]naming.Named...`, and a consumer registering only an end function. Verify
   exact callback sequences for all four event kinds with mixed legacy and
   selective subscriptions, overlapping scopes, and repeated registrations.
2. Exercise late subscription, cross-owner completion, checkpoint restore and
   recording windows that open or close during a task. Validate original
   identity and interval, ordered delivery and zero calls to omitted handlers.
3. For downstream report migrations, compare MI300X Gaussian on marin before
   and after the change with identical flags. Check every report row and every
   kernel start/end exactly. Measure callback counts and repeated wall times
   separately with full reporting and kernel-only tracing.
