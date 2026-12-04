package store

import (
	"path/filepath"
	"testing"

	"github.com/pavelanni/examiner/internal/model"
)

func TestCompletedQuestionSurvivesBankEdit(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "new attempt", true: "upgraded database"}[legacy], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "exam.db")
			s := openEvaluationStore(t, path)
			bp, qs := sessionEnv(t, s)
			id, err := s.CreateSession(bp, 1, qs[:1])
			if err != nil {
				t.Fatal(err)
			}
			if err := s.QueueSubmission(id); err != nil {
				t.Fatal(err)
			}
			job := claimJob(t, s)
			if err := s.FinishGrading(job, model.QuestionScore{LLMScore: 7.3}); err != nil {
				t.Fatal(err)
			}
			before, err := s.GetQuestion(qs[0])
			if err != nil {
				t.Fatal(err)
			}
			if legacy {
				_, err := s.db.Exec(`DROP TRIGGER snapshot_completed_questions;
					DROP TABLE thread_question_snapshots;
					DELETE FROM schema_migrations WHERE name='thread_question_snapshots'`)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s = openEvaluationStore(t, path)
			}
			edited := before
			edited.Text, edited.Topic, edited.Rubric, edited.ModelAnswer = "New question", "New topic", "New rubric", "New answer"
			edited.Difficulty, edited.MaxPoints = model.DifficultyHard, 5
			if err := s.InQuestionTx(t.Context(), func(tx *QuestionTx) error { return tx.Update(edited) }); err != nil {
				t.Fatal(err)
			}
			if err := s.FinalizeGrade(id, 73, 1); err != nil {
				t.Fatal(err)
			}
			view, err := s.GetSessionView(id)
			if err != nil || view.Threads[0].Question != before || view.Threads[0].Score.LLMScore != 7.3 {
				t.Fatalf("historical review: %+v, %v", view, err)
			}
			exported, err := s.ExportAllSessions()
			if err != nil || len(exported) != 1 {
				t.Fatalf("export: %+v, %v", exported, err)
			}
			q := exported[0].Questions[0]
			if q.Text != before.Text || q.MaxPoints != 10 || q.Rubric != before.Rubric || *q.LLMScore != 7.3 {
				t.Fatalf("historical export: %+v", q)
			}
			active, err := s.CreateSession(bp, 2, qs[:1])
			if err != nil {
				t.Fatal(err)
			}
			view, err = s.GetSessionView(active)
			if err != nil || view.Threads[0].Question.Text != edited.Text || view.Threads[0].Question.MaxPoints != 5 {
				t.Fatalf("fresh attempt: %+v, %v", view, err)
			}
		})
	}
}
