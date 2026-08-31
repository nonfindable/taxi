package services

import "sync"

// Event-driven dispatch: instead of polling ride_requests.status every second,
// a dispatch goroutine waits on a per-request channel that is closed the moment
// the request leaves PENDING (a driver accepts, or it is cancelled/expired). The
// caller ALSO keeps a fallback timeout, so a missed signal costs at most a little
// latency and can never hang a request — the correctness rule for this pattern.
//
// The registry is keyed by request id and holds a *set* of waiter channels, so
// the (pre-existing) possibility of more than one dispatch loop for the same
// request — radius expansion, a requeue — wakes every waiter, not just one.
var dispatchWaiters = struct {
	mu sync.Mutex
	m  map[string]map[chan struct{}]struct{}
}{m: make(map[string]map[chan struct{}]struct{})}

// registerDispatchWaiter returns a channel that is closed when
// signalDispatchChange(requestID) fires, plus a cancel func to unregister when
// the caller stops waiting. Register BEFORE re-reading status so a change that
// lands between the read and the wait still closes the (already-registered)
// channel — no lost wakeup.
func registerDispatchWaiter(requestID string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	dispatchWaiters.mu.Lock()
	set := dispatchWaiters.m[requestID]
	if set == nil {
		set = make(map[chan struct{}]struct{})
		dispatchWaiters.m[requestID] = set
	}
	set[ch] = struct{}{}
	dispatchWaiters.mu.Unlock()

	return ch, func() {
		dispatchWaiters.mu.Lock()
		if set := dispatchWaiters.m[requestID]; set != nil {
			delete(set, ch)
			if len(set) == 0 {
				delete(dispatchWaiters.m, requestID)
			}
		}
		dispatchWaiters.mu.Unlock()
	}
}

// signalDispatchChange wakes every dispatch loop waiting on requestID. Safe to
// call for a request with no waiters (a no-op), and safe to call more than once:
// the waiter set is removed under the lock before its channels are closed, so no
// channel is ever closed twice and cancel() after a signal is a no-op.
func signalDispatchChange(requestID string) {
	if requestID == "" {
		return
	}
	dispatchWaiters.mu.Lock()
	set := dispatchWaiters.m[requestID]
	delete(dispatchWaiters.m, requestID)
	dispatchWaiters.mu.Unlock()
	for ch := range set {
		close(ch)
	}
}
