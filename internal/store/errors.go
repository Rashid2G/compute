package store

import (
	"errors"
	"strings"
)

var (
	// ErrNotFound is returned when the requested resource does not exist.
	ErrNotFound = errors.New("store: resource not found")

	// ErrConflict is returned when an optimistic concurrency check fails due to a resource_version mismatch.
	ErrConflict = errors.New("store: resource version conflict")

	// ErrAlreadyExists is returned when inserting a resource violates a primary key or unique name constraint.
	ErrAlreadyExists = errors.New("store: resource already exists")

	// ErrStoreClosed is returned when an operation is attempted on a closed Store.
	ErrStoreClosed = errors.New("store: database closed")

	// ErrWatchClosed is returned when a watch stream is terminated (e.g. slow consumer or store shutdown).
	ErrWatchClosed = errors.New("store: watch closed")
)

// isUniqueConstraintErr checks whether an underlying SQLite error is a UNIQUE or PRIMARY KEY constraint violation.
func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "PRIMARY KEY constraint failed") ||
		strings.Contains(msg, "constraint failed: UNIQUE") ||
		strings.Contains(msg, "constraint failed: PRIMARY KEY")
}
