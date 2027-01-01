package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultReconcileWorkers = 4
	conflictRequeueDelay    = 25 * time.Millisecond
)

// IsContextDone reports whether ctx has been cancelled/expired or err wraps a context
// cancellation/deadline error, indicating graceful shutdown rather than a controller fault.
func IsContextDone(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Controller is implemented by every level-triggered Compute controller.
type Controller interface {
	Name() string
	Run(ctx context.Context) error
}

// Deps holds shared dependencies injected into every controller.
type Deps struct {
	Store   *store.Store
	Metrics *telemetry.ComputeMetrics
	Logger  *slog.Logger
	Now     func() time.Time
}

// NowTime returns the current UTC timestamp using Deps.Now when provided.
func (d Deps) NowTime() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// Log returns the configured logger or slog.Default() when unset.
func (d Deps) Log() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// RecordReconcile updates Prometheus reconcile counters and latency histograms.
func (d Deps) RecordReconcile(name string, dur time.Duration, err error) {
	if d.Metrics == nil {
		return
	}
	result := "ok"
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			result = "conflict"
		} else {
			result = "error"
		}
	}
	if d.Metrics.ReconcileTotal != nil {
		d.Metrics.ReconcileTotal.Inc(name, result)
	}
	if d.Metrics.ReconcileDurationSeconds != nil {
		d.Metrics.ReconcileDurationSeconds.Observe(dur.Seconds(), name)
	}
}

// RecordOCCConflict increments the store OCC conflict metric for kind.
func (d Deps) RecordOCCConflict(kind model.ObjectKind) {
	if d.Metrics != nil && d.Metrics.StoreOCCConflictsTotal != nil {
		d.Metrics.StoreOCCConflictsTotal.Inc(string(kind))
	}
}

// ReconcileLoop drains keys from queue across a bounded worker pool (WorkQueue
// serializes per key) and invokes fn with panic recovery, metrics, and retry backoff.
// It returns nil when ctx is cancelled or the queue is shut down.
func ReconcileLoop(
	ctx context.Context,
	deps Deps,
	name string,
	queue *store.WorkQueue[string],
	fn func(ctx context.Context, key string) error,
) error {
	return ReconcileLoopWorkers(ctx, deps, name, queue, defaultReconcileWorkers, fn)
}

// ReconcileLoopWorkers runs workers concurrent goroutines draining queue.
func ReconcileLoopWorkers(
	ctx context.Context,
	deps Deps,
	name string,
	queue *store.WorkQueue[string],
	workers int,
	fn func(ctx context.Context, key string) error,
) error {
	if workers <= 0 {
		workers = 1
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				key, ok := queue.Get(ctx)
				if !ok {
					return
				}
				start := deps.NowTime()
				err := invokeWithRecovery(ctx, deps, name, key, fn)
				dur := time.Since(start)
				if deps.Now != nil {
					dur = deps.NowTime().Sub(start)
					if dur < 0 {
						dur = 0
					}
				}
				deps.RecordReconcile(name, dur, err)
				if err != nil {
					if ctx.Err() != nil {
						queue.Done(key)
						return
					}
					if errors.Is(err, store.ErrConflict) {
						deps.Log().Debug("reconcile OCC conflict, requeueing",
							"controller", name, "key", key)
						queue.AddAfter(key, conflictRequeueDelay)
					} else {
						deps.Log().Warn("reconcile failed, scheduling retry",
							"controller", name, "key", key, "error", err)
						queue.AddRateLimited(key)
					}
				} else {
					queue.Forget(key)
				}
				queue.Done(key)
			}
		}()
	}
	wg.Wait()
	return nil
}

func invokeWithRecovery(
	ctx context.Context,
	deps Deps,
	name, key string,
	fn func(ctx context.Context, key string) error,
) (err error) {
	defer func() {
		if r := recover(); r != nil {
			deps.Log().Error("controller reconcile panicked (recovered)",
				"controller", name,
				"key", key,
				"panic", r,
				"stack", string(debug.Stack()),
			)
			err = fmt.Errorf("panic in %s reconcile(%q): %v", name, key, r)
		}
	}()
	return fn(ctx, key)
}

// WatchKind streams watch events for kind starting after sinceRV until ctx is cancelled.
// If the stream is closed or evicted by the broker while ctx is still active, it
// automatically resyncs and re-establishes the watch with backoff.
func WatchKind(
	ctx context.Context,
	deps Deps,
	kind model.ObjectKind,
	sinceRV int64,
	onEvent func(model.WatchEvent),
	onResync func(ctx context.Context) (int64, error),
) error {
	rv := sinceRV
	backoff := 100 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return nil
		}
		ch, err := deps.Store.Watch(ctx, store.WatchFilter{Kind: kind}, rv)
		if err != nil {
			if IsContextDone(ctx, err) || errors.Is(err, store.ErrWatchClosed) || errors.Is(err, store.ErrStoreClosed) {
				return nil
			}
			deps.Log().Warn("watch subscribe failed, retrying", "kind", kind, "error", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
				if backoff < 2*time.Second {
					backoff *= 2
				}
			}
			continue
		}
		backoff = 100 * time.Millisecond
		for ev := range ch {
			if ev.Type == store.WatchEventClosed {
				break
			}
			if ev.ResourceVersion > rv {
				rv = ev.ResourceVersion
			}
			onEvent(ev)
		}
		if ctx.Err() != nil {
			return nil
		}
		// Any watch channel closure while ctx is still active triggers a full resync + reconnect
		// so a dropped WatchEventClosed can never silently kill a controller watch.
		if onResync != nil {
			newRV, err := onResync(ctx)
			if err != nil {
				if IsContextDone(ctx, err) || errors.Is(err, store.ErrStoreClosed) {
					return nil
				}
				deps.Log().Warn("watch resync failed, retrying", "kind", kind, "error", err)
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(backoff):
					if backoff < 2*time.Second {
						backoff *= 2
					}
				}
				continue
			}
			rv = newRV
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}
