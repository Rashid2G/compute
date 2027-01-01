package scheduler

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// DefaultTenantWeight is the DRR scheduling weight assigned when Tenant.Spec.Weight <= 0.
	DefaultTenantWeight = 100

	// DefaultItemCost is the scheduling cost assigned when SchedulableItem.Cost <= 0.
	DefaultItemCost = 100
)

// ErrQueueClosed is returned by DRRQueue.Pop when the queue has been closed.
var ErrQueueClosed = errors.New("scheduler: queue closed")

// SchedulableItem represents an unbound or pending resource waiting to be scheduled.
type SchedulableItem struct {
	Kind       model.ObjectKind
	ID         string
	TenantID   string
	Cost       int64
	EnqueuedAt time.Time
}

type itemKey struct {
	Kind model.ObjectKind
	ID   string
}

type tenantQueue struct {
	tenantID string
	items    []SchedulableItem
	vtime    float64
	seq      uint64
}

// DRRQueue is a thread-safe per-tenant Deficit Round-Robin (DRR) fair queue with deduplication.
// It uses weighted virtual-time DRR so equal-weight tenants interleave fairly item-by-item
// regardless of burst size or item cost scale, while higher-weight tenants receive proportionally
// more scheduling turns.
type DRRQueue struct {
	mu          sync.Mutex
	tenants     map[string]*tenantQueue
	weights     map[string]int
	activeOrder []string
	queued      map[itemKey]struct{}
	globalVTime float64
	nextSeq     uint64
	totalLen    int
	closed      bool
	notifyCh    chan struct{}
	closeCh     chan struct{}
	metrics     *telemetry.ComputeMetrics
}

// NewDRRQueue creates a new per-tenant DRR fair queue.
func NewDRRQueue(metrics *telemetry.ComputeMetrics) *DRRQueue {
	return &DRRQueue{
		tenants:  make(map[string]*tenantQueue),
		weights:  make(map[string]int),
		queued:   make(map[itemKey]struct{}),
		notifyCh: make(chan struct{}, 1),
		closeCh:  make(chan struct{}),
		metrics:  metrics,
	}
}

// SetTenantWeight configures the DRR weight for tenantID (values <= 0 reset to DefaultTenantWeight).
func (q *DRRQueue) SetTenantWeight(tenantID string, weight int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if weight <= 0 {
		delete(q.weights, tenantID)
		return
	}
	q.weights[tenantID] = weight
}

func (q *DRRQueue) weightLocked(tenantID string) int {
	if w, ok := q.weights[tenantID]; ok && w > 0 {
		return w
	}
	return DefaultTenantWeight
}

// Push enqueues item into its tenant's FIFO queue.
// If (item.Kind, item.ID) is already queued or the queue is closed, Push is a no-op and returns false.
func (q *DRRQueue) Push(item SchedulableItem) bool {
	if item.ID == "" {
		return false
	}
	if item.EnqueuedAt.IsZero() {
		item.EnqueuedAt = time.Now().UTC()
	}
	if item.Cost <= 0 {
		item.Cost = DefaultItemCost
	}

	key := itemKey{Kind: item.Kind, ID: item.ID}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	if _, exists := q.queued[key]; exists {
		q.mu.Unlock()
		return false
	}

	tq, ok := q.tenants[item.TenantID]
	if !ok {
		tq = &tenantQueue{
			tenantID: item.TenantID,
			vtime:    q.globalVTime,
		}
		q.tenants[item.TenantID] = tq
	}
	wasEmpty := len(tq.items) == 0
	if wasEmpty {
		if tq.vtime < q.globalVTime {
			tq.vtime = q.globalVTime
		}
		q.nextSeq++
		tq.seq = q.nextSeq
		q.activeOrder = append(q.activeOrder, item.TenantID)
	}

	tq.items = append(tq.items, item)
	q.queued[key] = struct{}{}
	q.totalLen++
	depth := len(tq.items)
	q.mu.Unlock()

	if q.metrics != nil && q.metrics.SchedulerQueueDepth != nil {
		q.metrics.SchedulerQueueDepth.Set(float64(depth), item.TenantID)
	}

	select {
	case q.notifyCh <- struct{}{}:
	default:
	}
	return true
}

// Pop blocks until the next fair item is available, ctx is canceled, or the queue is closed.
func (q *DRRQueue) Pop(ctx context.Context) (SchedulableItem, error) {
	for {
		if item, ok, closed := q.tryPopInternal(); ok {
			return item, nil
		} else if closed {
			return SchedulableItem{}, ErrQueueClosed
		}

		select {
		case <-ctx.Done():
			return SchedulableItem{}, ctx.Err()
		case <-q.closeCh:
			if item, ok, _ := q.tryPopInternal(); ok {
				return item, nil
			}
			return SchedulableItem{}, ErrQueueClosed
		case <-q.notifyCh:
		}
	}
}

// TryPop immediately pops the next fair item if one is available without blocking.
func (q *DRRQueue) TryPop() (SchedulableItem, bool) {
	item, ok, _ := q.tryPopInternal()
	return item, ok
}

func (q *DRRQueue) tryPopInternal() (SchedulableItem, bool, bool) {
	q.mu.Lock()
	if q.totalLen == 0 {
		closed := q.closed
		q.mu.Unlock()
		return SchedulableItem{}, false, closed
	}

	// Select the active tenant with the smallest virtual finish time (vtime + cost/weight),
	// breaking ties by activeOrder (FIFO round-robin order).
	bestIdx := -1
	bestVFT := math.Inf(1)

	for i, tid := range q.activeOrder {
		tq := q.tenants[tid]
		if tq == nil || len(tq.items) == 0 {
			continue
		}
		cost := tq.items[0].Cost
		if cost <= 0 {
			cost = DefaultItemCost
		}
		weight := q.weightLocked(tid)
		vft := tq.vtime + float64(cost)/float64(weight)
		if bestIdx == -1 || vft < bestVFT-1e-12 {
			bestIdx = i
			bestVFT = vft
		}
	}

	if bestIdx == -1 {
		closed := q.closed
		q.mu.Unlock()
		return SchedulableItem{}, false, closed
	}

	tid := q.activeOrder[bestIdx]
	tq := q.tenants[tid]
	item := tq.items[0]
	tq.items[0] = SchedulableItem{}
	tq.items = tq.items[1:]
	if len(tq.items) == 0 && cap(tq.items) > 32 {
		tq.items = nil
	}
	tq.vtime = bestVFT
	if bestVFT > q.globalVTime {
		q.globalVTime = bestVFT
	}

	delete(q.queued, itemKey{Kind: item.Kind, ID: item.ID})
	q.totalLen--
	depth := len(tq.items)

	// Rotate tenant to the back of activeOrder (or remove if its queue is now empty).
	q.activeOrder = append(q.activeOrder[:bestIdx], q.activeOrder[bestIdx+1:]...)
	if depth > 0 {
		q.activeOrder = append(q.activeOrder, tid)
	}
	hasMore := q.totalLen > 0
	q.mu.Unlock()

	if q.metrics != nil && q.metrics.SchedulerQueueDepth != nil {
		q.metrics.SchedulerQueueDepth.Set(float64(depth), tid)
	}
	if hasMore {
		select {
		case q.notifyCh <- struct{}{}:
		default:
		}
	}
	return item, true, false
}

// Len returns the total number of queued items across all tenants.
func (q *DRRQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.totalLen
}

// TenantLen returns the number of queued items for tenantID.
func (q *DRRQueue) TenantLen(tenantID string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if tq, ok := q.tenants[tenantID]; ok {
		return len(tq.items)
	}
	return 0
}

// Close closes the queue and unblocks all waiting Pop calls.
func (q *DRRQueue) Close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	close(q.closeCh)
	q.mu.Unlock()

	select {
	case q.notifyCh <- struct{}{}:
	default:
	}
}
