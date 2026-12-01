package handler

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"

	graderhandler "github.com/pavelanni/examiner/internal/grader/handler"
	graderstore "github.com/pavelanni/examiner/internal/grader/store"
	"github.com/pavelanni/examiner/internal/i18n"
	"github.com/pavelanni/examiner/internal/model"
	"github.com/pavelanni/examiner/internal/store"
)

// Set EXAMINER_BROWSER_TEST=1 to run against Chromium via Python Playwright.
// CHROMIUM_PATH can point to an existing Chromium installation.
func TestBrowserReviewScores(t *testing.T) {
	if os.Getenv("EXAMINER_BROWSER_TEST") == "" {
		t.Skip("set EXAMINER_BROWSER_TEST=1 to run the Playwright browser regression")
	}
	env := newAnswerEnv(t, 0, &fakeLLM{})
	q, err := env.store.GetThreadQuestion(env.threadID)
	if err != nil {
		t.Fatal(err)
	}
	q.MaxPoints = 17
	if err := env.store.InQuestionTx(t.Context(), func(tx *store.QuestionTx) error { return tx.Update(q) }); err != nil {
		t.Fatal(err)
	}
	if err := env.store.QueueSubmission(env.sessID); err != nil {
		t.Fatal(err)
	}
	job, err := env.store.ClaimEvaluation(false)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v, %v", job, err)
	}
	if err := env.store.FinishGrading(*job, model.QuestionScore{LLMScore: 7.3}); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Use(i18n.Middleware("en"), env.h.BasePathMiddleware)
	env.h.Routes(r)
	examiner := httptest.NewServer(r)
	defer examiner.Close()

	db, err := graderstore.New(filepath.Join(t.TempDir(), "grader.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	results, err := env.store.ExportAllSessions()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ImportExam(model.ExamExport{ExamID: "offline", NumQuestions: 1, Results: results}); err != nil {
		t.Fatal(err)
	}
	students, err := db.ListStudentsForExam("offline")
	if err != nil || len(students) != 1 {
		t.Fatalf("imported sessions: %+v, %v", students, err)
	}
	gradeID := students[0].SessionID
	seedHash, err := bcrypt.GenerateFromPassword([]byte("test-reviewer"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	reviewer := model.User{Username: "reviewer", Role: model.UserRoleTeacher, Active: true, PasswordHash: string(seedHash)}
	if _, err := env.store.CreateUser(reviewer); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateUser(reviewer); err != nil {
		t.Fatal(err)
	}
	grader := httptest.NewServer(graderhandler.New(db, false).Routes())
	defer grader.Close()
	script := exec.CommandContext(t.Context(), "python3", "testdata/review_scores.py",
		fmt.Sprintf("%s/review/%d", examiner.URL, env.sessID),
		fmt.Sprintf("%s/exam/offline/student/%d", grader.URL, gradeID))
	if output, err := script.CombinedOutput(); err != nil {
		t.Fatalf("browser regression: %v\n%s", err, output)
	}
	final, err := env.store.GetGrade(env.sessID)
	if err != nil || final == nil || final.FinalGrade == nil || *final.FinalGrade != 42.9 {
		t.Fatalf("Examiner grade: %+v, %v", final, err)
	}
	data, err := db.GetReviewData(gradeID)
	if err != nil || data == nil || data.Grade == nil || data.Grade.FinalGrade == nil || *data.Grade.FinalGrade != 42.9 {
		t.Fatalf("Grader grade: %+v, %v", data, err)
	}
}
