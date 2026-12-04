package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pavelanni/examiner/internal/userutil"
)

func TestPrepFiles(t *testing.T) {
	// Set the umask in a child process so other tests keep their own permissions.
	if runtime.GOOS != "windows" && os.Getenv("PREP_UMASK_CHILD") == "" {
		cmd := exec.Command("sh", "-c", `umask 022; exec "$0" -test.run='^TestPrepFiles$'`, os.Args[0])
		cmd.Env = append(os.Environ(), "PREP_UMASK_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("prep under umask 022: %s, %v", out, err)
		}
		return
	}
	dir := t.TempDir()
	t.Chdir(dir)
	// An empty --output-dir means the current directory even if the system
	// temporary directory is unavailable or resides on another filesystem.
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, filepath.Join(dir, "unavailable-temp"))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	write("exam.yaml", "exam_id: retry\nsubject: Test\ndate: 2026-12-01\nquestions: q.json\nroster: roster.csv\n")
	write("q.json", `[{"text":"Question","topic":"Topic","rubric":"Criteria","model_answer":"Answer","max_points":10,"difficulty":"easy"}]`)
	prep := func() error {
		cmd := rootCmd()
		cmd.SetArgs([]string{"prep", "--manifest", filepath.Join(dir, "exam.yaml"), "--output-dir="})
		return cmd.Execute()
	}
	const db, creds = "retry.db", "retry-creds.csv"
	if err := prep(); err == nil || !strings.Contains(err.Error(), "roster") {
		t.Fatalf("missing roster: %v", err)
	}
	for _, name := range []string{db, creds} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("after failure %s: %v", name, err)
		}
	}
	write("roster.csv", "student_id,display_name\nID1,Test Student\n")
	for _, name := range []string{db, creds} {
		write(name, "existing")
		if err := prep(); err == nil || !strings.Contains(err.Error(), name) || string(read(name)) != "existing" {
			t.Fatalf("would overwrite %s: %v", name, err)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := prep(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, creds))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("credential permissions: %o", info.Mode().Perm())
	}
	beforeDB, beforeCreds := read(db), read(creds)
	if !bytes.Contains(beforeCreds, []byte("Test Student")) {
		t.Fatalf("prepared credentials missing roster entry")
	}
	if err := prep(); err == nil || !bytes.Equal(beforeDB, read(db)) || !bytes.Equal(beforeCreds, read(creds)) {
		t.Fatalf("existing pair after repeated preparation: %v", err)
	}
}

func TestPrepRejectsPublicCredentialsBeforeWriting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix mode bits")
	}
	file, err := os.CreateTemp(t.TempDir(), "credentials-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if err := file.Chmod(0o644); err != nil {
		t.Fatal(err)
	}
	err = writePrepCredentials(file, []userutil.Credential{{Username: "test", Password: "fixture"}})
	if err == nil || !strings.Contains(err.Error(), "0644") {
		t.Fatalf("public file: %v", err)
	}
	info, err := file.Stat()
	if err != nil || info.Size() != 0 {
		t.Fatalf("credential bytes written before permission check: %v, %v", info, err)
	}
}
