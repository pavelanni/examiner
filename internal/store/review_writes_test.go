package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/pavelanni/examiner/internal/model"
	"github.com/pavelanni/examiner/internal/sqlitedb"
)

func TestReviewWritesCommitOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review.db")
	first := openEvaluationStore(t, path)
	other := openEvaluationStore(t, path)
	bp, qs := sessionEnv(t, first)
	id, err := first.CreateSession(bp, 1, qs[:1])
	if err != nil {
		t.Fatal(err)
	}
	if err := first.QueueSubmission(id); err != nil {
		t.Fatal(err)
	}
	job := claimJob(t, first)
	if err := first.FinishGrading(job, model.QuestionScore{LLMScore: 7.3}); err != nil {
		t.Fatal(err)
	}
	if err := first.UpdateTeacherScore(job.ThreadID, 7.3, "original"); err != nil {
		t.Fatal(err)
	}

	if _, err := first.db.Exec(`CREATE TRIGGER fail_confirmation BEFORE UPDATE OF status ON exam_sessions
		WHEN NEW.status='reviewed' BEGIN SELECT RAISE(ABORT,'test rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if err := first.FinalizeGrade(id, 41, 1); err == nil {
		t.Fatal("confirmation succeeded under a failing status trigger")
	}
	view, err := other.GetSessionView(id)
	if err != nil || view.Session.Status != model.StatusGraded || view.Grade.FinalGrade != nil || view.Grade.ReviewedBy != nil || view.Grade.ReviewedAt != nil {
		t.Fatalf("partial confirmation: %+v, %v", view, err)
	}
	if _, err := first.db.Exec("DROP TRIGGER fail_confirmation"); err != nil {
		t.Fatal(err)
	}

	// Stop both connections inside FinalizeGrade, immediately before SQLite
	// takes its write lock. Any status check moved ahead of Begin would now
	// have seen 'graded' in both requests.
	gate := beginGate{path: path, entered: make(chan struct{}, 2), resume: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gate.resume) })
	defer release()
	results := make([]error, 2)
	scores := []float64{41, 76}
	done := make(chan int, 2)
	for i := range 2 {
		db := sql.OpenDB(gate)
		t.Cleanup(func() { _ = db.Close() })
		go func() {
			conn := &Store{db: db}
			results[i] = conn.FinalizeGrade(id, scores[i], int64(i+1))
			done <- i
		}()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		select {
		case <-gate.entered:
		case <-ctx.Done():
			t.Fatal("both finalizers must reach Begin")
		}
	}
	release()
	winner, loser := <-done, <-done
	if results[winner] != nil {
		winner, loser = loser, winner
	}
	if results[winner] != nil || !errors.Is(results[loser], ErrNotAwaitingReview) {
		t.Fatalf("concurrent confirmations: %v", results)
	}
	if err := other.UpdateTeacherScore(job.ThreadID, 2, "stale"); !errors.Is(err, ErrNotAwaitingReview) {
		t.Fatalf("stale score: %v", err)
	}
	view, err = first.GetSessionView(id)
	if err != nil || view.Session.Status != model.StatusReviewed || view.Grade.FinalGrade == nil || *view.Grade.FinalGrade != scores[winner] ||
		view.Grade.ReviewedBy == nil || *view.Grade.ReviewedBy != int64(winner+1) || view.Grade.ReviewedAt == nil ||
		*view.Threads[0].Score.TeacherScore != 7.3 || view.Threads[0].Score.TeacherComment != "original" {
		t.Fatalf("stored result differs from winning review: %+v, %v", view, err)
	}
}

// beginGate observes real transactions without adding test hooks to the store.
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
	<-c.gate.resume
	conn, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("SQLite driver does not support BeginTx")
	}
	return conn.BeginTx(ctx, opts)
}
