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

type brokerEntry struct {
	ev         model.WatchEvent
	prevNodeID string
}

// matchEntry evaluates f against entry and returns the event to deliver to the subscriber.
// When filtering by NodeID, if an object moved away from f.NodeID (prevNodeID == f.NodeID && ev.NodeID != f.NodeID),
// a synthetic DELETED event is delivered so node-scoped watchers clean up local state.
func (f WatchFilter) matchEntry(entry brokerEntry) (model.WatchEvent, bool) {
	ev := entry.ev
	if f.Kind != "" && ev.Kind != f.Kind {
		return model.WatchEvent{}, false
	}
	if f.TenantID != "" && ev.TenantID != f.TenantID {
		return model.WatchEvent{}, false
	}
	if f.ObjectID != "" && ev.ObjectID != f.ObjectID {
		return model.WatchEvent{}, false
	}
	if f.NodeID == "" {
		return ev, true
	}
	if ev.NodeID == f.NodeID {
		return ev, true
	}
	if entry.prevNodeID != "" && entry.prevNodeID == f.NodeID {
		delEv := ev
		delEv.Type = model.WatchEventDeleted
		delEv.NodeID = f.NodeID
		return delEv, true
	}
	return model.WatchEvent{}, false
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
	ring        []brokerEntry
	ringCap     int
	ringHead    int // index of next write
	ringCount   int
	ringEvicted bool // true once at least one event has been overwritten

	watchBufSize int
	nextSubID    uint64
	subs         map[uint64]*watchSubscriber
	closed       bool
	closeCh      chan struct{}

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
		ring:         make([]brokerEntry, ringCap),
		ringCap:      ringCap,
		watchBufSize: watchBufSize,
		subs:         make(map[uint64]*watchSubscriber),
		closeCh:      make(chan struct{}),
		replayFn:     replayFn,
	}
}

// Publish appends events to the ring buffer and fans them out non-blockingly to matching subscribers.
// Subscribers whose bounded buffer is full are cleanly dropped and closed so they re-list/re-watch.
func (b *WatchBroker) Publish(events ...model.WatchEvent) {
	if len(events) == 0 {
		return
	}
	entries := make([]brokerEntry, len(events))
	for i, ev := range events {
		entries[i] = brokerEntry{ev: ev}
	}
	b.publishEntries(entries...)
}

func (b *WatchBroker) publishEntries(entries ...brokerEntry) {
	if len(entries) == 0 {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}

	for _, entry := range entries {
		if b.ringCount == b.ringCap {
			b.ringEvicted = true
		} else {
			b.ringCount++
		}
		b.ring[b.ringHead] = entry
		b.ringHead = (b.ringHead + 1) % b.ringCap

		for id, sub := range b.subs {
			outEv, ok := sub.filter.matchEntry(entry)
			if !ok {
				continue
			}
			select {
			case sub.ch <- outEv:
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
	// Note: even when ringEvicted is false (e.g. shortly after restart with >= 1 new write),
	// persisted outbox events with RV <= oldest.ResourceVersion-1 are not in the ring buffer.
	needDB := false
	if b.replayFn != nil {
		if b.ringCount == 0 {
			needDB = true
		} else {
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
			case <-b.closeCh:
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
			case <-b.closeCh:
				return
			case ev, ok := <-sub.ch:
				if !ok {
					b.mu.Lock()
					dropped := sub.dropped
					b.mu.Unlock()
					if dropped {
						select {
						case out <- model.WatchEvent{Type: WatchEventClosed}:
						case <-ctx.Done():
						case <-b.closeCh:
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
	close(b.closeCh)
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
	return b.ring[start].ev
}

func (b *WatchBroker) snapshotRingLocked(filter WatchFilter, sinceRV int64) []model.WatchEvent {
	if b.ringCount == 0 {
		return nil
	}
	start := (b.ringHead - b.ringCount + b.ringCap) % b.ringCap
	var snap []model.WatchEvent
	for i := 0; i < b.ringCount; i++ {
		entry := b.ring[(start+i)%b.ringCap]
		if entry.ev.ResourceVersion <= sinceRV {
			continue
		}
		if outEv, ok := filter.matchEntry(entry); ok {
			snap = append(snap, outEv)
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
		conds = append(conds, "(node_id = ? OR prev_node_id = ?)")
		args = append(args, filter.NodeID, filter.NodeID)
	}
	if filter.ObjectID != "" {
		conds = append(conds, "object_id = ?")
		args = append(args, filter.ObjectID)
	}

	query := `
		SELECT rv, event_type, kind, object_id, tenant_id, node_id, prev_node_id, payload_json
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
			prevNodeID string
			payloadStr string
		)
		if err := rows.Scan(
			&ev.ResourceVersion, &evTypeStr, &kindStr,
			&ev.ObjectID, &ev.TenantID, &ev.NodeID, &prevNodeID, &payloadStr,
		); err != nil {
			return nil, err
		}
		ev.Type = model.WatchEventType(evTypeStr)
		ev.Kind = model.ObjectKind(kindStr)
		ev.Object = json.RawMessage(payloadStr)
		if outEv, ok := filter.matchEntry(brokerEntry{ev: ev, prevNodeID: prevNodeID}); ok {
			events = append(events, outEv)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}
