package dreamqueue

import "sync"

// statusChanges is a small, coalescing fan-out for dreaming-status invalidations.
// A subscriber has one buffered slot: a publish never waits for a websocket, and
// repeated changes collapse into one refresh. If a change arrives after the
// subscriber has received its slot, it goes into that slot again, so a refresh
// already in flight cannot hide a later change.
type statusChanges struct {
	mu          sync.Mutex
	nextID      uint64
	subscribers map[uint64]chan struct{}
}

func (n *statusChanges) subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	n.mu.Lock()
	if n.subscribers == nil {
		n.subscribers = map[uint64]chan struct{}{}
	}
	id := n.nextID
	n.nextID++
	n.subscribers[id] = ch
	n.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			n.mu.Lock()
			delete(n.subscribers, id)
			n.mu.Unlock()
		})
	}
}

func (n *statusChanges) publish() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, ch := range n.subscribers {
		select {
		case ch <- struct{}{}:
		default:
			// One pending invalidation is enough; the HTTP read after it sees
			// the latest committed state.
		}
	}
}

// StatusChanges subscribes to committed queue, run and round changes. The
// returned cancellation function is idempotent and safe to call from a
// websocket's cleanup path.
func (d *Driver) StatusChanges() (<-chan struct{}, func()) {
	if d == nil || d.Q == nil {
		return nil, func() {}
	}
	return d.Q.statusChanges.subscribe()
}

// NotifyStatusChanged invalidates status subscribers after a change outside
// the queue store, such as a successful dreaming-settings update.
func (d *Driver) NotifyStatusChanged() {
	if d == nil || d.Q == nil {
		return
	}
	d.Q.statusChanges.publish()
}
