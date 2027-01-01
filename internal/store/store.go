package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var (
	memDBCounter uint64
	gooseMu      sync.Mutex
)

// OpenOptions configures Store initialization.
type OpenOptions struct {
	// RingBufferSize sets the WatchBroker in-memory ring buffer capacity (defaults to 4096).
	RingBufferSize int
	// WatchBufferSize sets the per-subscriber bounded channel size (defaults to 256).
	WatchBufferSize int
}

// Store is the single authoritative SQLite WAL persistence engine and WatchBroker host.
type Store struct {
	writerDB *sql.DB
	readerDB *sql.DB
	dbPath   string
	isMem    bool

	writeMu sync.Mutex
	broker  *WatchBroker

	mu     sync.RWMutex
	closed bool
}

// Open initializes a SQLite WAL Store at dbPath (supports ":memory:" or a filesystem path)
// and runs embedded Goose migrations.
func Open(dbPath string, opts ...OpenOptions) (*Store, error) {
	var opt OpenOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	isMem := isMemoryDB(dbPath)
	var writerDSN, readerDSN string

	if isMem {
		id := atomic.AddUint64(&memDBCounter, 1)
		memName := fmt.Sprintf("compute_store_%d", id)
		base := fmt.Sprintf("file:%s?mode=memory&cache=shared", memName)
		writerDSN = base + "&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)"
		readerDSN = base + "&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	} else {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create store directory: %w", err)
			}
		}
		escaped := (&url.URL{Path: dbPath}).EscapedPath()
		writerDSN = fmt.Sprintf("file:%s?_txlock=immediate&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)", escaped)
		readerDSN = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=query_only(ON)", escaped)
	}

	writerDB, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open writer db: %w", err)
	}
	writerDB.SetMaxOpenConns(1)
	writerDB.SetMaxIdleConns(1)

	if err := writerDB.Ping(); err != nil {
		_ = writerDB.Close()
		return nil, fmt.Errorf("ping writer db: %w", err)
	}

	if err := runMigrations(writerDB); err != nil {
		_ = writerDB.Close()
		return nil, err
	}

	readerDB, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writerDB.Close()
		return nil, fmt.Errorf("open reader db: %w", err)
	}
	readerDB.SetMaxOpenConns(8)
	readerDB.SetMaxIdleConns(8)

	if err := readerDB.Ping(); err != nil {
		_ = readerDB.Close()
		_ = writerDB.Close()
		return nil, fmt.Errorf("ping reader db: %w", err)
	}

	s := &Store{
		writerDB: writerDB,
		readerDB: readerDB,
		dbPath:   dbPath,
		isMem:    isMem,
	}
	s.broker = NewWatchBroker(s.queryEventsSince, opt.RingBufferSize, opt.WatchBufferSize)
	return s, nil
}

func isMemoryDB(dbPath string) bool {
	return dbPath == "" || dbPath == ":memory:" || strings.Contains(dbPath, "mode=memory") || strings.Contains(dbPath, ":memory:")
}

func runMigrations(db *sql.DB) error {
	gooseMu.Lock()
	defer gooseMu.Unlock()

	goose.SetLogger(goose.NopLogger())
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		return fmt.Errorf("set goose dialect: %w", err)
	}
	if err := goose.Up(db, "migrations"); err != nil {
		return fmt.Errorf("run store migrations: %w", err)
	}
	return nil
}

// Broker returns the Store's WatchBroker.
func (s *Store) Broker() *WatchBroker {
	return s.broker
}

// Close shuts down the WatchBroker and closes both reader and writer SQLite pools.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	if s.broker != nil {
		s.broker.Close()
	}

	// Wait for any in-flight WithTx to finish before closing writerDB.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var firstErr error
	if s.readerDB != nil {
		if err := s.readerDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.writerDB != nil {
		if err := s.writerDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Store) checkOpen() error {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return ErrStoreClosed
	}
	return nil
}

// LatestResourceVersion returns the current global monotonic resource_version from readerDB.
func (s *Store) LatestResourceVersion(ctx context.Context) (int64, error) {
	if err := s.checkOpen(); err != nil {
		return 0, err
	}
	var rv int64
	if err := s.readerDB.QueryRowContext(ctx, `SELECT value FROM rv_sequence WHERE id = 1`).Scan(&rv); err != nil {
		return 0, fmt.Errorf("query latest resource version: %w", err)
	}
	return rv, nil
}

// PruneEvents removes old entries from resource_events, retaining at most keepLastN most recent events.
func (s *Store) PruneEvents(ctx context.Context, keepLastN int) error {
	if keepLastN < 0 {
		keepLastN = 0
	}
	return s.WithTx(ctx, func(tx *Tx) error {
		if keepLastN == 0 {
			_, err := tx.tx.ExecContext(ctx, `DELETE FROM resource_events`)
			return err
		}
		var cutoffRV int64
		err := tx.tx.QueryRowContext(ctx, `
			SELECT rv FROM resource_events ORDER BY rv DESC LIMIT 1 OFFSET ?
		`, keepLastN-1).Scan(&cutoffRV)
		if err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return err
		}
		_, err = tx.tx.ExecContext(ctx, `DELETE FROM resource_events WHERE rv < ?`, cutoffRV)
		return err
	})
}
