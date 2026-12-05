package broadcast

import "testing"

func TestPublishDropsForFullSubscriber(t *testing.T) {
	b := New[int]()
	fast, cancelFast := b.Subscribe(10)
	slow, cancelSlow := b.Subscribe(1)
	defer cancelFast()

	for i := 0; i < 5; i++ {
		b.Publish(i) // must not block on the slow subscriber
	}
	if got := len(fast); got != 5 {
		t.Fatalf("fast subscriber got %d values, want 5", got)
	}
	if got := <-slow; got != 0 {
		t.Fatalf("slow subscriber first value = %d, want 0", got)
	}

	cancelSlow()
	cancelSlow() // idempotent
	if _, ok := <-slow; ok {
		t.Fatal("channel should be closed after cancel")
	}
	if b.Len() != 1 {
		t.Fatalf("Len = %d, want 1", b.Len())
	}
	b.Publish(99) // must not panic after a subscriber left
}
