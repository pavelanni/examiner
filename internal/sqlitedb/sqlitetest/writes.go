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

	"github.com/pavelanni/examiner/internal/sqlitedb"
)

// OrderedWrites waits until both writers reach BeginTx, then lets the first
// finish before the second acquires the write lock. Any status checks ahead
// of BeginTx have therefore observed the same pre-write state.
func OrderedWrites(t *testing.T, path string, first, second func(*sql.DB) error) (error, error) {
	t.Helper()
	entered := make(chan struct{}, 2)
	start := func(write func(*sql.DB) error) (func(), <-chan error) {
		gate := beginGate{path: path, entered: entered, resume: make(chan struct{})}
		resume := sync.OnceFunc(func() { close(gate.resume) })
		db := sql.OpenDB(gate)
		t.Cleanup(func() { resume(); _ = db.Close() })
		done := make(chan error, 1)
		go func() { done <- write(db) }()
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

type beginGate struct {
	path            string
	entered, resume chan struct{}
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
	c.gate.entered <- struct{}{}
	select {
	case <-c.gate.resume:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	conn, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("SQLite driver does not support BeginTx")
	}
	return conn.BeginTx(ctx, opts)
}
