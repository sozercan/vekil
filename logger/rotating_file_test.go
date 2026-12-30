package logger

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRotatingFileKeepsOneBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "menubar.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := OpenRotatingFile(path, 16)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"first line\n", "second line\n", "third line\n"} {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	current, err := os.ReadFile(path)
	if err != nil || string(current) != "third line\n" {
		t.Fatalf("current log = %q, %v", current, err)
	}
	backup, err := os.ReadFile(path + ".1")
	if err != nil || string(backup) != "second line\n" {
		t.Fatalf("backup log = %q, %v", backup, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("log file mode = %v, %v", info.Mode().Perm(), err)
	}
	reopened, err := OpenRotatingFile(path, 16)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Write([]byte("4th\n")); err != nil {
		t.Fatal(err)
	}
	if current, _ = os.ReadFile(path); string(current) != "third line\n4th\n" {
		t.Fatalf("reopened log = %q", current)
	}
	if n, err := reopened.Write([]byte("an entry much longer than the cap\n")); err != nil || n != 34 {
		t.Fatalf("oversized write = %d, %v", n, err)
	}
	if current, _ = os.ReadFile(path); string(current) != "an entry much l\n" {
		t.Fatalf("oversized entry = %q", current)
	}
}

func TestRotatingFileKeepsLoggingAfterFailedRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vekil.log")
	w, err := OpenRotatingFile(path, 16)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path+".1", "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"first line\n", "second line\n", "third line\n"} {
		if n, err := w.Write([]byte(line)); err != nil || n != len(line) {
			t.Fatalf("Write(%q) = %d, %v", line, n, err)
		}
	}
	if current, _ := os.ReadFile(path); string(current) != "first line\nsecond line\nthird line\n" {
		t.Fatalf("log after failed rotation = %q", current)
	}
	if err := os.RemoveAll(path + ".1"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("4th\n")); err != nil {
		t.Fatal(err)
	}
	if current, _ := os.ReadFile(path); string(current) != "4th\n" {
		t.Fatalf("log after recovered rotation = %q", current)
	}
}
