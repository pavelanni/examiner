package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestPrepWindowsMovePath(t *testing.T) {
	t.Chdir(t.TempDir())
	component := strings.Repeat("📘", 70)
	long := filepath.Join(component, component, "exam.db")
	abs, err := filepath.Abs(long)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := prepMovePath(abs)
	if err != nil {
		t.Fatal(err)
	}
	base := `C:\` + strings.Repeat("a", 128) + `\`
	lastShort := base + strings.Repeat("b", windows.MAX_PATH-1-len(base))
	for _, tc := range []struct{ name, input, want string }{
		{"short Unicode", `C:\` + strings.Repeat("界", 100), `C:\` + strings.Repeat("界", 100)},
		{"last short path", lastShort, lastShort},
		{"first long path", lastShort + "b", `\\?\` + lastShort + "b"},
		{"relative long", `unused\..\` + long, windows.UTF16PtrToString(resolved)},
		{"drive", `C:\` + long, `\\?\C:\` + long},
		{"share", `\\server\share\` + long, `\\?\UNC\server\share\` + long},
		{"extended", `\\?\C:\` + long, `\\?\C:\` + long},
		{"extended share", `\\?\UNC\server\share\` + long, `\\?\UNC\server\share\` + long},
		{"device", `\\.\C:\` + long, `\\.\C:\` + long},
		{"NT namespace", `\??\C:\` + long, `\??\C:\` + long},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := prepMovePath(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			if path := windows.UTF16PtrToString(got); path != tc.want {
				t.Fatalf("MoveFile path = %q, want %q", path, tc.want)
			}
		})
	}
}

func TestPrepWindowsPublishesLongPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	component := strings.Repeat("stage", 20)
	stage := filepath.Join(component, component, component)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(stage, "credentials.csv")
	target := "exam-creds.csv"
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(source, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("read %s = %q, %v; want %q", path, got, err, want)
		}
	}

	write("first")
	if err := publishPrepFile(source, target); err != nil {
		t.Fatal(err)
	}
	check(target, "first")
	write("second")
	if err := publishPrepFile(source, target); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publish over existing file: %v", err)
	}
	check(target, "first")
	check(source, "second")

	longTarget := filepath.Join(stage, "published.csv")
	if err := publishPrepFile(source, longTarget); err != nil {
		t.Fatal(err)
	}
	check(longTarget, "second")
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source after move: %v", err)
	}
}
