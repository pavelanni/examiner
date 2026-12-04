package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/pavelanni/examiner/internal/model"
	"github.com/pavelanni/examiner/internal/sqlitedb/sqlitetest"
)

func TestReviewWritesCommitOnce(t *testing.T) {
	t.Run("ordered", func(t *testing.T) { testReviewWritesCommitOnce(t, sqlitetest.OrderedWrites) })
	t.Run("overlapping", func(t *testing.T) { testReviewWritesCommitOnce(t, sqlitetest.OverlappingWrites) })
}

func testReviewWritesCommitOnce(t *testing.T, run sqlitetest.WriteSchedule) {
	t.Helper()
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

	winner, loser := run(t, path,
		func(db *sql.DB) error { return (&Store{db: db}).FinalizeGrade(id, 41, 1) },
		func(db *sql.DB) error { return (&Store{db: db}).FinalizeGrade(id, 76, 2) },
	)
	if winner != nil || !errors.Is(loser, ErrNotAwaitingReview) {
		t.Fatalf("concurrent confirmations: %v, %v", winner, loser)
	}
	if err := other.UpdateTeacherScore(job.ThreadID, 2, "stale"); !errors.Is(err, ErrNotAwaitingReview) {
		t.Fatalf("stale score: %v", err)
	}
	view, err = first.GetSessionView(id)
	if err != nil || view.Session.Status != model.StatusReviewed || view.Grade.FinalGrade == nil || *view.Grade.FinalGrade != 41 ||
		view.Grade.ReviewedBy == nil || *view.Grade.ReviewedBy != 1 || view.Grade.ReviewedAt == nil ||
		*view.Threads[0].Score.TeacherScore != 7.3 || view.Threads[0].Score.TeacherComment != "original" {
		t.Fatalf("stored result differs from winning review: %+v, %v", view, err)
	}
}
