package store

import "database/sql"

// WithDBForTest uses the same transaction entry point with an instrumented connection.
func WithDBForTest(db *sql.DB) *Store { return &Store{db: db} }
