package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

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

// ReconcileLoop drains keys from queue and invokes fn with metrics and retry backoff.
// It returns nil when ctx is cancelled or the queue is shut down.
func ReconcileLoop(
	ctx context.Context,
	deps Deps,
	name string,
	queue *store.WorkQueue[string],
	fn func(ctx context.Context, key string) error,
) error {
	for {
		key, ok := queue.Get(ctx)
		if !ok {
			return nil
		}
		start := deps.NowTime()
		err := fn(ctx, key)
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
				return nil
			}
			if errors.Is(err, store.ErrConflict) {
				deps.Log().Debug("reconcile OCC conflict, requeueing",
					"controller", name, "key", key)
				queue.Add(key)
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
}

// WatchKind streams watch events for kind starting after sinceRV until ctx is cancelled.
// If the stream is evicted by the broker, it automatically re-establishes the watch.
func WatchKind(
	ctx context.Context,
	deps Deps,
	kind model.ObjectKind,
	sinceRV int64,
	onEvent func(model.WatchEvent),
	onResync func(ctx context.Context) (int64, error),
) error {
	rv := sinceRV
	for {
		if ctx.Err() != nil {
			return nil
		}
		ch, err := deps.Store.Watch(ctx, store.WatchFilter{Kind: kind}, rv)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, store.ErrWatchClosed) || errors.Is(err, store.ErrStoreClosed) {
				return nil
			}
			return err
		}
		closedByBroker := false
		for ev := range ch {
			if ev.Type == store.WatchEventClosed {
				closedByBroker = true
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
		if closedByBroker && onResync != nil {
			newRV, err := onResync(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			rv = newRV
			continue
		}
		return nil
	}
}
