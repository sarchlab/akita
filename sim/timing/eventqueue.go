package timing

import (
	"sort"
	"sync"
	"sync/atomic"
)

// eventQueue is a queue of events ordered by event time. Peek and Pop report
// whether an event was present; empty reads return nil, false.
type eventQueue interface {
	Push(evt Event)
	Pop() (Event, bool)
	Len() int
	Peek() (Event, bool)
}

// queuedEvent pairs an event with the sequence number it was assigned when
// pushed. Events at the same time are ordered by sequence — i.e. in schedule
// order (FIFO) — giving a total, deterministic order that is reproducible after
// a checkpoint is saved and restored.
type queuedEvent struct {
	event      Event
	seq        uint64
	background bool
}

func queueEvent(evt Event, seq uint64) queuedEvent {
	kind, ok := evt.(BackgroundEvent)
	return queuedEvent{event: evt, seq: seq, background: ok && kind.IsBackground()}
}

// eventHeap is a typed binary min-heap of queued events ordered by (time, seq).
// It is implemented directly rather than through container/heap so that pushing
// a queuedEvent never boxes it into an interface{} (which would allocate on
// every schedule).
type eventHeap []queuedEvent

func (h eventHeap) less(i, j int) bool {
	a, b := h[i], h[j]
	if a.event.Time() != b.event.Time() {
		return a.event.Time() < b.event.Time()
	}
	return a.seq < b.seq
}

func (h eventHeap) up(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if !h.less(i, parent) {
			break
		}
		h[i], h[parent] = h[parent], h[i]
		i = parent
	}
}

func (h eventHeap) down(i, n int) {
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && h.less(right, left) {
			smallest = right
		}
		if !h.less(smallest, i) {
			break
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}

// eventQueueImpl provides a thread-safe event queue.
type eventQueueImpl struct {
	sync.Mutex
	foreground *atomic.Int64 // shared across all parallel-engine queues

	events  eventHeap
	nextSeq uint64
}

// newEventQueue creates and returns a newly created EventQueue.
func newEventQueue(foreground *atomic.Int64) *eventQueueImpl {
	return &eventQueueImpl{foreground: foreground}
}

// Push adds an event to the event queue.
func (q *eventQueueImpl) Push(evt Event) {
	q.Lock()
	defer q.Unlock()
	entry := queueEvent(evt, q.nextSeq)
	q.events = append(q.events, entry)
	if !entry.background {
		q.foreground.Add(1)
	}
	q.nextSeq++
	q.events.up(len(q.events) - 1)
}

// Pop returns the next earliest event.
func (q *eventQueueImpl) Pop() (Event, bool) {
	q.Lock()
	defer q.Unlock()
	if len(q.events) > 0 && !q.events[0].background {
		q.foreground.Add(-1)
	}
	return popHeap(&q.events)
}

// Len returns the number of events in the queue.
func (q *eventQueueImpl) Len() int {
	q.Lock()
	defer q.Unlock()
	l := len(q.events)

	return l
}

// Peek returns the event in front of the queue without removing it from the
// queue.
func (q *eventQueueImpl) Peek() (Event, bool) {
	q.Lock()
	defer q.Unlock()
	if len(q.events) == 0 {
		return nil, false
	}
	return q.events[0].event, true
}

// Each heap entry holds the FIFO for one timestamp within a phase.
type timeBucket struct {
	at      VTimeInPicoSec
	entries []queuedEvent
	head    int
}

// unsafeEventQueue belongs to a single phase of the serial engine.
type unsafeEventQueue struct {
	foreground, count int
	// Keep the first event inline until a second push requires ordering.
	// The inline slot and the heap are never occupied together.
	single queuedEvent
	active map[VTimeInPicoSec]*timeBucket
	heap   []*timeBucket
	free   []*timeBucket
}

func newUnsafeEventQueue() *unsafeEventQueue {
	return &unsafeEventQueue{active: make(map[VTimeInPicoSec]*timeBucket)}
}

func (q *unsafeEventQueue) Push(evt Event) {
	e := queueEvent(evt, 0)
	if !e.background {
		q.foreground++
	}
	q.count++
	if q.count == 1 {
		q.single = e
		return
	}
	if q.single.event != nil {
		q.enqueue(q.single)
		q.single = queuedEvent{}
	}
	q.enqueue(e)
}

func (q *unsafeEventQueue) enqueue(e queuedEvent) {
	t := e.event.Time()
	b := q.active[t]
	if b == nil {
		b = q.addBucket(t)
	}
	if b.head > 0 && len(b.entries) == cap(b.entries) && b.head >= len(b.entries)/2 {
		n := copy(b.entries, b.entries[b.head:])
		clear(b.entries[n:])
		b.entries = b.entries[:n]
		b.head = 0
	}
	b.entries = append(b.entries, e)
}

func (q *unsafeEventQueue) addBucket(t VTimeInPicoSec) *timeBucket {
	var b *timeBucket
	if n := len(q.free); n > 0 {
		b = q.free[n-1]
		q.free[n-1] = nil
		q.free = q.free[:n-1]
	} else {
		b = &timeBucket{}
	}
	b.at = t
	q.active[t] = b
	i := len(q.heap)
	q.heap = append(q.heap, nil)
	for i > 0 {
		parent := (i - 1) / 2
		if q.heap[parent].at < t {
			break
		}
		q.heap[i] = q.heap[parent]
		i = parent
	}
	q.heap[i] = b
	return b
}

func (q *unsafeEventQueue) Pop() (Event, bool) {
	if q.count == 0 {
		return nil, false
	}
	e := q.single
	if e.event != nil {
		q.single = queuedEvent{}
	} else {
		b := q.heap[0]
		e = b.entries[b.head]
		b.entries[b.head] = queuedEvent{}
		b.head++
		if b.head == len(b.entries) {
			q.dropBucket(b)
		}
	}
	if !e.background {
		q.foreground--
	}
	q.count--
	return e.event, true
}

func (q *unsafeEventQueue) dropBucket(b *timeBucket) {
	delete(q.active, b.at)
	// Bound retained storage after a transient burst of events.
	if len(q.free) < 16 && cap(b.entries) <= 16384 {
		b.entries = b.entries[:0]
		b.head = 0
		q.free = append(q.free, b)
	}
	n := len(q.heap) - 1
	last := q.heap[n]
	q.heap[n] = nil
	q.heap = q.heap[:n]
	if n == 0 {
		return
	}
	i := 0
	for {
		child := 2*i + 1
		if child >= n {
			break
		}
		if child+1 < n && q.heap[child+1].at < q.heap[child].at {
			child++
		}
		if last.at < q.heap[child].at {
			break
		}
		q.heap[i] = q.heap[child]
		i = child
	}
	q.heap[i] = last
}

func (q *unsafeEventQueue) Len() int { return q.count }

func (q *unsafeEventQueue) Peek() (Event, bool) {
	if len(q.heap) == 0 {
		return q.single.event, q.count != 0
	}
	b := q.heap[0]
	return b.entries[b.head].event, true
}

func (q *unsafeEventQueue) snapshot() []Event {
	if q.single.event != nil {
		return []Event{q.single.event}
	}
	sorted := append([]*timeBucket(nil), q.heap...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].at < sorted[j].at })
	out := make([]Event, 0, q.count)
	for _, b := range sorted {
		for _, e := range b.entries[b.head:] {
			out = append(out, e.event)
		}
	}
	return out
}

// restore rebuilds an empty queue from a snapshot in pop order.
// Appending to each bucket preserves the original order among ties.
func (q *unsafeEventQueue) restore(events []Event) {
	for _, e := range events {
		q.Push(e)
	}
}

// popHeap removes and returns the earliest event from the heap.
func popHeap(h *eventHeap) (Event, bool) {
	events := *h
	n := len(events)
	if n == 0 {
		return nil, false
	}
	root := events[0].event

	events[0] = events[n-1]
	events[n-1] = queuedEvent{}
	events = events[:n-1]
	*h = events

	if len(events) > 0 {
		events.down(0, len(events))
	}

	return root, true
}
