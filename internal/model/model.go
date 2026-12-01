package model

import (
	"context"
	"time"
)

// UserRole represents a user's access level (distinct from Role which is chat message roles).
type UserRole string

const (
	// UserRoleStudent is a student user role.
	UserRoleStudent UserRole = "student"
	// UserRoleTeacher is a teacher user role.
	UserRoleTeacher UserRole = "teacher"
	// UserRoleAdmin is an admin user role.
	UserRoleAdmin UserRole = "admin"
)

// User represents a system user.
type User struct {
	ID           int64
	Username     string
	ExternalID   string
	DisplayName  string
	GroupName    string
	PasswordHash string
	Role         UserRole
	Active       bool
	CreatedAt    time.Time
}

// AuthSession represents an authentication session.
type AuthSession struct {
	ID        string
	UserID    int64
	CreatedAt time.Time
	ExpiresAt time.Time
}

type userCtxKey struct{}

// ContextWithUser stores a user in the request context.
func ContextWithUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, userCtxKey{}, u)
}

// UserFromContext retrieves the authenticated user from context, or nil.
func UserFromContext(ctx context.Context) *User {
	u, _ := ctx.Value(userCtxKey{}).(*User)
	return u
}

type basePathCtxKey struct{}

// ContextWithBasePath stores the base path prefix in context.
func ContextWithBasePath(ctx context.Context, basePath string) context.Context {
	return context.WithValue(ctx, basePathCtxKey{}, basePath)
}

// BasePathFromContext retrieves the base path from context (empty string if not set).
func BasePathFromContext(ctx context.Context) string {
	bp, _ := ctx.Value(basePathCtxKey{}).(string)
	return bp
}

type csrfCtxKey struct{}

// ContextWithCSRFToken stores the CSRF token in context.
func ContextWithCSRFToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, csrfCtxKey{}, token)
}

// CSRFTokenFromContext retrieves the CSRF token from context.
func CSRFTokenFromContext(ctx context.Context) string {
	t, _ := ctx.Value(csrfCtxKey{}).(string)
	return t
}

// Role represents a chat message role.
type Role string

const (
	RoleStudent Role = "student"
	RoleTeacher Role = "teacher"
	RoleSystem  Role = "system"
	RoleLLM     Role = "assistant"
)

// SessionStatus represents the status of an exam session.
type SessionStatus string

// MaxResetReasonRunes bounds the optional attempt reset audit reason.
const MaxResetReasonRunes = 1000

const (
	StatusInProgress    SessionStatus = "in_progress"
	StatusSubmitted     SessionStatus = "submitted"
	StatusGrading       SessionStatus = "grading"
	StatusGradingFailed SessionStatus = "grading_failed"
	StatusGraded        SessionStatus = "graded"
	StatusReviewed      SessionStatus = "reviewed"
	StatusAnnulled      SessionStatus = "annulled"
)

// ThreadStatus represents the status of a question thread.
type ThreadStatus string

const (
	ThreadOpen           ThreadStatus = "open"
	ThreadAnswered       ThreadStatus = "answered"
	ThreadCompleted      ThreadStatus = "completed"
	ThreadEvaluating     ThreadStatus = "evaluating"
	ThreadFeedbackFailed ThreadStatus = "feedback_failed"
)

// Difficulty represents question difficulty level.
type Difficulty string

const (
	DifficultyEasy   Difficulty = "easy"
	DifficultyMedium Difficulty = "medium"
	DifficultyHard   Difficulty = "hard"
)

// Difficulties lists the difficulty levels from easiest to hardest.
var Difficulties = []Difficulty{DifficultyEasy, DifficultyMedium, DifficultyHard}

// Distribution is the exact number of questions of each difficulty in an
// exam (FR3-01). A nil Distribution means none is configured.
type Distribution map[Difficulty]int

// Total returns the number of questions in an exam.
func (d Distribution) Total() int {
	n := 0
	for _, c := range d {
		n += c
	}
	return n
}

// Question represents an exam question.
type Question struct {
	ID          int64      `json:"id"`
	CourseID    int64      `json:"course_id"`
	Text        string     `json:"text"`
	TextNorm    string     `json:"text_norm,omitempty"`
	Difficulty  Difficulty `json:"difficulty"`
	Topic       string     `json:"topic"`
	Rubric      string     `json:"rubric"`
	ModelAnswer string     `json:"model_answer"`
	MaxPoints   int        `json:"max_points"`
	OwnerID     int64      `json:"owner_id,omitempty"` // 0 = no owner
	Published   bool       `json:"published"`
}

// DuplicateQuestionGroup represents existing questions in the database that share
// the same course, topic and normalized text.
type DuplicateQuestionGroup struct {
	Topic     string     `json:"topic"`
	TextNorm  string     `json:"text_norm"`
	Questions []Question `json:"questions"`
}

// ExamBlueprint defines the structure of an exam.
type ExamBlueprint struct {
	ID           int64  `json:"id"`
	CourseID     int64  `json:"course_id"`
	Name         string `json:"name"`
	TimeLimit    int    `json:"time_limit"`
	MaxFollowups int    `json:"max_followups"`
}

func (s SessionStatus) GradingPending() bool {
	return s == StatusSubmitted || s == StatusGrading
}

// GradingIncomplete covers all submitted attempts that still need a final grade,
// including those waiting for a teacher to retry.
func (s SessionStatus) GradingIncomplete() bool {
	return s.GradingPending() || s == StatusGradingFailed
}

// ExamSession represents a student's exam session.
type ExamSession struct {
	ID          int64         `json:"id"`
	BlueprintID int64         `json:"blueprint_id"`
	StudentID   int64         `json:"student_id"`
	Topic       string        `json:"topic"`
	TopicKnown  bool          `json:"-"` // distinguishes an empty topic from an unknown legacy topic
	Status      SessionStatus `json:"status"`
	StartedAt   time.Time     `json:"started_at"`
	SubmittedAt *time.Time    `json:"submitted_at,omitempty"`
	ResetAt     *time.Time    `json:"reset_at,omitempty"`
	ResetBy     *int64        `json:"reset_by,omitempty"`
	ResetReason string        `json:"reset_reason,omitempty"`
}

// GradingProgress is the staff view of one thread's final evaluation.
// LastError contains a diagnostic code, never provider text or a student's answer.
type GradingProgress struct {
	State     string
	Attempts  int
	LastError string
}

// QuestionThread represents a thread for a single question in an exam session.
type QuestionThread struct {
	ID         int64        `json:"id"`
	SessionID  int64        `json:"session_id"`
	QuestionID int64        `json:"question_id"`
	Status     ThreadStatus `json:"status"`
	// FollowupCount is the number of follow-up questions asked in this thread.
	FollowupCount int `json:"followup_count"`
}

// Message represents a chat message in a question thread.
type Message struct {
	ID       int64 `json:"id"`
	ThreadID int64 `json:"thread_id"`
	Role     Role  `json:"role"`
	// Content is the message text. For LLM messages it is the feedback only.
	Content string `json:"content"`
	// Followup is the follow-up question attached to an LLM message, if any.
	Followup   string    `json:"followup,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	TokenCount int       `json:"token_count"`
	// Score is the LLM's score for the answer this message evaluates. It is
	// display-only (see ScoreVisibility); the final score comes from grading.
	Score *float64 `json:"score,omitempty"`
}

// FollowupMarker joins feedback and follow-up in the combined display form,
// which is also how follow-ups were stored before they got their own column.
const FollowupMarker = "\n\n**Follow-up question:** "

// Text returns the message as shown to users and exported: the content
// followed by the follow-up question, if there is one.
func (m Message) Text() string {
	if m.Followup == "" {
		return m.Content
	}
	return m.Content + FollowupMarker + m.Followup
}

// QuestionScore holds the score for a question thread.
type QuestionScore struct {
	ID             int64    `json:"id"`
	ThreadID       int64    `json:"thread_id"`
	LLMScore       float64  `json:"llm_score"`
	LLMFeedback    string   `json:"llm_feedback"`
	TeacherScore   *float64 `json:"teacher_score,omitempty"`
	TeacherComment string   `json:"teacher_comment,omitempty"`
}

// Grade holds the final grade for an exam session.
type Grade struct {
	ID         int64      `json:"id"`
	SessionID  int64      `json:"session_id"`
	LLMGrade   float64    `json:"llm_grade"`
	FinalGrade *float64   `json:"final_grade,omitempty"`
	ReviewedBy *int64     `json:"reviewed_by,omitempty"`
	ReviewedAt *time.Time `json:"reviewed_at,omitempty"`
}

// ExamConfig holds runtime exam parameters set via CLI flags.
type ExamConfig struct {
	NumQuestions      int    // 0 means all available
	Difficulty        string // empty means all difficulties
	Topic             string // empty means all topics
	MaxFollowups      int
	Shuffle           bool         // randomize order; the set is always selected randomly
	Selection         Distribution // exact questions per difficulty when configured
	BasePath          string       // URL prefix for sub-path deployments (e.g. "/ru")
	SecureCookies     bool         // Set Secure flag on cookies (disable for local dev)
	AllowRegistration bool         // Enable public student self-registration (default false)
	PromptVariant     string       // Grading prompt variant (strict, standard, lenient)

	ScoreVisibility ScoreVisibility // When students see AI scores (live, final, none)

	BackupDir  string // where admin-page backups go; empty disables them
	BackupName string // backup file name prefix, e.g. "examiner-ru"
	BackupKeep int    // newest backups to keep; 0 keeps all

	// Location is the time zone for exam dates in the teacher review
	// (day boundaries for date filters, displayed times). Nil means UTC.
	Location *time.Location
}

// QuestionImport is used for loading questions from JSON.
type QuestionImport struct {
	Text        string     `json:"text"`
	Difficulty  Difficulty `json:"difficulty"`
	Topic       string     `json:"topic"`
	Rubric      string     `json:"rubric"`
	ModelAnswer string     `json:"model_answer"`
	MaxPoints   int        `json:"max_points"`
}

// NoAnswerFeedback is the stored marker for final grading of an empty conversation.
const NoAnswerFeedback = "No answer provided."

// ThreadView combines thread data with question and messages for display.
type ThreadView struct {
	Thread   QuestionThread
	Question Question
	Messages []Message
	Score    *QuestionScore
}

// SessionView combines session data with threads for display.
type SessionView struct {
	Session     ExamSession
	Blueprint   ExamBlueprint
	Threads     []ThreadView
	Grade       *Grade
	ResetByName string
}

// ExamPageView extends SessionView with time limit display fields.
type ExamPageView struct {
	SessionView
	TimeRemaining time.Duration
	TimeExceeded  bool
	// LiveScore says whether each LLM reply shows its score.
	LiveScore LiveScorePolicy
}
