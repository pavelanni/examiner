package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/pavelanni/examiner/internal/model"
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

	start := make(chan struct{})
	results := make([]error, 2)
	scores := []float64{41, 76}
	done := make(chan int, 2)
	for i, conn := range []*Store{first, other} {
		go func() {
			<-start
			results[i] = conn.FinalizeGrade(id, scores[i], int64(i+1))
			done <- i
		}()
	}
	close(start)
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
