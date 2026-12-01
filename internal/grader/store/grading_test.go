package store_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/pavelanni/examiner/internal/grader/store"

	"github.com/pavelanni/examiner/internal/model"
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

func TestConfirmedReviewRejectsAStaleEditor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grader.db")
	s, err := store.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	other, err := store.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	export := sampleExport()
	if err := s.ImportExam(export); err != nil {
		t.Fatal(err)
	}
	students, err := s.ListStudentsForExam(export.ExamID)
	if err != nil || len(students) != 1 {
		t.Fatalf("imported students: %+v, %v", students, err)
	}
	id := students[0].SessionID
	review, err := other.GetReviewData(id)
	if err != nil {
		t.Fatal(err)
	}
	q := review.Questions[0].ID
	if err := s.UpdateTeacherScore(export.ExamID, id, q, 7.3, "saved"); err != nil {
		t.Fatal(err)
	}
	teacher, err := s.CreateUser(model.User{Username: "reviewer", Role: model.UserRoleTeacher})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinalizeGrade(export.ExamID, id, 42.9, "confirmed", teacher); err != nil {
		t.Fatal(err)
	}
	confirmed, err := s.GetReviewData(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.UpdateTeacherScore(export.ExamID, id, q, 4.5, "stale"); !errors.Is(err, store.ErrReviewClosed) {
		t.Fatalf("late edit: %v", err)
	}
	if err := other.FinalizeGrade(export.ExamID, id, 22, "stale", teacher); !errors.Is(err, store.ErrReviewClosed) {
		t.Fatalf("late confirmation: %v", err)
	}
	after, err := other.GetReviewData(id)
	if err != nil || !reflect.DeepEqual(after, confirmed) {
		t.Fatalf("stale tab changed the confirmed review: %+v, %v", after, err)
	}
}
