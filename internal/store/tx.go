package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

// Tx represents a serialized write transaction on the Store's single writer connection.
// Events recorded via appendEvent are persisted atomically to resource_events and
// published to the WatchBroker only after the SQLite transaction commits.
type Tx struct {
	store         *Store
	tx            *sql.Tx
	pendingEvents []brokerEntry
	postCommit    []func()
}

// WithTx executes fn inside a serialized SQLite write transaction.
// If fn returns an error, panics, or commit fails, the transaction is rolled back and
// no WatchBroker events are published.
func (s *Store) WithTx(ctx context.Context, fn func(tx *Tx) error) error {
	if err := s.checkOpen(); err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.checkOpen(); err != nil {
		return err
	}

	sqlTx, err := s.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin write tx: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			_ = sqlTx.Rollback()
		}
	}()

	tx := &Tx{
		store: s,
		tx:    sqlTx,
	}

	if err := fn(tx); err != nil {
		return err
	}

	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("commit write tx: %w", err)
	}
	committed = true

	for _, cb := range tx.postCommit {
		cb()
	}

	if len(tx.pendingEvents) > 0 && s.broker != nil {
		s.broker.publishEntries(tx.pendingEvents...)
	}
	return nil
}

// nextRV atomically increments and returns the next global monotonic resource_version.
func (tx *Tx) nextRV(ctx context.Context) (int64, error) {
	var rv int64
	if err := tx.tx.QueryRowContext(ctx, `UPDATE rv_sequence SET value = value + 1 WHERE id = 1 RETURNING value`).Scan(&rv); err != nil {
		return 0, fmt.Errorf("allocate resource version: %w", err)
	}
	return rv, nil
}

// appendEvent inserts the event into the transactional resource_events outbox
// and queues it for post-commit publication to the WatchBroker.
func (tx *Tx) appendEvent(ctx context.Context, ev model.WatchEvent, createdAt time.Time) error {
	return tx.appendEventWithPrevNode(ctx, ev, "", createdAt)
}

func (tx *Tx) appendEventWithPrevNode(ctx context.Context, ev model.WatchEvent, prevNodeID string, createdAt time.Time) error {
	payload := string(ev.Object)
	if payload == "" {
		payload = "{}"
	}
	if prevNodeID == ev.NodeID {
		prevNodeID = ""
	}
	_, err := tx.tx.ExecContext(ctx, `
		INSERT INTO resource_events (rv, event_type, kind, object_id, tenant_id, node_id, prev_node_id, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		ev.ResourceVersion,
		string(ev.Type),
		string(ev.Kind),
		ev.ObjectID,
		ev.TenantID,
		ev.NodeID,
		prevNodeID,
		payload,
		formatStoreTime(createdAt),
	)
	if err != nil {
		return fmt.Errorf("insert resource event: %w", err)
	}
	tx.pendingEvents = append(tx.pendingEvents, brokerEntry{
		ev:         ev,
		prevNodeID: prevNodeID,
	})
	return nil
}
