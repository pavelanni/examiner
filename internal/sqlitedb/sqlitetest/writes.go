// Package sqlitetest coordinates concurrent SQLite writes in integration tests.
package sqlitetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/pavelanni/examiner/internal/sqlitedb"
)

// WriteSchedule runs two store operations on independent connections to one SQLite file.
type WriteSchedule func(t *testing.T, path string, first, second func(*sql.DB) error) (error, error)

// OrderedWrites waits until both writers reach BeginTx, then lets the first
// finish before the second acquires the write lock. Any status checks ahead
// of BeginTx have therefore observed the same pre-write state.
func OrderedWrites(t *testing.T, path string, first, second func(*sql.DB) error) (error, error) {
	t.Helper()
	entered := make(chan struct{}, 2)
	start := func(write func(*sql.DB) error) (func(), <-chan error) {
		proceed := make(chan struct{})
		gate := beginGate{path: path, beforeBegin: func() {
			entered <- struct{}{}
			<-proceed
		}}
		resume := sync.OnceFunc(func() { close(proceed) })
		done := startWrite(t, gate, write)
		t.Cleanup(resume)
		return resume, done
	}
	releaseFirst, firstDone := start(first)
	releaseSecond, secondDone := start(second)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("both writers must reach BeginTx")
		}
	}
	releaseFirst()
	firstErr := <-firstDone
	releaseSecond()
	return firstErr, <-secondDone
}

// OverlappingWrites holds the first real transaction immediately after BEGIN,
// before its status read or first mutation. The second writer enters BeginTx
// on another connection while the first still owns the SQLite write lock.
func OverlappingWrites(t *testing.T, path string, first, second func(*sql.DB) error) (error, error) {
	t.Helper()
	held := make(chan struct{})
	release := make(chan struct{})
	unlock := sync.OnceFunc(func() { close(release) })
	defer unlock()
	firstDone := startWrite(t, beginGate{path: path, afterBegin: func() {
		close(held)
		<-release
	}}, first)
	select {
	case <-held:
	case err := <-firstDone:
		t.Fatalf("first writer did not begin a transaction: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first writer did not reach BEGIN")
	}

	entered := make(chan struct{})
	secondDone := startWrite(t, beginGate{path: path, beforeBegin: func() { close(entered) }}, second)
	select {
	case <-entered:
	case err := <-secondDone:
		t.Fatalf("second writer did not begin a transaction: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("second writer did not reach BEGIN")
	}

	// Keep the first transaction open while a third connection exhausts a short
	// busy timeout. This verifies real SQLite contention at BEGIN even if the OS
	// delays the second goroutine. Its own connection uses the production timeout.
	probe, err := sql.Open("sqlite", sqlitedb.DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	probe.SetMaxOpenConns(1)
	if _, err := probe.Exec("PRAGMA busy_timeout=50"); err != nil {
		t.Fatal(err)
	}
	probeTx, err := probe.Begin()
	if err == nil {
		_ = probeTx.Rollback()
		t.Fatal("competing BEGIN succeeded while the first transaction was open")
	}
	var busy *sqlite.Error
	if !errors.As(err, &busy) || busy.Code() != sqlite3.SQLITE_BUSY {
		t.Fatalf("expected SQLITE_BUSY from the short-timeout probe, got %v", err)
	}

	unlock()
	return <-firstDone, <-secondDone
}

func startWrite(t *testing.T, gate beginGate, write func(*sql.DB) error) <-chan error {
	t.Helper()
	db := sql.OpenDB(gate)
	t.Cleanup(func() { _ = db.Close() })
	done := make(chan error, 1)
	go func() { done <- write(db) }()
	return done
}

type beginGate struct {
	path                    string
	beforeBegin, afterBegin func()
}

func (g beginGate) Driver() driver.Driver { return &sqlite.Driver{} }

func (g beginGate) Connect(context.Context) (driver.Conn, error) {
	conn, err := g.Driver().Open(sqlitedb.DSN(g.path))
	if err != nil {
		return nil, err
	}
	return gatedConn{Conn: conn, gate: g}, nil
}

type gatedConn struct {
	driver.Conn
	gate beginGate
}

func (c gatedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	conn, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("SQLite driver does not support BeginTx")
	}
	if c.gate.beforeBegin != nil {
		c.gate.beforeBegin()
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err == nil && c.gate.afterBegin != nil {
		c.gate.afterBegin()
	}
	return tx, err
}
