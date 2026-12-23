package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultRingBufferSize  = 4096
	defaultWatchBufferSize = 256

	// WatchEventClosed is an optional terminal event sent before closing the watch
	// channel when a slow subscriber is evicted so the client knows to re-list/re-watch.
	WatchEventClosed model.WatchEventType = "CLOSED"
)

// WatchFilter scopes a Watch subscription to matching events.
// Empty fields act as wildcards.
type WatchFilter struct {
	Kind     model.ObjectKind
	TenantID string
	NodeID   string
	ObjectID string
}

// Matches reports whether ev satisfies all non-empty predicates in f.
func (f WatchFilter) Matches(ev model.WatchEvent) bool {
	if f.Kind != "" && ev.Kind != f.Kind {
		return false
	}
	if f.TenantID != "" && ev.TenantID != f.TenantID {
		return false
	}
	if f.NodeID != "" && ev.NodeID != f.NodeID {
		return false
	}
	if f.ObjectID != "" && ev.ObjectID != f.ObjectID {
		return false
	}
	return true
}

// EventReplayFunc queries historical events with rv > sinceRV from durable storage.
type EventReplayFunc func(ctx context.Context, filter WatchFilter, sinceRV int64) ([]model.WatchEvent, error)

type watchSubscriber struct {
	id      uint64
	filter  WatchFilter
	ch      chan model.WatchEvent
	dropped bool
}

// WatchBroker fans out post-commit resource events to active subscribers and
// replays missed events from an in-memory ring buffer or SQLite outbox fallback.
type WatchBroker struct {
	mu          sync.Mutex
	ring        []model.WatchEvent
	ringCap     int
	ringHead    int // index of next write
	ringCount   int
	ringEvicted bool // true once at least one event has been overwritten

	watchBufSize int
	nextSubID    uint64
	subs         map[uint64]*watchSubscriber
	closed       bool

	replayFn EventReplayFunc
}

// NewWatchBroker constructs a WatchBroker with the given replay fallback and buffer sizes.
func NewWatchBroker(replayFn EventReplayFunc, ringCap, watchBufSize int) *WatchBroker {
	if ringCap <= 0 {
		ringCap = defaultRingBufferSize
	}
	if watchBufSize <= 0 {
		watchBufSize = defaultWatchBufferSize
	}
	return &WatchBroker{
		ring:         make([]model.WatchEvent, ringCap),
		ringCap:      ringCap,
		watchBufSize: watchBufSize,
		subs:         make(map[uint64]*watchSubscriber),
		replayFn:     replayFn,
	}
}

// Publish appends events to the ring buffer and fans them out non-blockingly to matching subscribers.
// Subscribers whose bounded buffer is full are cleanly dropped and closed so they re-list/re-watch.
func (b *WatchBroker) Publish(events ...model.WatchEvent) {
	if len(events) == 0 {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}

	for _, ev := range events {
		if b.ringCount == b.ringCap {
			b.ringEvicted = true
		} else {
			b.ringCount++
		}
		b.ring[b.ringHead] = ev
		b.ringHead = (b.ringHead + 1) % b.ringCap

		for id, sub := range b.subs {
			if !sub.filter.Matches(ev) {
				continue
			}
			select {
			case sub.ch <- ev:
			default:
				// Slow subscriber: drop and close cleanly without blocking publishers.
				sub.dropped = true
				delete(b.subs, id)
				close(sub.ch)
			}
		}
	}
}

// Watch subscribes to events matching filter with ResourceVersion > sinceRV.
// Missed events are replayed seamlessly (ring buffer + SQLite outbox fallback if needed)
// before streaming live post-commit events without gaps or duplicates.
func (b *WatchBroker) Watch(ctx context.Context, filter WatchFilter, sinceRV int64) (<-chan model.WatchEvent, error) {
	if sinceRV < 0 {
		sinceRV = 0
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, ErrWatchClosed
	}

	// Determine whether we need SQLite outbox replay for events older than the ring buffer.
	needDB := false
	if b.replayFn != nil {
		if b.ringCount == 0 {
			// Process may have restarted with persisted events in resource_events.
			needDB = true
		} else if b.ringEvicted {
			oldest := b.oldestRingEventLocked()
			if sinceRV < oldest.ResourceVersion-1 {
				needDB = true
			}
		}
	}

	ringSnap := b.snapshotRingLocked(filter, sinceRV)

	b.nextSubID++
	sub := &watchSubscriber{
		id:     b.nextSubID,
		filter: filter,
		ch:     make(chan model.WatchEvent, b.watchBufSize),
	}
	b.subs[sub.id] = sub
	b.mu.Unlock()

	var dbEvents []model.WatchEvent
	if needDB {
		var err error
		dbEvents, err = b.replayFn(ctx, filter, sinceRV)
		if err != nil {
			b.unsubscribe(sub.id)
			return nil, fmt.Errorf("replay watch events from outbox: %w", err)
		}
	}

	out := make(chan model.WatchEvent, b.watchBufSize)

	go func() {
		defer close(out)
		defer b.unsubscribe(sub.id)

		lastSentRV := sinceRV

		emit := func(ev model.WatchEvent) bool {
			if ev.ResourceVersion <= lastSentRV {
				return true
			}
			select {
			case out <- ev:
				lastSentRV = ev.ResourceVersion
				return true
			case <-ctx.Done():
				return false
			}
		}

		for _, ev := range dbEvents {
			if !emit(ev) {
				return
			}
		}
		for _, ev := range ringSnap {
			if !emit(ev) {
				return
			}
		}

		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-sub.ch:
				if !ok {
					b.mu.Lock()
					dropped := sub.dropped
					b.mu.Unlock()
					if dropped {
						select {
						case out <- model.WatchEvent{Type: WatchEventClosed}:
						default:
						}
					}
					return
				}
				if !emit(ev) {
					return
				}
			}
		}
	}()

	return out, nil
}

// Watch on Store delegates to the Store's WatchBroker.
func (s *Store) Watch(ctx context.Context, filter WatchFilter, sinceRV int64) (<-chan model.WatchEvent, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	return s.broker.Watch(ctx, filter, sinceRV)
}

// Close terminates all active watch subscribers.
func (b *WatchBroker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, sub := range b.subs {
		delete(b.subs, id)
		close(sub.ch)
	}
}

func (b *WatchBroker) unsubscribe(id uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sub, ok := b.subs[id]; ok {
		delete(b.subs, id)
		close(sub.ch)
	}
}

func (b *WatchBroker) oldestRingEventLocked() model.WatchEvent {
	if b.ringCount == 0 {
		return model.WatchEvent{}
	}
	start := (b.ringHead - b.ringCount + b.ringCap) % b.ringCap
	return b.ring[start]
}

func (b *WatchBroker) snapshotRingLocked(filter WatchFilter, sinceRV int64) []model.WatchEvent {
	if b.ringCount == 0 {
		return nil
	}
	start := (b.ringHead - b.ringCount + b.ringCap) % b.ringCap
	var snap []model.WatchEvent
	for i := 0; i < b.ringCount; i++ {
		ev := b.ring[(start+i)%b.ringCap]
		if ev.ResourceVersion <= sinceRV {
			continue
		}
		if filter.Matches(ev) {
			snap = append(snap, ev)
		}
	}
	return snap
}

// queryEventsSince reads historical events from the SQLite resource_events outbox on readerDB.
func (s *Store) queryEventsSince(ctx context.Context, filter WatchFilter, sinceRV int64) ([]model.WatchEvent, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}

	var conds []string
	var args []any
	conds = append(conds, "rv > ?")
	args = append(args, sinceRV)

	if filter.Kind != "" {
		conds = append(conds, "kind = ?")
		args = append(args, string(filter.Kind))
	}
	if filter.TenantID != "" {
		conds = append(conds, "tenant_id = ?")
		args = append(args, filter.TenantID)
	}
	if filter.NodeID != "" {
		conds = append(conds, "node_id = ?")
		args = append(args, filter.NodeID)
	}
	if filter.ObjectID != "" {
		conds = append(conds, "object_id = ?")
		args = append(args, filter.ObjectID)
	}

	query := `
		SELECT rv, event_type, kind, object_id, tenant_id, node_id, payload_json
		FROM resource_events
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY rv ASC
	`
	rows, err := s.readerDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []model.WatchEvent
	for rows.Next() {
		var (
			ev         model.WatchEvent
			evTypeStr  string
			kindStr    string
			payloadStr string
		)
		if err := rows.Scan(
			&ev.ResourceVersion, &evTypeStr, &kindStr,
			&ev.ObjectID, &ev.TenantID, &ev.NodeID, &payloadStr,
		); err != nil {
			return nil, err
		}
		ev.Type = model.WatchEventType(evTypeStr)
		ev.Kind = model.ObjectKind(kindStr)
		ev.Object = json.RawMessage(payloadStr)
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}
