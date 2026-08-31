package services

import (
	"sync"
	"testing"
	"time"
)

// signalDispatchChange must close a registered waiter's channel promptly.
func TestDispatchWake_SignalWakesWaiter(t *testing.T) {
	ch, cancel := registerDispatchWaiter("req-1")
	defer cancel()

	go signalDispatchChange("req-1")

	select {
	case <-ch:
		// woke as expected
	case <-time.After(time.Second):
		t.Fatal("waiter was not woken by signalDispatchChange")
	}
}

// A signal for a different request must NOT wake this waiter (per-request, not a
// global broadcast).
func TestDispatchWake_SignalIsPerRequest(t *testing.T) {
	ch, cancel := registerDispatchWaiter("req-A")
	defer cancel()

	signalDispatchChange("req-B") // different request

	select {
	case <-ch:
		t.Fatal("waiter for req-A woke on a signal for req-B")
	case <-time.After(50 * time.Millisecond):
		// correct: still blocked
	}
}

// cancel() must unregister so a later signal does not touch the channel, and a
// signal with no waiters is a harmless no-op.
func TestDispatchWake_CancelAndNoWaiterAreSafe(t *testing.T) {
	_, cancel := registerDispatchWaiter("req-x")
	cancel()
	// No panic / no close of an already-removed channel.
	signalDispatchChange("req-x")
	signalDispatchChange("never-registered")

	// Registry must be empty (no leak).
	dispatchWaiters.mu.Lock()
	n := len(dispatchWaiters.m)
	dispatchWaiters.mu.Unlock()
	if n != 0 {
		t.Fatalf("registry leaked %d request entries", n)
	}
}

// Multiple waiters for the same request (radius expansion / requeue can create a
// second dispatch loop) must all be woken by a single signal.
func TestDispatchWake_MultipleWaitersSameRequest(t *testing.T) {
	ch1, c1 := registerDispatchWaiter("req-multi")
	defer c1()
	ch2, c2 := registerDispatchWaiter("req-multi")
	defer c2()

	signalDispatchChange("req-multi")

	for i, ch := range []<-chan struct{}{ch1, ch2} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("waiter %d was not woken", i+1)
		}
	}
}

// Register/signal/cancel under concurrency must be race-free (run with -race) and
// never double-close a channel.
func TestDispatchWake_ConcurrentStress(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		id := "req-" + time.Now().Format("150405.000000000") // spread ids a bit
		go func(id string) {
			defer wg.Done()
			ch, cancel := registerDispatchWaiter(id)
			select {
			case <-ch:
			case <-time.After(100 * time.Millisecond):
			}
			cancel()
		}(id)
		go func(id string) {
			defer wg.Done()
			signalDispatchChange(id)
		}(id)
	}
	wg.Wait()

	dispatchWaiters.mu.Lock()
	n := len(dispatchWaiters.m)
	dispatchWaiters.mu.Unlock()
	if n != 0 {
		t.Fatalf("registry leaked %d entries after stress", n)
	}
}
