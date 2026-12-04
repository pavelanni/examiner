package store

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/pavelanni/examiner/internal/model"
)

// TestRecoverInterruptedSessions preserves variants and grading data across a restart.
func TestRecoverInterruptedSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exam.db")
	open := func() *Store {
		t.Helper()
		s, err := New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	s := open()
	bp, qs := sessionEnv(t, s)
	order := []int64{qs[2], qs[0], qs[1]}
	var before []*model.SessionView
	for i, status := range []model.SessionStatus{model.StatusInProgress, model.StatusSubmitted, model.StatusGrading, model.StatusGraded, model.StatusReviewed} {
		sess, _, err := s.StartSession(bp, int64(100+i), "t", order, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateSessionStatus(sess.ID, model.StatusSubmitted); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateSessionStatus(sess.ID, status); err != nil {
			t.Fatal(err)
		}
		threads, err := s.GetThreadsForSession(sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddMessage(model.Message{ThreadID: threads[0].ID, Role: model.RoleStudent, Content: "saved answer"}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertScore(model.QuestionScore{ThreadID: threads[0].ID, LLMScore: 4, LLMFeedback: "saved feedback"}); err != nil {
			t.Fatal(err)
		}
		view, err := s.GetSessionView(sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, view)
	}
	// Legacy attempts with unknown scopes can share a student and blueprint.
	for range 2 {
		id, err := s.CreateSession(bp, 7, order)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateSessionStatus(id, model.StatusGrading); err != nil {
			t.Fatal(err)
		}
		view, err := s.GetSessionView(id)
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, view)
	}
	// Merely opening another handle must not reset a live grading request.
	other := open()
	if live, err := other.GetSession(before[2].Session.ID); err != nil || live.Status != model.StatusGrading {
		t.Fatalf("opening a store reset active grading: %+v, %v", live, err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if n, err := s.RecoverInterruptedSessions(); err != nil || n != 4 {
		t.Fatalf("recovered = %d, %v; want 4", n, err)
	}
	for _, want := range before {
		got, err := s.GetSessionView(want.Session.ID)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("recovery changed data beyond status: got %+v, want %+v, error %v", got, want, err)
		}
		if ids := threadQuestionIDs(t, s, want.Session.ID); !slices.Equal(ids, order) {
			t.Fatalf("question order changed: %v, want %v", ids, order)
		}
	}
	if n, err := s.RecoverInterruptedSessions(); err != nil || n != 0 {
		t.Fatalf("repeated recovery = %d, %v; want 0", n, err)
	}
}

// An older submitted attempt can finish even when another attempt occupies its scope.
func TestRecoveryQueuesLegacyAttemptsWithOverlappingScopes(t *testing.T) {
	s := newTestStore(t)
	bp, qs := sessionEnv(t, s)
	first, _, err := s.StartSession(bp, 7, "t", qs, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSessionStatus(first.ID, model.StatusGrading); err != nil {
		t.Fatal(err)
	}
	// A conflicting active scope can exist in manually modified/older data.
	if _, err := s.db.Exec(`INSERT INTO exam_sessions (blueprint_id, student_id, topic, topic_known, status, started_at)
		VALUES (?, 7, 't', 1, 'in_progress', CURRENT_TIMESTAMP)`, bp); err != nil {
		t.Fatal(err)
	}
	other, _, err := s.StartSession(bp, 8, "t", qs, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSessionStatus(other.ID, model.StatusSubmitted); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RecoverInterruptedSessions(); err != nil || n != 2 {
		t.Fatalf("queued %d attempts: %v", n, err)
	}
	for _, id := range []int64{first.ID, other.ID} {
		progress, err := s.GradingProgress(id)
		if err != nil || len(progress) != len(qs) {
			t.Fatalf("legacy grading for %d: %+v, %v", id, progress, err)
		}
	}
	for id, want := range map[int64]model.SessionStatus{first.ID: model.StatusGrading, other.ID: model.StatusSubmitted} {
		got, err := s.GetSession(id)
		if err != nil || got.Status != want {
			t.Fatalf("changed original status: %+v, %v; want %s", got, err, want)
		}
	}
}

func TestLegacyRecoveryReusesRealZeroAndReplacesSyntheticZero(t *testing.T) {
	s := newTestStore(t)
	bp, qs := sessionEnv(t, s)
	id, err := s.CreateSession(bp, 1, qs[:2])
	if err != nil {
		t.Fatal(err)
	}
	threads, err := s.GetThreadsForSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSessionStatus(id, model.StatusSubmitted); err != nil {
		t.Fatal(err)
	}
	for i, feedback := range []string{"Incorrect answer", "Grading error: unavailable"} {
		if err := s.UpsertScore(model.QuestionScore{ThreadID: threads[i].ID, LLMFeedback: feedback}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RecoverInterruptedSessions(); err != nil {
		t.Fatal(err)
	}
	job := claimJob(t, s)
	if job.ThreadID != threads[1].ID {
		t.Fatal("valid zero was regraded")
	}
	if sc, err := s.GetScore(job.ThreadID); err != nil || sc != nil {
		t.Fatalf("legacy synthetic zero: %+v %v", sc, err)
	}
	if err := s.FinishGrading(job, model.QuestionScore{LLMScore: 8}); err != nil {
		t.Fatal(err)
	}
	if g, err := s.GetGrade(id); err != nil || g == nil || g.LLMGrade != 40 {
		t.Fatalf("legacy grade: %+v, %v", g, err)
	}
	exported, err := s.ExportAllSessions()
	if err != nil || len(exported) != 1 || len(exported[0].Questions) != 2 {
		t.Fatalf("legacy export: %+v, %v", exported, err)
	}
	zero := exported[0].Questions[0].LLMScore
	if zero == nil || *zero != 0 || exported[0].LLMGrade == nil || *exported[0].LLMGrade != 40 {
		t.Fatalf("lost genuine zero in export: %+v", exported[0])
	}
}

func TestScheduledRetrySurvivesRestart(t *testing.T) {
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
	first := claimJob(t, s)
	after := time.Now().Add(time.Hour).UnixMilli()
	deadline := after + 1000
	if err := s.ReserveGradeAttempt(t.Context(), first, time.UnixMilli(deadline)); err != nil {
		t.Fatal(err)
	}
	if err := s.FailGrading(first, "HTTP 429", after, deadline); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openEvaluationStore(t, path)
	if _, err := s.RecoverInterruptedSessions(); err != nil {
		t.Fatal(err)
	}
	if job, err := s.ClaimEvaluation(false); err != nil || job != nil {
		t.Fatalf("ignored retry delay: %+v, %v", job, err)
	}
	if _, err := s.db.Exec(`UPDATE evaluation_jobs SET ready_at=0 WHERE id=?`, first.ID); err != nil {
		t.Fatal(err)
	}
	retry := claimJob(t, s)
	if retry.Attempts != 1 || retry.Generation != 2 || retry.RetryDeadline != deadline || retry.ThreadID != first.ThreadID {
		t.Fatalf("lost retry budget: %+v", retry)
	}
	// Stopping before this retry dispatches must preserve the provider deadline.
	if err := s.ReleaseEvaluation(retry); err != nil {
		t.Fatal(err)
	}
	if again := claimJob(t, s); again.Attempts != retry.Attempts || again.RetryDeadline != deadline {
		t.Fatalf("unspent retry changed on release: %+v", again)
	}
}

func TestUpgradeRecoversPreviouslyReleasedGrade(t *testing.T) {
	s := newTestStore(t)
	bp, qs := sessionEnv(t, s)
	id, err := s.CreateSession(bp, 1, qs[:1])
	if err != nil {
		t.Fatal(err)
	}
	if err := s.QueueSubmission(id); err != nil {
		t.Fatal(err)
	}
	job := claimJob(t, s)
	if err := s.ReserveGradeAttempt(t.Context(), job, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	// The old SIGTERM release removed only the lease.
	if _, err := s.db.Exec(`UPDATE evaluation_jobs SET claimed_at=NULL WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecoverInterruptedSessions(); err != nil {
		t.Fatal(err)
	}
	if next := claimJob(t, s); next.ID != job.ID || next.Attempts != 1 || next.RetryDeadline != 0 {
		t.Fatalf("legacy interrupted dispatch: %+v", next)
	}
}

func TestInterruptedDispatchedRetryClearsItsSchedule(t *testing.T) {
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
	first := claimJob(t, s)
	deadline := time.Now().Add(time.Minute)
	if err := s.ReserveGradeAttempt(t.Context(), first, deadline); err != nil {
		t.Fatal(err)
	}
	if err := s.FailGrading(first, "HTTP 503", time.Now().UnixMilli(), deadline.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	retry := claimJob(t, s)
	if retry.Attempts != 1 || retry.RetryDeadline != deadline.UnixMilli() {
		t.Fatalf("scheduled retry: %+v", retry)
	}
	if err := s.ReserveGradeAttempt(t.Context(), retry, deadline); err != nil {
		t.Fatal(err)
	}
	var readyAt int64
	if err := s.db.QueryRow(`SELECT ready_at FROM evaluation_jobs WHERE id=?`, retry.ID).Scan(&readyAt); err != nil || readyAt != 0 {
		t.Fatalf("dispatched retry still scheduled: %d, %v", readyAt, err)
	}
	if _, err := s.db.Exec(`UPDATE evaluation_jobs SET retry_deadline=1 WHERE id=?`, retry.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseEvaluation(retry); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openEvaluationStore(t, path)
	if _, err := s.RecoverInterruptedSessions(); err != nil {
		t.Fatal(err)
	}
	next := claimJob(t, s)
	if next.ID != first.ID || next.SessionID != id || next.Attempts != 2 || next.RetryDeadline != 0 {
		t.Fatalf("restarted scheduled dispatch: %+v", next)
	}
}

func TestUpgradeDisambiguatesOldDueRetries(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		legacy, futureWait, liveDeadline bool
		attempts                         int
		wantFresh                        bool
	}{
		{"old due retry with two sends", true, false, false, 2, true},
		{"old due retry with a live deadline", true, false, true, 2, false},
		{"old first scheduled retry", true, false, false, 1, false},
		{"old future provider wait", true, true, false, 2, false},
		{"current due retry", false, false, false, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			old := claimJob(t, s)
			deadline, ready := int64(2), int64(1)
			if tc.liveDeadline {
				deadline = time.Now().Add(time.Hour).UnixMilli()
			}
			if tc.futureWait {
				ready = time.Now().Add(time.Hour).UnixMilli()
			}
			if _, err := s.db.Exec(`UPDATE evaluation_jobs SET attempts=?,ready_at=?,retry_deadline=?,claimed_at=NULL WHERE id=?`,
				tc.attempts, ready, deadline, old.ID); err != nil {
				t.Fatal(err)
			}
			if tc.legacy {
				if _, err := s.db.Exec(`ALTER TABLE evaluation_jobs DROP COLUMN legacy_due_retry`); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openEvaluationStore(t, path)
			if _, err := s.RecoverInterruptedSessions(); err != nil {
				t.Fatal(err)
			}
			if tc.futureWait {
				if j, err := s.ClaimEvaluation(false); err != nil || j != nil {
					t.Fatalf("provider delay lost: %+v, %v", j, err)
				}
				if _, err := s.db.Exec(`UPDATE evaluation_jobs SET ready_at=1 WHERE id=?`, old.ID); err != nil {
					t.Fatal(err)
				}
			}
			next := claimJob(t, s)
			want := deadline
			if tc.wantFresh {
				want = 0
			}
			if next.ID != old.ID || next.Attempts != tc.attempts || next.RetryDeadline != want {
				t.Fatalf("upgraded claim: %+v, want deadline %d and %d spent", next, want, tc.attempts)
			}
			if !tc.wantFresh {
				return
			}
			// Once a new attempt runs, later ordinary scheduled retries use
			// their own deadline, including after reopening the database.
			if err := s.ReserveGradeAttempt(t.Context(), next, time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := s.FailGrading(next, "HTTP 503", 1, 3); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openEvaluationStore(t, path)
			if later := claimJob(t, s); later.RetryDeadline != 3 || later.Attempts != next.Attempts+1 {
				t.Fatalf("migration reset a new scheduled retry: %+v", later)
			}
		})
	}
}
