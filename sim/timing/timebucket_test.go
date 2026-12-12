package timing

import (
	"math/rand"
	"sync/atomic"
	"testing"
)

func TestBucketDifferential(t *testing.T) {
	for _, window := range []int{1, 3, 5000} {
		gen := rand.New(rand.NewSource(451))
		q := newUnsafeEventQueue()
		var fg atomic.Int64
		ref := newEventQueue(&fg)
		for i := 0; i < 40000; i++ {
			if i%1000 == 500 {
				snap := q.snapshot()
				q = newUnsafeEventQueue()
				q.restore(snap)
			}
			if i < 30000 && (gen.Intn(2) == 0 || q.Len() == 0) {
				e := MakeEventBase(uint64(i), VTimeInPicoSec(gen.Intn(window)), "x")
				e.Background = gen.Intn(3) == 0
				q.Push(e)
				ref.Push(e)
			} else {
				a, ok := q.Pop()
				b, want := ref.Pop()
				if a != b || ok != want {
					t.Fatalf("%d Pop %#v %#v", i, a, b)
				}
			}
			a, ok := q.Peek()
			b, want := ref.Peek()
			if a != b || ok != want || q.Len() != ref.Len() || int64(q.foreground) != fg.Load() {
				t.Fatal(i)
			}
		}
	}
}
