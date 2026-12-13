package queueing

import "testing"

func TestSingleElementPopReusesSlot(t *testing.T) {
	b := MakeBuffer[*int](1)
	x := 42
	b.Push(&x)
	slot := &b.elements[0]
	if got, ok := b.Pop(); !ok || got != &x || *slot != nil {
		t.Fatal("pop should clear the last reference")
	}
	b.Push(&x)
	if &b.elements[0] != slot {
		t.Fatal("push allocated a new slot")
	}
}
