package store_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/pavelanni/examiner/internal/grader/store"

	"github.com/pavelanni/examiner/internal/model"
	"github.com/pavelanni/examiner/internal/sqlitedb/sqlitetest"
)

func TestGetReviewData(t *testing.T) {
	s := newTestStore(t)
	defer func() { _ = s.Close() }()
	if err := s.ImportExam(sampleExport()); err != nil {
		t.Fatalf("ImportExam: %v", err)
	}

	students, err := s.ListStudentsForExam("test-exam-1")
	if err != nil {
		t.Fatalf("ListStudentsForExam: %v", err)
	}
	if len(students) == 0 {
		t.Fatal("no students found")
	}
	sessionID := students[0].SessionID

	data, err := s.GetReviewData(sessionID)
	if err != nil {
		t.Fatalf("GetReviewData: %v", err)
	}
	if data == nil {
		t.Fatal("expected review data, got nil")
		return
	}
	if data.StudentName != "Alice" {
		t.Errorf("StudentName = %q, want Alice", data.StudentName)
	}
	if data.ExamID != "test-exam-1" {
		t.Errorf("ExamID = %q, want test-exam-1", data.ExamID)
	}
	if len(data.Questions) != 1 {
		t.Fatalf("len(Questions) = %d, want 1", len(data.Questions))
	}
	q := data.Questions[0]
	if q.Text != "What is 2+2?" {
		t.Errorf("question text = %q", q.Text)
	}
	if len(q.Messages) != 2 {
		t.Fatalf("len(Messages) = %d, want 2", len(q.Messages))
	}
	if q.LLMScore != 10 {
		t.Errorf("LLMScore = %f, want 10", q.LLMScore)
	}
}

func TestUpdateTeacherScore(t *testing.T) {
	s := newTestStore(t)
	defer func() { _ = s.Close() }()
	if err := s.ImportExam(sampleExport()); err != nil {
		t.Fatalf("ImportExam: %v", err)
	}

	students, err := s.ListStudentsForExam("test-exam-1")
	if err != nil {
		t.Fatalf("ListStudentsForExam: %v", err)
	}
	sessionID := students[0].SessionID

	data, err := s.GetReviewData(sessionID)
	if err != nil {
		t.Fatalf("GetReviewData: %v", err)
	}
	questionID := data.Questions[0].ID

	err = s.UpdateTeacherScore("test-exam-1", sessionID, questionID, 8.5, "Good but missing detail")
	if err != nil {
		t.Fatalf("UpdateTeacherScore: %v", err)
	}

	// Verify the score was updated
	data, err = s.GetReviewData(sessionID)
	if err != nil {
		t.Fatalf("GetReviewData after update: %v", err)
	}
	if data.Questions[0].TeacherScore == nil {
		t.Fatal("expected teacher score, got nil")
	}
	if *data.Questions[0].TeacherScore != 8.5 {
		t.Errorf("TeacherScore = %f, want 8.5", *data.Questions[0].TeacherScore)
	}
	if data.Questions[0].TeacherComment != "Good but missing detail" {
		t.Errorf("TeacherComment = %q", data.Questions[0].TeacherComment)
	}
}

func TestFinalizeGrade(t *testing.T) {
	s := newTestStore(t)
	defer func() { _ = s.Close() }()
	if _, err := s.CreateUser(model.User{
		Username:     "teacher",
		PasswordHash: "hash",
		Role:         model.UserRoleTeacher,
		Active:       true,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := s.ImportExam(sampleExport()); err != nil {
		t.Fatalf("ImportExam: %v", err)
	}

	students, err := s.ListStudentsForExam("test-exam-1")
	if err != nil {
		t.Fatalf("ListStudentsForExam: %v", err)
	}
	sessionID := students[0].SessionID

	err = s.FinalizeGrade("test-exam-1", sessionID, 85.0, "Good work overall", 1)
	if err != nil {
		t.Fatalf("FinalizeGrade: %v", err)
	}

	data, err := s.GetReviewData(sessionID)
	if err != nil {
		t.Fatalf("GetReviewData: %v", err)
	}
	if data.Status != "reviewed" {
		t.Errorf("Status = %q, want reviewed", data.Status)
	}
	if data.Grade == nil {
		t.Fatal("expected grade info")
	}
	if data.Grade.FinalGrade == nil || *data.Grade.FinalGrade != 85.0 {
		t.Errorf("FinalGrade = %v, want 85.0", data.Grade.FinalGrade)
	}
	if data.Grade.TeacherComment != "Good work overall" {
		t.Errorf("TeacherComment = %q", data.Grade.TeacherComment)
	}
}

func concurrentReviewFixture(t *testing.T) (first, other *store.Store, path, examID string, sessionID, questionID int64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "grader.db")
	open := func() *store.Store {
		t.Helper()
		s, err := store.New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	first, other = open(), open()
	export := sampleExport()
	if err := first.ImportExam(export); err != nil {
		t.Fatal(err)
	}
	students, err := first.ListStudentsForExam(export.ExamID)
	if err != nil || len(students) != 1 {
		t.Fatalf("imported students: %+v, %v", students, err)
	}
	review, err := other.GetReviewData(students[0].SessionID)
	if err != nil || review == nil || len(review.Questions) != 1 {
		t.Fatalf("review fixture: %+v, %v", review, err)
	}
	return first, other, path, export.ExamID, review.SessionID, review.Questions[0].ID
}

func TestConcurrentReviewWrites(t *testing.T) {
	t.Run("ordered", func(t *testing.T) { testConcurrentReviewWrites(t, sqlitetest.OrderedWrites) })
	t.Run("overlapping", func(t *testing.T) { testConcurrentReviewWrites(t, sqlitetest.OverlappingWrites) })
}

func testConcurrentReviewWrites(t *testing.T, run sqlitetest.WriteSchedule) {
	t.Helper()
	s, other, path, examID, id, q := concurrentReviewFixture(t)
	if err := s.UpdateTeacherScore(examID, id, q, 7.3, "saved"); err != nil {
		t.Fatal(err)
	}
	teacher, err := s.CreateUser(model.User{Username: "reviewer", Role: model.UserRoleTeacher})
	if err != nil {
		t.Fatal(err)
	}
	secondTeacher, err := other.CreateUser(model.User{Username: "another reviewer", Role: model.UserRoleTeacher})
	if err != nil {
		t.Fatal(err)
	}
	first, second := run(t, path,
		func(db *sql.DB) error {
			return store.WithDBForTest(db).FinalizeGrade(examID, id, 42.9, "first", teacher)
		},
		func(db *sql.DB) error {
			return store.WithDBForTest(db).FinalizeGrade(examID, id, 70, "second", secondTeacher)
		},
	)
	if first != nil || !errors.Is(second, store.ErrReviewClosed) {
		t.Fatalf("concurrent confirmation: %v, %v", first, second)
	}
	confirmed, err := s.GetReviewData(id)
	if err != nil || confirmed == nil || confirmed.Grade == nil || confirmed.Grade.FinalGrade == nil || *confirmed.Grade.FinalGrade != 42.9 ||
		confirmed.Grade.TeacherComment != "first" || confirmed.Grade.ReviewedBy == nil || *confirmed.Grade.ReviewedBy != teacher {
		t.Fatalf("winning review: %+v, %v", confirmed, err)
	}
	if err := other.UpdateTeacherScore(examID, id, q, 4.5, "stale"); !errors.Is(err, store.ErrReviewClosed) {
		t.Fatalf("late edit: %v", err)
	}
	if err := other.FinalizeGrade(examID, id, 22, "stale", teacher); !errors.Is(err, store.ErrReviewClosed) {
		t.Fatalf("late confirmation: %v", err)
	}
	after, err := other.GetReviewData(id)
	if err != nil || !reflect.DeepEqual(after, confirmed) {
		t.Fatalf("stale tab changed the confirmed review: %+v, %v", after, err)
	}
}

func TestScoreRacingConfirmation(t *testing.T) {
	t.Run("ordered", func(t *testing.T) { testScoreRacingConfirmation(t, sqlitetest.OrderedWrites) })
	t.Run("overlapping", func(t *testing.T) { testScoreRacingConfirmation(t, sqlitetest.OverlappingWrites) })
}

func testScoreRacingConfirmation(t *testing.T, run sqlitetest.WriteSchedule) {
	t.Helper()
	for _, order := range []string{"edit first", "confirm first"} {
		t.Run(order, func(t *testing.T) {
			s, other, path, examID, id, q := concurrentReviewFixture(t)
			reviewer, err := s.CreateUser(model.User{Username: "teacher", Role: model.UserRoleTeacher})
			if err != nil {
				t.Fatal(err)
			}
			edit := func(db *sql.DB) error {
				return store.WithDBForTest(db).UpdateTeacherScore(examID, id, q, 7.3, "edited")
			}
			confirm := func(db *sql.DB) error {
				return store.WithDBForTest(db).FinalizeGrade(examID, id, 42.9, "confirmed", reviewer)
			}
			if order == "edit first" {
				editErr, confirmErr := run(t, path, edit, confirm)
				if editErr != nil || confirmErr != nil {
					t.Fatalf("edit: %v, confirmation: %v", editErr, confirmErr)
				}
			} else {
				confirmErr, editErr := run(t, path, confirm, edit)
				if confirmErr != nil || !errors.Is(editErr, store.ErrReviewClosed) {
					t.Fatalf("confirmation: %v, edit: %v", confirmErr, editErr)
				}
			}
			after, err := other.GetReviewData(id)
			if err != nil || after == nil || after.Status != "reviewed" || after.Grade == nil || after.Grade.FinalGrade == nil || *after.Grade.FinalGrade != 42.9 {
				t.Fatalf("confirmed review: %+v, %v", after, err)
			}
			score := after.Questions[0]
			if order == "edit first" {
				if score.TeacherScore == nil || *score.TeacherScore != 7.3 || score.TeacherComment != "edited" {
					t.Fatalf("winning edit was lost: %+v", score)
				}
			} else if score.TeacherScore != nil || score.TeacherComment != "" {
				t.Fatalf("rejected edit was saved: %+v", score)
			}
		})
	}
}
