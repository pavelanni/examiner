package store

import "github.com/pavelanni/examiner/internal/model"

// A question stays editable while grading is in progress. Freeze its grading
// criteria in the same transaction that publishes the grade or annuls the attempt.
func (s *Store) migrateQuestionSnapshots() error {
	const migration = "thread_question_snapshots"
	applied, err := s.hasMigration(migration)
	if err != nil || applied {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	const capture = `INSERT INTO thread_question_snapshots
		(thread_id, text, text_norm, difficulty, topic, rubric, model_answer, max_points)
		SELECT t.id, q.text, q.text_norm, q.difficulty, q.topic, q.rubric, q.model_answer, q.max_points
		FROM question_threads t JOIN questions q ON q.id = t.question_id `
	const keepExisting = ` ON CONFLICT(thread_id) DO NOTHING`
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS thread_question_snapshots (
		thread_id INTEGER PRIMARY KEY REFERENCES question_threads(id) ON DELETE CASCADE,
		text TEXT NOT NULL, text_norm TEXT NOT NULL, difficulty TEXT NOT NULL,
		topic TEXT NOT NULL, rubric TEXT NOT NULL, model_answer TEXT NOT NULL, max_points INTEGER NOT NULL
	);
	CREATE TRIGGER IF NOT EXISTS snapshot_completed_questions AFTER UPDATE OF status ON exam_sessions
	WHEN NEW.status IN ('graded', 'reviewed', 'annulled') AND OLD.status <> NEW.status
	BEGIN ` + capture + `WHERE t.session_id = NEW.id` + keepExisting + `; END;`)
	if err != nil {
		return err
	}
	// Only the current bank version is available when upgrading older databases.
	if _, err := tx.Exec(capture + `JOIN exam_sessions s ON s.id = t.session_id
		WHERE s.status IN ('graded', 'reviewed', 'annulled')` + keepExisting); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO schema_migrations(name, applied_at) VALUES (?, CURRENT_TIMESTAMP)`, migration); err != nil {
		return err
	}
	return tx.Commit()
}

// GetThreadQuestion reads the frozen grading criteria for a completed attempt
// and the current question for an active attempt. Bank ownership stays live.
func (s *Store) GetThreadQuestion(threadID int64) (model.Question, error) {
	return scanQuestion(s.db.QueryRow(`SELECT q.id, q.course_id, COALESCE(v.text, q.text),
		COALESCE(v.text_norm, q.text_norm), COALESCE(v.difficulty, q.difficulty), COALESCE(v.topic, q.topic),
		COALESCE(v.rubric, q.rubric), COALESCE(v.model_answer, q.model_answer), COALESCE(v.max_points, q.max_points),
		q.owner_id, q.published FROM question_threads t JOIN questions q ON q.id = t.question_id
		LEFT JOIN thread_question_snapshots v ON v.thread_id = t.id WHERE t.id = ?`, threadID))
}
