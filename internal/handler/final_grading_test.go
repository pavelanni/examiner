package handler

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pavelanni/examiner/internal/llm"
	"github.com/pavelanni/examiner/internal/model"
	"github.com/pavelanni/examiner/internal/sqlitedb"
	"github.com/pavelanni/examiner/internal/store"
)

// Exercise the real retry policy and dispatcher with a controlled HTTP provider.
// A slow first call also keeps both submit requests independent of the model.
func TestFinalGradingRetriesAndStaffRecovery(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(fmt.Sprintf("persistent=%t", persistent), func(t *testing.T) {
			env := newRBACEnv(t)
			var calls atomic.Int32
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 1 {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				if n <= 2 || (persistent && n == 3) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"message":"private provider detail"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"score\":7,\"max_points\":10,\"feedback\":\"result\"}"}}]}`)
			}))
			t.Cleanup(upstream.Close)
			client, err := llm.New(upstream.URL, "test", "fake", "standard", llm.WithMaxRetries(2))
			if err != nil {
				t.Fatal(err)
			}
			env.h.llm = client
			if _, err := env.store.AddMessage(model.Message{ThreadID: env.threadA, Role: model.RoleStudent, Content: "saved"}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(env.h.StartWorkers(t.Context(), 2))
			submit := fmt.Sprintf("/exam/%d/submit", env.sessA)
			results := fmt.Sprintf("/results/%d", env.sessA)
			start := time.Now()
			codes := make(chan int, 2)
			for range 2 {
				go func() { codes <- env.do("studentA", http.MethodPost, submit, nil).Code }()
			}
			seen := map[int]int{}
			for range 2 {
				select {
				case code := <-codes:
					seen[code]++
				case <-time.After(time.Second):
					t.Fatal("submit waited for the model")
				}
			}
			if seen[303] != 1 || seen[409] != 1 || time.Since(start) >= time.Second {
				t.Fatalf("concurrent submission: %v after %s", seen, time.Since(start))
			}
			if page := env.do("studentA", http.MethodGet, results, nil); !strings.Contains(page.Body.String(), "every 2s") {
				t.Fatal("pending result does not poll")
			}
			close(release)
			want := model.StatusGraded
			if persistent {
				want = model.StatusGradingFailed
			}
			waitForState(t, func() bool {
				s, err := env.store.GetSession(env.sessA)
				return err == nil && s.Status == want
			})
			progress, err := env.store.GradingProgress(env.sessA)
			if err != nil || calls.Load() != 3 || progress[env.threadA].Attempts != 3 {
				t.Fatalf("provider calls %d, progress %+v, %v", calls.Load(), progress, err)
			}
			if persistent {
				score, err := env.store.GetScore(env.threadA)
				if err != nil || score != nil {
					t.Fatalf("published failed score: %+v, %v", score, err)
				}
				if grade, err := env.store.GetGrade(env.sessA); err != nil || grade != nil {
					t.Fatalf("published failed grade: %+v, %v", grade, err)
				}
				if p := progress[env.threadA]; p.State != "failed" || p.LastError != "HTTP 503" {
					t.Fatalf("diagnostics: %+v", p)
				}
				review := fmt.Sprintf("/review/%d", env.sessA)
				for _, role := range []string{"teacher", "admin"} {
					body := env.do(role, http.MethodGet, review, nil).Body.String()
					if !strings.Contains(body, "Retry grading") || !strings.Contains(body, "HTTP 503") || strings.Contains(body, "private provider detail") {
						t.Fatalf("diagnostics for %s: %s", role, body)
					}
				}
				studentBody := env.do("studentA", http.MethodGet, results, nil).Body.String()
				if !strings.Contains(studentBody, "Your answers are saved") || strings.Contains(studentBody, "HTTP 503") || strings.Contains(studentBody, "retry-grading") {
					t.Fatal("student failure view")
				}
				if rec := env.do("studentA", http.MethodPost, review+"/retry-grading", nil); rec.Code != 403 {
					t.Fatalf("student retry: %d", rec.Code)
				}
				if rec := env.do("admin", http.MethodPost, review+"/retry-grading", nil); rec.Code != 303 {
					t.Fatalf("admin retry: %d", rec.Code)
				}
				if rec := env.do("teacher", http.MethodPost, review+"/retry-grading", nil); rec.Code != 409 {
					t.Fatalf("duplicate staff retry: %d", rec.Code)
				}
				waitForState(t, func() bool {
					s, err := env.store.GetSession(env.sessA)
					return err == nil && s.Status == model.StatusGraded
				})
				if calls.Load() != 4 {
					t.Fatalf("manual retry repeated %d calls", calls.Load()-3)
				}
			}
			if grade, err := env.store.GetGrade(env.sessA); err != nil || grade == nil || grade.LLMGrade != 70 {
				t.Fatalf("grade: %+v, %v", grade, err)
			}
		})
	}
}

func TestFinalGradingRecoversInterruptedDispatch(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		restart    bool
		released   bool
		dispatches int
		want       model.SessionStatus
	}{
		{"startup recovers a remaining dispatch", true, false, 1, model.StatusGraded},
		{"polling recovers a remaining dispatch", false, false, 1, model.StatusGraded},
		{"graceful shutdown with one dispatch left", true, true, 1, model.StatusGraded},
		{"repeated graceful shutdowns exhaust dispatches", true, true, 2, model.StatusGradingFailed},
		{"repeated crashes exhaust dispatches", true, false, 2, model.StatusGradingFailed},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"score\":7,\"max_points\":10}"}}]}`)
			}))
			t.Cleanup(provider.Close)
			client, err := llm.New(provider.URL, "test", "fake", "standard", llm.WithMaxRetries(1), llm.WithTimeout(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "exam.db")
			env := newAnswerEnvWithDB(t, 0, client, path)
			if _, err := env.store.AddMessage(model.Message{ThreadID: env.threadID, Role: model.RoleStudent, Content: "saved answer"}); err != nil {
				t.Fatal(err)
			}
			if rec := env.submit(); rec.Code != http.StatusSeeOther {
				t.Fatalf("submit: %d", rec.Code)
			}
			db, err := sql.Open("sqlite", sqlitedb.DSN(path))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			claim := func(s *store.Store) store.EvaluationJob {
				t.Helper()
				job, err := s.ClaimEvaluation(false)
				if err != nil || job == nil {
					t.Fatalf("claim: %+v, %v", job, err)
				}
				return *job
			}
			job := claim(env.h.store)
			for range scenario.dispatches {
				_, score, err := env.h.evaluateJob(t.Context(), job)
				if err != nil || score == nil {
					t.Fatalf("dispatch before crash: score %+v, %v", score, err)
				}
				// Lose the response and age both timestamps without waiting for lease expiry.
				if _, err := db.Exec(`UPDATE evaluation_jobs SET claimed_at=datetime('now','-1 minute'),retry_deadline=? WHERE id=?`,
					time.Now().Add(-time.Second).UnixMilli(), job.ID); err != nil {
					t.Fatal(err)
				}
				if scenario.released {
					if err := env.h.store.ReleaseEvaluation(job); err != nil {
						t.Fatal(err)
					}
					var deadline int64
					if err := db.QueryRow(`SELECT retry_deadline FROM evaluation_jobs WHERE id=?`, job.ID).Scan(&deadline); err != nil || deadline != 0 {
						t.Fatalf("deadline immediately after release: %d, %v", deadline, err)
					}
				}
				if scenario.restart {
					reopened, err := store.New(path)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = reopened.Close() })
					if _, err := reopened.RecoverInterruptedSessions(); err != nil {
						t.Fatal(err)
					}
					env.h.store = reopened
				}
				stale := job
				job = claim(env.h.store)
				if err := env.h.store.FinishGrading(stale, model.QuestionScore{LLMScore: 1}); err != nil {
					t.Fatal(err)
				}
				if grade, err := env.h.store.GetGrade(env.sessID); err != nil || grade != nil {
					t.Fatalf("superseded worker published a grade: %+v, %v", grade, err)
				}
			}
			env.h.processEvaluation(t.Context(), job)
			s := env.h.store
			session, err := s.GetSession(env.sessID)
			if err != nil || session.Status != scenario.want {
				t.Fatalf("status after recovery: got %+v, want %s, error %v", session, scenario.want, err)
			}
			progress, err := s.GradingProgress(env.sessID)
			if p := progress[env.threadID]; err != nil || p.Attempts != 2 || calls.Load() != 2 ||
				(scenario.want == model.StatusGradingFailed && p.LastError != "attempts_exhausted") {
				t.Fatalf("dispatches after recovery: %+v, HTTP requests %d, %v", p, calls.Load(), err)
			}
			if scenario.want == model.StatusGradingFailed {
				if score, err := s.GetScore(env.threadID); err != nil || score != nil {
					t.Fatalf("published failed score: %+v, %v", score, err)
				}
				if grade, err := s.GetGrade(env.sessID); err != nil || grade != nil {
					t.Fatalf("published failed grade: %+v, %v", grade, err)
				}
				return
			}
			if grade, err := s.GetGrade(env.sessID); err != nil || grade == nil || grade.LLMGrade != 70 {
				t.Fatalf("grade on the original session: %+v, %v", grade, err)
			}
		})
	}
}

// Drop an in-flight worker's result between dispatch and the store commit.
// A replacement must enforce the HTTP budget even if the first call succeeded.
func TestDispatchBudgetAcrossWorkerRestart(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(fmt.Sprintf("first_worker_sent=%t", sent), func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if !sent && n < 3 {
					w.WriteHeader(503)
					return
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"score\":7,\"max_points\":10}"}}]}`)
			}))
			t.Cleanup(provider.Close)
			retries := 2
			if sent {
				retries = 0
			}
			client, err := llm.New(provider.URL, "test", "fake", "standard", llm.WithMaxRetries(retries))
			if err != nil {
				t.Fatal(err)
			}
			env := newAnswerEnv(t, 0, client)
			if _, err := env.store.AddMessage(model.Message{ThreadID: env.threadID, Role: model.RoleStudent, Content: "answer"}); err != nil {
				t.Fatal(err)
			}
			if rec := env.submit(); rec.Code != 303 {
				t.Fatal(rec.Code)
			}
			lost, err := env.store.ClaimEvaluation(false)
			if err != nil || lost == nil {
				t.Fatalf("first claim: %+v, %v", lost, err)
			}
			if sent {
				_, score, err := env.h.evaluateJob(t.Context(), *lost)
				if err != nil || score == nil || calls.Load() != 1 {
					t.Fatalf("first dispatch: %+v, %v, calls %d", score, err, calls.Load())
				}
				// The response never reached FinishGrading.
				if err := env.store.ReleaseEvaluation(*lost); err != nil {
					t.Fatal(err)
				}
			} else {
				ctx, stop := context.WithCancel(t.Context())
				stop()
				env.h.processEvaluation(ctx, *lost)
				if calls.Load() != 0 {
					t.Fatal("cancelled claim reached upstream")
				}
			}
			t.Cleanup(env.h.StartWorkers(t.Context(), 1))
			want := model.StatusGraded
			if sent {
				want = model.StatusGradingFailed
			}
			waitForState(t, func() bool { s, err := env.store.GetSession(env.sessID); return err == nil && s.Status == want })
			progress, err := env.store.GradingProgress(env.sessID)
			p := progress[env.threadID]
			if err != nil || p.Attempts != retries+1 || int(calls.Load()) != retries+1 {
				t.Fatalf("progress %+v, HTTP requests %d, %v", p, calls.Load(), err)
			}
			if sent && p.LastError != "attempts_exhausted" {
				t.Fatalf("exhausted budget: %+v", p)
			}
		})
	}
}
