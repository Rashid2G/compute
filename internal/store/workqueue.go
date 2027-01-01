package store

import (
	"context"
	"sync"
	"time"
)

const (
	defaultBackoffBase = 50 * time.Millisecond
	defaultBackoffMax  = 30 * time.Second
)

// WorkQueue is a deduplicating, rate-limited FIFO work queue with Kubernetes
// client-go in-flight dirty-key semantics.
type WorkQueue[K comparable] struct {
	mu           sync.Mutex
	queue        []K
	dirty        map[K]struct{}
	processing   map[K]struct{}
	failures     map[K]int
	timers       map[K]*time.Timer
	baseDelay    time.Duration
	maxDelay     time.Duration
	shuttingDown bool

	notifyCh   chan struct{}
	shutdownCh chan struct{}
}

// NewWorkQueue creates a WorkQueue with default exponential backoff (50ms up to 30s).
func NewWorkQueue[K comparable]() *WorkQueue[K] {
	return NewWorkQueueWithBackoff[K](defaultBackoffBase, defaultBackoffMax)
}

// NewWorkQueueWithBackoff creates a WorkQueue with custom exponential backoff bounds.
func NewWorkQueueWithBackoff[K comparable](baseDelay, maxDelay time.Duration) *WorkQueue[K] {
	if baseDelay <= 0 {
		baseDelay = defaultBackoffBase
	}
	if maxDelay < baseDelay {
		maxDelay = baseDelay
	}
	return &WorkQueue[K]{
		dirty:      make(map[K]struct{}),
		processing: make(map[K]struct{}),
		failures:   make(map[K]int),
		timers:     make(map[K]*time.Timer),
		baseDelay:  baseDelay,
		maxDelay:   maxDelay,
		notifyCh:   make(chan struct{}, 1),
		shutdownCh: make(chan struct{}),
	}
}

// Add marks key as needing processing. If key is already queued or in-flight,
// it is deduplicated; an in-flight dirty key is re-enqueued immediately upon Done(key).
func (q *WorkQueue[K]) Add(key K) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.addLocked(key)
}

func (q *WorkQueue[K]) addLocked(key K) {
	if q.shuttingDown {
		return
	}
	if _, exists := q.dirty[key]; exists {
		return
	}
	q.dirty[key] = struct{}{}
	if _, inFlight := q.processing[key]; inFlight {
		return
	}
	q.queue = append(q.queue, key)
	q.signalLocked()
}

// AddAfter schedules key to be added after delay.
func (q *WorkQueue[K]) AddAfter(key K, delay time.Duration) {
	if delay <= 0 {
		q.Add(key)
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	q.addAfterLocked(key, delay)
}

func (q *WorkQueue[K]) addAfterLocked(key K, delay time.Duration) {
	if q.shuttingDown {
		return
	}

	if prev, ok := q.timers[key]; ok {
		prev.Stop()
	}

	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		current, ok := q.timers[key]
		if !ok || current != t {
			// Superseded by a newer timer or cancelled during shutdown.
			return
		}
		delete(q.timers, key)
		q.addLocked(key)
	})
	q.timers[key] = t
}

// AddRateLimited schedules key using exponential backoff starting at baseDelay up to maxDelay.
func (q *WorkQueue[K]) AddRateLimited(key K) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delay := q.nextBackoffLocked(key)
	if delay <= 0 {
		q.addLocked(key)
		return
	}
	q.addAfterLocked(key, delay)
}

func (q *WorkQueue[K]) nextBackoff(key K) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.nextBackoffLocked(key)
}

func (q *WorkQueue[K]) nextBackoffLocked(key K) time.Duration {
	q.failures[key]++
	exp := q.failures[key] - 1

	delay := q.baseDelay
	for i := 0; i < exp; i++ {
		if delay >= q.maxDelay/2 {
			return q.maxDelay
		}
		delay *= 2
	}
	if delay > q.maxDelay {
		return q.maxDelay
	}
	return delay
}

// Forget resets the rate-limiting failure counter for key.
func (q *WorkQueue[K]) Forget(key K) {
	q.mu.Lock()
	delete(q.failures, key)
	q.mu.Unlock()
}

// Get blocks until an item is ready, the queue is shut down, or ctx is cancelled.
// It returns (item, true) when an item is dequeued, or (zero, false) when shut down or ctx expires.
func (q *WorkQueue[K]) Get(ctx context.Context) (K, bool) {
	for {
		q.mu.Lock()
		if len(q.queue) > 0 {
			key := q.queue[0]
			var zero K
			q.queue[0] = zero
			q.queue = q.queue[1:]
			if len(q.queue) == 0 && cap(q.queue) > 64 {
				q.queue = nil
			}
			q.processing[key] = struct{}{}
			delete(q.dirty, key)
			if len(q.queue) > 0 {
				q.signalLocked()
			}
			q.mu.Unlock()
			return key, true
		}
		if q.shuttingDown {
			q.mu.Unlock()
			var zero K
			return zero, false
		}
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			var zero K
			return zero, false
		case <-q.shutdownCh:
			// Loop back to drain any remaining queued items before returning false.
		case <-q.notifyCh:
		}
	}
}

// Done marks key as finished processing. If key was re-added while in-flight,
// it is immediately re-enqueued.
func (q *WorkQueue[K]) Done(key K) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if _, inFlight := q.processing[key]; !inFlight {
		return
	}
	delete(q.processing, key)
	if _, isDirty := q.dirty[key]; isDirty {
		q.queue = append(q.queue, key)
		q.signalLocked()
	}
}

// ShutDown stops accepting new items, cancels pending delayed timers, and unblocks waiting Get calls.
func (q *WorkQueue[K]) ShutDown() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.shuttingDown {
		return
	}
	q.shuttingDown = true
	for k, t := range q.timers {
		t.Stop()
		delete(q.timers, k)
	}
	close(q.shutdownCh)
}

// Len returns the number of items currently waiting in the ready queue.
func (q *WorkQueue[K]) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.queue)
}

func (q *WorkQueue[K]) signalLocked() {
	select {
	case q.notifyCh <- struct{}{}:
	default:
	}
}
