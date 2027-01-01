package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

const (
	flatSpecSentinel = "__flat__"
	// Fixed-width UTC RFC3339 with 9 fractional digits so SQLite TEXT ORDER BY is chronological.
	storeTimeFormat = "2006-01-02T15:04:05.000000000Z"
)

func formatStoreTime(t time.Time) string {
	return t.UTC().Format(storeTimeFormat)
}

// ListFilter filters resources returned by Store.List and ListTyped.
type ListFilter struct {
	TenantID        string
	NodeID          string
	Phase           string
	LabelSelector   map[string]string
	IncludeDeleting bool
}

type resourceRow struct {
	Kind            model.ObjectKind
	ID              string
	TenantID        string
	Name            string
	NodeID          string
	Phase           string
	Generation      int64
	ResourceVersion int64
	LabelsJSON      string
	AnnotationsJSON string
	FinalizersJSON  string
	DeletionTime    sql.NullString
	SpecJSON        string
	BindingJSON     sql.NullString
	StatusJSON      string
	CreatedAt       string
	UpdatedAt       string
}

var metaJSONKeys = map[string]struct{}{
	"id":               {},
	"name":             {},
	"tenant_id":        {},
	"labels":           {},
	"annotations":      {},
	"generation":       {},
	"resource_version": {},
	"finalizers":       {},
	"deletion_time":    {},
	"created_at":       {},
	"updated_at":       {},
}

// Create inserts a new object of the given kind into resources and emits an ADDED event.
// If obj is a pointer, its metadata fields (ID, Generation, ResourceVersion, CreatedAt, UpdatedAt)
// are populated in-place after commit.
func (s *Store) Create(ctx context.Context, kind model.ObjectKind, obj any) error {
	return s.WithTx(ctx, func(tx *Tx) error {
		return tx.Create(ctx, kind, obj)
	})
}

// Create inserts a new object within an existing write transaction.
func (tx *Tx) Create(ctx context.Context, kind model.ObjectKind, obj any) error {
	if obj == nil {
		return fmt.Errorf("create %s: nil object", kind)
	}

	row, err := disassembleObject(kind, obj)
	if err != nil {
		return fmt.Errorf("create %s: %w", kind, err)
	}

	now := time.Now().UTC()
	if row.ID == "" {
		row.ID = NewIDForKind(kind)
	}
	if kind == model.KindNode && row.NodeID == "" {
		row.NodeID = row.ID
	}
	row.Generation = 1

	rv, err := tx.nextRV(ctx)
	if err != nil {
		return err
	}
	row.ResourceVersion = rv
	nowStr := formatStoreTime(now)
	row.CreatedAt = nowStr
	row.UpdatedAt = nowStr

	_, err = tx.tx.ExecContext(ctx, `
		INSERT INTO resources (
			kind, id, tenant_id, name, node_id, phase,
			generation, resource_version,
			labels_json, annotations_json, finalizers_json, deletion_time,
			spec_json, binding_json, status_json,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		string(row.Kind),
		row.ID,
		row.TenantID,
		row.Name,
		row.NodeID,
		row.Phase,
		row.Generation,
		row.ResourceVersion,
		row.LabelsJSON,
		row.AnnotationsJSON,
		row.FinalizersJSON,
		row.DeletionTime,
		row.SpecJSON,
		row.BindingJSON,
		row.StatusJSON,
		row.CreatedAt,
		row.UpdatedAt,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return ErrAlreadyExists
		}
		return fmt.Errorf("insert %s %s: %w", kind, row.ID, err)
	}

	payload, err := assembleObject(row)
	if err != nil {
		return fmt.Errorf("assemble %s %s: %w", kind, row.ID, err)
	}

	ev := model.WatchEvent{
		Type:            model.WatchEventAdded,
		Kind:            kind,
		ResourceVersion: rv,
		Object:          payload,
		ObjectID:        row.ID,
		TenantID:        row.TenantID,
		NodeID:          row.NodeID,
	}
	if err := tx.appendEvent(ctx, ev, now); err != nil {
		return err
	}

	// Populate caller's pointer in-place with assigned ID, RV, Generation, timestamps
	// only after the SQLite transaction commits.
	if isNonNilPointer(obj) {
		payloadCopy := make(json.RawMessage, len(payload))
		copy(payloadCopy, payload)
		tx.postCommit = append(tx.postCommit, func() {
			_ = json.Unmarshal(payloadCopy, obj)
		})
	}
	return nil
}

// Get reads a resource by kind and id from readerDB without mutations.
func (s *Store) Get(ctx context.Context, kind model.ObjectKind, id string, out any) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	row, err := scanResourceRow(s.readerDB.QueryRowContext(ctx, selectResourceColumns+` WHERE kind = ? AND id = ?`, string(kind), id))
	if err != nil {
		return err
	}
	payload, err := assembleObject(row)
	if err != nil {
		return err
	}
	return unmarshalOutput(payload, out)
}

// GetByName reads an active (non-deleting) resource by kind, tenantID, and name from readerDB.
func (s *Store) GetByName(ctx context.Context, kind model.ObjectKind, tenantID, name string, out any) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	if name == "" {
		return ErrNotFound
	}
	row, err := scanResourceRow(s.readerDB.QueryRowContext(ctx,
		selectResourceColumns+` WHERE kind = ? AND tenant_id = ? AND name = ? AND deletion_time IS NULL`,
		string(kind), tenantID, name,
	))
	if err != nil {
		return err
	}
	payload, err := assembleObject(row)
	if err != nil {
		return err
	}
	return unmarshalOutput(payload, out)
}

// List returns all matching resources of the given kind along with the consistent snapshot resource_version.
func (s *Store) List(ctx context.Context, kind model.ObjectKind, filter ListFilter) ([]json.RawMessage, int64, error) {
	if err := s.checkOpen(); err != nil {
		return nil, 0, err
	}

	rtx, err := s.readerDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, fmt.Errorf("begin read tx: %w", err)
	}
	defer func() { _ = rtx.Rollback() }()

	var latestRV int64
	if err := rtx.QueryRowContext(ctx, `SELECT value FROM rv_sequence WHERE id = 1`).Scan(&latestRV); err != nil {
		return nil, 0, fmt.Errorf("read latest rv: %w", err)
	}

	var conds []string
	var args []any
	conds = append(conds, "kind = ?")
	args = append(args, string(kind))

	if filter.TenantID != "" {
		conds = append(conds, "tenant_id = ?")
		args = append(args, filter.TenantID)
	}
	if filter.NodeID != "" {
		conds = append(conds, "node_id = ?")
		args = append(args, filter.NodeID)
	}
	if filter.Phase != "" {
		conds = append(conds, "phase = ?")
		args = append(args, filter.Phase)
	}
	if !filter.IncludeDeleting {
		conds = append(conds, "deletion_time IS NULL")
	}

	query := selectResourceColumns + " WHERE " + strings.Join(conds, " AND ") + " ORDER BY created_at ASC, id ASC"
	rows, err := rtx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list %s: %w", kind, err)
	}
	defer rows.Close()

	var result []json.RawMessage
	for rows.Next() {
		row, err := scanResourceRow(rows)
		if err != nil {
			return nil, 0, err
		}
		if len(filter.LabelSelector) > 0 && !matchesLabels(row.LabelsJSON, filter.LabelSelector) {
			continue
		}
		payload, err := assembleObject(row)
		if err != nil {
			return nil, 0, err
		}
		result = append(result, payload)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return result, latestRV, nil
}

// ListTyped is a generic typed wrapper around Store.List.
func ListTyped[T any](ctx context.Context, s *Store, kind model.ObjectKind, filter ListFilter) ([]T, int64, error) {
	rawItems, rv, err := s.List(ctx, kind, filter)
	if err != nil {
		return nil, 0, err
	}
	items := make([]T, 0, len(rawItems))
	for _, raw := range rawItems {
		var item T
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, 0, fmt.Errorf("unmarshal %s: %w", kind, err)
		}
		items = append(items, item)
	}
	return items, rv, nil
}

// UpdateSpec mutates a resource's Spec under strict optimistic concurrency control,
// increments Generation, allocates a new ResourceVersion, and emits a MODIFIED event.
func (s *Store) UpdateSpec(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, mutateFn func(currentSpec json.RawMessage) (any, error)) (int64, error) {
	var newRV int64
	err := s.WithTx(ctx, func(tx *Tx) error {
		var txErr error
		newRV, txErr = tx.UpdateSpec(ctx, kind, id, expectedRV, mutateFn)
		return txErr
	})
	return newRV, err
}

// UpdateSpec mutates a resource's Spec inside an existing write transaction.
func (tx *Tx) UpdateSpec(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, mutateFn func(currentSpec json.RawMessage) (any, error)) (int64, error) {
	row, err := tx.getRow(ctx, kind, id)
	if err != nil {
		return 0, err
	}
	if row.ResourceVersion != expectedRV {
		return 0, ErrConflict
	}

	isFlat, cleanSpec := unwrapFlatSpec(row.SpecJSON)
	updatedSpec, err := mutateFn(cleanSpec)
	if err != nil {
		return 0, err
	}

	specBytes, err := json.Marshal(updatedSpec)
	if err != nil {
		return 0, fmt.Errorf("marshal updated spec: %w", err)
	}
	if isFlat {
		specBytes, err = wrapFlatSpec(specBytes)
		if err != nil {
			return 0, err
		}
	}

	now := time.Now().UTC()
	newRV, err := tx.nextRV(ctx)
	if err != nil {
		return 0, err
	}

	row.SpecJSON = string(specBytes)
	row.Generation++
	row.ResourceVersion = newRV
	row.UpdatedAt = formatStoreTime(now)
	prevNodeID := row.NodeID
	if !row.BindingJSON.Valid || row.BindingJSON.String == "" {
		nodeID := extractJSONStringField(specBytes, "node_id")
		if nodeID == "" && kind == model.KindNode {
			nodeID = row.ID
		}
		row.NodeID = nodeID
	}

	res, err := tx.tx.ExecContext(ctx, `
		UPDATE resources
		SET spec_json = ?, node_id = ?, generation = ?, resource_version = ?, updated_at = ?
		WHERE kind = ? AND id = ? AND resource_version = ?
	`, row.SpecJSON, row.NodeID, row.Generation, row.ResourceVersion, row.UpdatedAt, string(kind), id, expectedRV)
	if err != nil {
		return 0, fmt.Errorf("update spec %s %s: %w", kind, id, err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return 0, ErrConflict
	}

	payload, err := assembleObject(row)
	if err != nil {
		return 0, err
	}
	ev := model.WatchEvent{
		Type:            model.WatchEventModified,
		Kind:            kind,
		ResourceVersion: newRV,
		Object:          payload,
		ObjectID:        row.ID,
		TenantID:        row.TenantID,
		NodeID:          row.NodeID,
	}
	if err := tx.appendEventWithPrevNode(ctx, ev, prevNodeID, now); err != nil {
		return 0, err
	}
	return newRV, nil
}

// UpdateBinding updates a resource's Binding and indexed node_id under OCC without bumping Generation.
func (s *Store) UpdateBinding(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, binding any) (int64, error) {
	var newRV int64
	err := s.WithTx(ctx, func(tx *Tx) error {
		var txErr error
		newRV, txErr = tx.UpdateBinding(ctx, kind, id, expectedRV, binding)
		return txErr
	})
	return newRV, err
}

// UpdateBinding updates a resource's Binding inside an existing write transaction.
func (tx *Tx) UpdateBinding(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, binding any) (int64, error) {
	row, err := tx.getRow(ctx, kind, id)
	if err != nil {
		return 0, err
	}
	if row.ResourceVersion != expectedRV {
		return 0, ErrConflict
	}

	prevNodeID := row.NodeID
	if binding == nil || (reflect.ValueOf(binding).Kind() == reflect.Ptr && reflect.ValueOf(binding).IsNil()) {
		row.BindingJSON = sql.NullString{}
		row.NodeID = extractJSONStringField([]byte(row.SpecJSON), "node_id")
		if row.NodeID == "" && kind == model.KindNode {
			row.NodeID = row.ID
		}
	} else {
		bBytes, err := json.Marshal(binding)
		if err != nil {
			return 0, fmt.Errorf("marshal binding: %w", err)
		}
		row.BindingJSON = sql.NullString{String: string(bBytes), Valid: true}
		nodeID := extractJSONStringField(bBytes, "node_id")
		if nodeID == "" {
			nodeID = extractJSONStringField([]byte(row.SpecJSON), "node_id")
		}
		if nodeID == "" && kind == model.KindNode {
			nodeID = row.ID
		}
		row.NodeID = nodeID
	}

	now := time.Now().UTC()
	newRV, err := tx.nextRV(ctx)
	if err != nil {
		return 0, err
	}
	row.ResourceVersion = newRV
	row.UpdatedAt = formatStoreTime(now)

	res, err := tx.tx.ExecContext(ctx, `
		UPDATE resources
		SET binding_json = ?, node_id = ?, resource_version = ?, updated_at = ?
		WHERE kind = ? AND id = ? AND resource_version = ?
	`, row.BindingJSON, row.NodeID, row.ResourceVersion, row.UpdatedAt, string(kind), id, expectedRV)
	if err != nil {
		return 0, fmt.Errorf("update binding %s %s: %w", kind, id, err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return 0, ErrConflict
	}

	payload, err := assembleObject(row)
	if err != nil {
		return 0, err
	}
	ev := model.WatchEvent{
		Type:            model.WatchEventModified,
		Kind:            kind,
		ResourceVersion: newRV,
		Object:          payload,
		ObjectID:        row.ID,
		TenantID:        row.TenantID,
		NodeID:          row.NodeID,
	}
	if err := tx.appendEventWithPrevNode(ctx, ev, prevNodeID, now); err != nil {
		return 0, err
	}
	return newRV, nil
}

// UpdateStatus updates a resource's Status and indexed phase under OCC without bumping Generation.
func (s *Store) UpdateStatus(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, status any, phase string) (int64, error) {
	var newRV int64
	err := s.WithTx(ctx, func(tx *Tx) error {
		var txErr error
		newRV, txErr = tx.UpdateStatus(ctx, kind, id, expectedRV, status, phase)
		return txErr
	})
	return newRV, err
}

// UpdateStatus updates a resource's Status inside an existing write transaction.
func (tx *Tx) UpdateStatus(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, status any, phase string) (int64, error) {
	row, err := tx.getRow(ctx, kind, id)
	if err != nil {
		return 0, err
	}
	if row.ResourceVersion != expectedRV {
		return 0, ErrConflict
	}

	var statusBytes []byte
	if status == nil {
		statusBytes = []byte("{}")
	} else {
		statusBytes, err = json.Marshal(status)
		if err != nil {
			return 0, fmt.Errorf("marshal status: %w", err)
		}
	}
	if phase == "" {
		phase = extractJSONStringField(statusBytes, "phase")
	}

	now := time.Now().UTC()
	newRV, err := tx.nextRV(ctx)
	if err != nil {
		return 0, err
	}
	row.StatusJSON = string(statusBytes)
	row.Phase = phase
	row.ResourceVersion = newRV
	row.UpdatedAt = formatStoreTime(now)

	res, err := tx.tx.ExecContext(ctx, `
		UPDATE resources
		SET status_json = ?, phase = ?, resource_version = ?, updated_at = ?
		WHERE kind = ? AND id = ? AND resource_version = ?
	`, row.StatusJSON, row.Phase, row.ResourceVersion, row.UpdatedAt, string(kind), id, expectedRV)
	if err != nil {
		return 0, fmt.Errorf("update status %s %s: %w", kind, id, err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return 0, ErrConflict
	}

	payload, err := assembleObject(row)
	if err != nil {
		return 0, err
	}
	ev := model.WatchEvent{
		Type:            model.WatchEventModified,
		Kind:            kind,
		ResourceVersion: newRV,
		Object:          payload,
		ObjectID:        row.ID,
		TenantID:        row.TenantID,
		NodeID:          row.NodeID,
	}
	if err := tx.appendEvent(ctx, ev, now); err != nil {
		return 0, err
	}
	return newRV, nil
}

// UpdateMeta mutates metadata (labels, annotations, finalizers, name, deletion_time) under OCC.
// If DeletionTime is set and Finalizers becomes empty, the row is hard-deleted and a DELETED event is emitted.
func (s *Store) UpdateMeta(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, mutateMetaFn func(meta *model.ObjectMeta) error) (int64, error) {
	var newRV int64
	err := s.WithTx(ctx, func(tx *Tx) error {
		var txErr error
		newRV, txErr = tx.UpdateMeta(ctx, kind, id, expectedRV, mutateMetaFn)
		return txErr
	})
	return newRV, err
}

// UpdateMeta mutates metadata inside an existing write transaction.
func (tx *Tx) UpdateMeta(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, mutateMetaFn func(meta *model.ObjectMeta) error) (int64, error) {
	row, err := tx.getRow(ctx, kind, id)
	if err != nil {
		return 0, err
	}
	if row.ResourceVersion != expectedRV {
		return 0, ErrConflict
	}

	meta, err := rowToObjectMeta(row)
	if err != nil {
		return 0, err
	}
	if err := mutateMetaFn(&meta); err != nil {
		return 0, err
	}

	labelsBytes, err := marshalMapOrEmpty(meta.Labels)
	if err != nil {
		return 0, err
	}
	annBytes, err := marshalMapOrEmpty(meta.Annotations)
	if err != nil {
		return 0, err
	}
	finBytes, err := marshalSliceOrEmpty(meta.Finalizers)
	if err != nil {
		return 0, err
	}

	now := time.Now().UTC()
	newRV, err := tx.nextRV(ctx)
	if err != nil {
		return 0, err
	}

	row.Name = meta.Name
	row.LabelsJSON = string(labelsBytes)
	row.AnnotationsJSON = string(annBytes)
	row.FinalizersJSON = string(finBytes)
	if meta.DeletionTime != nil && !meta.DeletionTime.IsZero() {
		row.DeletionTime = sql.NullString{String: formatStoreTime(*meta.DeletionTime), Valid: true}
	} else {
		row.DeletionTime = sql.NullString{}
	}
	row.ResourceVersion = newRV
	row.UpdatedAt = formatStoreTime(now)

	// Hard-delete when DeletionTime is set and all finalizers have been removed.
	if row.DeletionTime.Valid && len(meta.Finalizers) == 0 {
		res, err := tx.tx.ExecContext(ctx, `
			DELETE FROM resources WHERE kind = ? AND id = ? AND resource_version = ?
		`, string(kind), id, expectedRV)
		if err != nil {
			return 0, fmt.Errorf("hard-delete %s %s: %w", kind, id, err)
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			return 0, ErrConflict
		}

		payload, err := assembleObject(row)
		if err != nil {
			return 0, err
		}
		ev := model.WatchEvent{
			Type:            model.WatchEventDeleted,
			Kind:            kind,
			ResourceVersion: newRV,
			Object:          payload,
			ObjectID:        row.ID,
			TenantID:        row.TenantID,
			NodeID:          row.NodeID,
		}
		if err := tx.appendEvent(ctx, ev, now); err != nil {
			return 0, err
		}
		return newRV, nil
	}

	res, err := tx.tx.ExecContext(ctx, `
		UPDATE resources
		SET name = ?, labels_json = ?, annotations_json = ?, finalizers_json = ?,
		    deletion_time = ?, resource_version = ?, updated_at = ?
		WHERE kind = ? AND id = ? AND resource_version = ?
	`,
		row.Name, row.LabelsJSON, row.AnnotationsJSON, row.FinalizersJSON,
		row.DeletionTime, row.ResourceVersion, row.UpdatedAt,
		string(kind), id, expectedRV,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return 0, ErrAlreadyExists
		}
		return 0, fmt.Errorf("update meta %s %s: %w", kind, id, err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return 0, ErrConflict
	}

	payload, err := assembleObject(row)
	if err != nil {
		return 0, err
	}
	ev := model.WatchEvent{
		Type:            model.WatchEventModified,
		Kind:            kind,
		ResourceVersion: newRV,
		Object:          payload,
		ObjectID:        row.ID,
		TenantID:        row.TenantID,
		NodeID:          row.NodeID,
	}
	if err := tx.appendEvent(ctx, ev, now); err != nil {
		return 0, err
	}
	return newRV, nil
}

// Delete requests deletion of a resource.
// If the resource has finalizers, DeletionTime is set and a MODIFIED event is emitted.
// If the resource has no finalizers, the row is hard-deleted and a DELETED event is emitted.
func (s *Store) Delete(ctx context.Context, kind model.ObjectKind, id string) (int64, error) {
	var newRV int64
	err := s.WithTx(ctx, func(tx *Tx) error {
		var txErr error
		newRV, txErr = tx.Delete(ctx, kind, id)
		return txErr
	})
	return newRV, err
}

// Delete requests deletion inside an existing write transaction.
func (tx *Tx) Delete(ctx context.Context, kind model.ObjectKind, id string) (int64, error) {
	row, err := tx.getRow(ctx, kind, id)
	if err != nil {
		return 0, err
	}

	var finalizers []string
	if row.FinalizersJSON != "" {
		if err := json.Unmarshal([]byte(row.FinalizersJSON), &finalizers); err != nil {
			return 0, fmt.Errorf("decode finalizers for %s %s: %w", kind, id, err)
		}
	}

	now := time.Now().UTC()
	expectedRV := row.ResourceVersion

	if len(finalizers) > 0 {
		if row.DeletionTime.Valid && row.DeletionTime.String != "" {
			// Already marked for deletion; idempotent no-op.
			return row.ResourceVersion, nil
		}
		newRV, err := tx.nextRV(ctx)
		if err != nil {
			return 0, err
		}
		nowStr := formatStoreTime(now)
		row.DeletionTime = sql.NullString{String: nowStr, Valid: true}
		row.ResourceVersion = newRV
		row.UpdatedAt = nowStr

		res, err := tx.tx.ExecContext(ctx, `
			UPDATE resources
			SET deletion_time = ?, resource_version = ?, updated_at = ?
			WHERE kind = ? AND id = ? AND resource_version = ?
		`, row.DeletionTime, row.ResourceVersion, row.UpdatedAt, string(kind), id, expectedRV)
		if err != nil {
			return 0, fmt.Errorf("mark deleting %s %s: %w", kind, id, err)
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			return 0, ErrConflict
		}

		payload, err := assembleObject(row)
		if err != nil {
			return 0, err
		}
		ev := model.WatchEvent{
			Type:            model.WatchEventModified,
			Kind:            kind,
			ResourceVersion: newRV,
			Object:          payload,
			ObjectID:        row.ID,
			TenantID:        row.TenantID,
			NodeID:          row.NodeID,
		}
		if err := tx.appendEvent(ctx, ev, now); err != nil {
			return 0, err
		}
		return newRV, nil
	}

	newRV, err := tx.nextRV(ctx)
	if err != nil {
		return 0, err
	}
	res, err := tx.tx.ExecContext(ctx, `
		DELETE FROM resources WHERE kind = ? AND id = ? AND resource_version = ?
	`, string(kind), id, expectedRV)
	if err != nil {
		return 0, fmt.Errorf("delete %s %s: %w", kind, id, err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return 0, ErrConflict
	}

	row.ResourceVersion = newRV
	row.UpdatedAt = formatStoreTime(now)
	payload, err := assembleObject(row)
	if err != nil {
		return 0, err
	}
	ev := model.WatchEvent{
		Type:            model.WatchEventDeleted,
		Kind:            kind,
		ResourceVersion: newRV,
		Object:          payload,
		ObjectID:        row.ID,
		TenantID:        row.TenantID,
		NodeID:          row.NodeID,
	}
	if err := tx.appendEvent(ctx, ev, now); err != nil {
		return 0, err
	}
	return newRV, nil
}

// AppendAuditEvent persists a security or state-mutation audit record.
func (s *Store) AppendAuditEvent(ctx context.Context, ev *model.AuditEvent) error {
	return s.WithTx(ctx, func(tx *Tx) error {
		return tx.AppendAuditEvent(ctx, ev)
	})
}

// AppendAuditEvent persists an audit record inside an existing write transaction.
func (tx *Tx) AppendAuditEvent(ctx context.Context, ev *model.AuditEvent) error {
	if ev == nil {
		return errors.New("audit event is nil")
	}
	if ev.ID == "" {
		ev.ID = NewAuditID()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	detailsJSON := "{}"
	if len(ev.Details) > 0 {
		b, err := json.Marshal(ev.Details)
		if err != nil {
			return fmt.Errorf("marshal audit details: %w", err)
		}
		detailsJSON = string(b)
	}

	_, err := tx.tx.ExecContext(ctx, `
		INSERT INTO audit_events (id, tenant_id, actor_id, action, resource_kind, resource_id, result, details_json, remote_addr, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		ev.ID,
		ev.TenantID,
		ev.ActorID,
		ev.Action,
		string(ev.ResourceKind),
		ev.ResourceID,
		ev.Result,
		detailsJSON,
		ev.RemoteAddr,
		formatStoreTime(ev.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}

// ListAuditEvents returns the most recent audit events (optionally filtered by tenantID) from readerDB.
func (s *Store) ListAuditEvents(ctx context.Context, tenantID string, limit int) ([]model.AuditEvent, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}

	var rows *sql.Rows
	var err error
	if tenantID != "" {
		rows, err = s.readerDB.QueryContext(ctx, `
			SELECT id, tenant_id, actor_id, action, resource_kind, resource_id, result, details_json, remote_addr, created_at
			FROM audit_events
			WHERE tenant_id = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		`, tenantID, limit)
	} else {
		rows, err = s.readerDB.QueryContext(ctx, `
			SELECT id, tenant_id, actor_id, action, resource_kind, resource_id, result, details_json, remote_addr, created_at
			FROM audit_events
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list audit events: %w", err)
	}
	defer rows.Close()

	var events []model.AuditEvent
	for rows.Next() {
		var (
			ev          model.AuditEvent
			kindStr     string
			detailsJSON string
			createdStr  string
		)
		if err := rows.Scan(
			&ev.ID, &ev.TenantID, &ev.ActorID, &ev.Action,
			&kindStr, &ev.ResourceID, &ev.Result, &detailsJSON, &ev.RemoteAddr, &createdStr,
		); err != nil {
			return nil, err
		}
		ev.ResourceKind = model.ObjectKind(kindStr)
		if detailsJSON != "" && detailsJSON != "{}" {
			_ = json.Unmarshal([]byte(detailsJSON), &ev.Details)
		}
		if t, err := time.Parse(time.RFC3339Nano, createdStr); err == nil {
			ev.CreatedAt = t
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// --- internal helpers ---

const selectResourceColumns = `
	SELECT kind, id, tenant_id, name, node_id, phase,
	       generation, resource_version,
	       labels_json, annotations_json, finalizers_json, deletion_time,
	       spec_json, binding_json, status_json,
	       created_at, updated_at
	FROM resources
`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanResourceRow(sc rowScanner) (*resourceRow, error) {
	var r resourceRow
	var kindStr string
	err := sc.Scan(
		&kindStr, &r.ID, &r.TenantID, &r.Name, &r.NodeID, &r.Phase,
		&r.Generation, &r.ResourceVersion,
		&r.LabelsJSON, &r.AnnotationsJSON, &r.FinalizersJSON, &r.DeletionTime,
		&r.SpecJSON, &r.BindingJSON, &r.StatusJSON,
		&r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.Kind = model.ObjectKind(kindStr)
	return &r, nil
}

func (tx *Tx) getRow(ctx context.Context, kind model.ObjectKind, id string) (*resourceRow, error) {
	return scanResourceRow(tx.tx.QueryRowContext(ctx, selectResourceColumns+` WHERE kind = ? AND id = ?`, string(kind), id))
}

func disassembleObject(kind model.ObjectKind, obj any) (*resourceRow, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("marshal object: %w", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("object must serialize to JSON object: %w", err)
	}

	var meta model.ObjectMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("extract object meta: %w", err)
	}

	labelsBytes, err := marshalMapOrEmpty(meta.Labels)
	if err != nil {
		return nil, err
	}
	annBytes, err := marshalMapOrEmpty(meta.Annotations)
	if err != nil {
		return nil, err
	}
	finBytes, err := marshalSliceOrEmpty(meta.Finalizers)
	if err != nil {
		return nil, err
	}

	row := &resourceRow{
		Kind:            kind,
		ID:              meta.ID,
		TenantID:        meta.TenantID,
		Name:            meta.Name,
		LabelsJSON:      string(labelsBytes),
		AnnotationsJSON: string(annBytes),
		FinalizersJSON:  string(finBytes),
		SpecJSON:        "{}",
		StatusJSON:      "{}",
	}
	if meta.DeletionTime != nil && !meta.DeletionTime.IsZero() {
		row.DeletionTime = sql.NullString{String: formatStoreTime(*meta.DeletionTime), Valid: true}
	}

	if specRaw, ok := top["spec"]; ok && len(specRaw) > 0 && string(specRaw) != "null" {
		row.SpecJSON = string(specRaw)
	} else {
		// Flat object (e.g., User, APIKey, NodeToken): collect non-meta, non-binding, non-status fields.
		extra := make(map[string]json.RawMessage)
		for k, v := range top {
			if _, isMeta := metaJSONKeys[k]; isMeta {
				continue
			}
			if k == "spec" || k == "binding" || k == "status" {
				continue
			}
			extra[k] = v
		}
		if len(extra) > 0 {
			extra[flatSpecSentinel] = json.RawMessage("true")
			b, err := json.Marshal(extra)
			if err != nil {
				return nil, err
			}
			row.SpecJSON = string(b)
		}
	}

	if bindRaw, ok := top["binding"]; ok && len(bindRaw) > 0 && string(bindRaw) != "null" {
		row.BindingJSON = sql.NullString{String: string(bindRaw), Valid: true}
	}

	if statusRaw, ok := top["status"]; ok && len(statusRaw) > 0 && string(statusRaw) != "null" {
		row.StatusJSON = string(statusRaw)
		row.Phase = extractJSONStringField(statusRaw, "phase")
	}

	// Derive indexed node_id: binding.node_id > spec.node_id > (Node id).
	if row.BindingJSON.Valid {
		row.NodeID = extractJSONStringField([]byte(row.BindingJSON.String), "node_id")
	}
	if row.NodeID == "" {
		row.NodeID = extractJSONStringField([]byte(row.SpecJSON), "node_id")
	}
	if row.NodeID == "" && kind == model.KindNode {
		row.NodeID = row.ID
	}

	return row, nil
}

func assembleObject(row *resourceRow) (json.RawMessage, error) {
	out := make(map[string]json.RawMessage, 16)

	setStr := func(k, v string) {
		b, _ := json.Marshal(v)
		out[k] = b
	}
	setInt := func(k string, v int64) {
		b, _ := json.Marshal(v)
		out[k] = b
	}

	setStr("id", row.ID)
	setStr("name", row.Name)
	setStr("tenant_id", row.TenantID)
	setInt("generation", row.Generation)
	setInt("resource_version", row.ResourceVersion)
	setStr("created_at", row.CreatedAt)
	setStr("updated_at", row.UpdatedAt)

	if row.LabelsJSON != "" && row.LabelsJSON != "{}" && row.LabelsJSON != "null" {
		out["labels"] = json.RawMessage(row.LabelsJSON)
	}
	if row.AnnotationsJSON != "" && row.AnnotationsJSON != "{}" && row.AnnotationsJSON != "null" {
		out["annotations"] = json.RawMessage(row.AnnotationsJSON)
	}
	if row.FinalizersJSON != "" && row.FinalizersJSON != "[]" && row.FinalizersJSON != "null" {
		out["finalizers"] = json.RawMessage(row.FinalizersJSON)
	}
	if row.DeletionTime.Valid && row.DeletionTime.String != "" {
		setStr("deletion_time", row.DeletionTime.String)
	}

	isFlat, cleanSpec := unwrapFlatSpec(row.SpecJSON)
	if isFlat {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(cleanSpec, &fields); err == nil {
			for k, v := range fields {
				if _, isMeta := metaJSONKeys[k]; isMeta {
					continue
				}
				if k == "spec" || k == "binding" || k == "status" {
					continue
				}
				out[k] = v
			}
		}
	} else if len(cleanSpec) > 0 && string(cleanSpec) != "null" {
		out["spec"] = cleanSpec
	}

	if row.BindingJSON.Valid && row.BindingJSON.String != "" && row.BindingJSON.String != "null" {
		out["binding"] = json.RawMessage(row.BindingJSON.String)
	}
	if row.StatusJSON != "" && row.StatusJSON != "null" && !isFlat {
		out["status"] = json.RawMessage(row.StatusJSON)
	}

	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func rowToObjectMeta(row *resourceRow) (model.ObjectMeta, error) {
	meta := model.ObjectMeta{
		ID:              row.ID,
		Name:            row.Name,
		TenantID:        row.TenantID,
		Generation:      row.Generation,
		ResourceVersion: row.ResourceVersion,
	}
	if row.LabelsJSON != "" && row.LabelsJSON != "{}" {
		if err := json.Unmarshal([]byte(row.LabelsJSON), &meta.Labels); err != nil {
			return model.ObjectMeta{}, fmt.Errorf("decode labels for %s %s: %w", row.Kind, row.ID, err)
		}
	}
	if row.AnnotationsJSON != "" && row.AnnotationsJSON != "{}" {
		if err := json.Unmarshal([]byte(row.AnnotationsJSON), &meta.Annotations); err != nil {
			return model.ObjectMeta{}, fmt.Errorf("decode annotations for %s %s: %w", row.Kind, row.ID, err)
		}
	}
	if row.FinalizersJSON != "" && row.FinalizersJSON != "[]" {
		if err := json.Unmarshal([]byte(row.FinalizersJSON), &meta.Finalizers); err != nil {
			return model.ObjectMeta{}, fmt.Errorf("decode finalizers for %s %s: %w", row.Kind, row.ID, err)
		}
	}
	if row.DeletionTime.Valid && row.DeletionTime.String != "" {
		if t, err := time.Parse(time.RFC3339Nano, row.DeletionTime.String); err == nil {
			meta.DeletionTime = &t
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, row.CreatedAt); err == nil {
		meta.CreatedAt = t
	}
	if t, err := time.Parse(time.RFC3339Nano, row.UpdatedAt); err == nil {
		meta.UpdatedAt = t
	}
	return meta, nil
}

func unwrapFlatSpec(specJSON string) (bool, json.RawMessage) {
	if specJSON == "" {
		return false, json.RawMessage("{}")
	}
	if !strings.Contains(specJSON, flatSpecSentinel) {
		return false, json.RawMessage(specJSON)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(specJSON), &m); err != nil {
		return false, json.RawMessage(specJSON)
	}
	if _, ok := m[flatSpecSentinel]; !ok {
		return false, json.RawMessage(specJSON)
	}
	delete(m, flatSpecSentinel)
	b, err := json.Marshal(m)
	if err != nil {
		return false, json.RawMessage(specJSON)
	}
	return true, json.RawMessage(b)
}

func wrapFlatSpec(specBytes []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(specBytes, &m); err != nil {
		return nil, fmt.Errorf("marshal flat spec: %w", err)
	}
	if m == nil {
		m = make(map[string]json.RawMessage)
	}
	for k := range metaJSONKeys {
		delete(m, k)
	}
	delete(m, "spec")
	delete(m, "binding")
	delete(m, "status")
	m[flatSpecSentinel] = json.RawMessage("true")
	return json.Marshal(m)
}

func extractJSONStringField(raw []byte, field string) string {
	if len(raw) == 0 || string(raw) == "{}" || string(raw) == "null" {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	val, ok := m[field]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(val, &s); err != nil {
		return ""
	}
	return s
}

func matchesLabels(labelsJSON string, selector map[string]string) bool {
	if len(selector) == 0 {
		return true
	}
	if labelsJSON == "" || labelsJSON == "{}" {
		return false
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
		return false
	}
	for k, v := range selector {
		if lv, ok := labels[k]; !ok || lv != v {
			return false
		}
	}
	return true
}

func marshalMapOrEmpty(m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(m)
}

func marshalSliceOrEmpty(s []string) ([]byte, error) {
	if len(s) == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal(s)
}

func isNonNilPointer(v any) bool {
	if v == nil {
		return false
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Ptr && !rv.IsNil()
}

func unmarshalOutput(payload json.RawMessage, out any) error {
	if out == nil {
		return nil
	}
	if rawPtr, ok := out.(*json.RawMessage); ok {
		cp := make(json.RawMessage, len(payload))
		copy(cp, payload)
		*rawPtr = cp
		return nil
	}
	return json.Unmarshal(payload, out)
}
