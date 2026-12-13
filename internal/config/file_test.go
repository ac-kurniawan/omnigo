package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileAtomicPreservesContentAndMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.yaml")
	if err := os.WriteFile(path, []byte("old"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("new"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "new" {
		t.Fatalf("content = %q, want new", b)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("mode = %o, want existing 640", got)
	}
}

func TestWriteFileAtomicCreatesWithMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.yaml")
	if err := WriteFileAtomic(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %o, want 600", got)
	}
}

// A failed temp write must leave the destination untouched.
func TestWriteFileAtomicWriteFailureKeepsOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.yaml")
	if err := os.WriteFile(path, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := createAtomicTemp
	createAtomicTemp = func(string, string) (*os.File, error) {
		return nil, errors.New("no temp")
	}
	t.Cleanup(func() { createAtomicTemp = orig })

	if err := WriteFileAtomic(path, []byte("discard"), 0o644); err == nil {
		t.Fatal("expected error")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "keep me" {
		t.Fatalf("destination changed: %q", b)
	}
}

func TestWriteFileAtomicRenameFailureKeepsOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.yaml")
	if err := os.WriteFile(path, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := renameAtomic
	renameAtomic = func(string, string) error { return errors.New("no rename") }
	t.Cleanup(func() { renameAtomic = orig })

	if err := WriteFileAtomic(path, []byte("discard"), 0o644); err == nil {
		t.Fatal("expected error")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "keep me" {
		t.Fatalf("destination changed: %q", b)
	}
	// The temp file must be removed on failure.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temp file leaked: %v", entries)
	}
}

// A directory-sync failure happens after the rename, so the error is reported
// even though the new content is already in place.
func TestWriteFileAtomicDirSyncFailureReportsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.yaml")
	orig := syncAtomicDir
	syncAtomicDir = func(string) error { return errors.New("no sync") }
	t.Cleanup(func() { syncAtomicDir = orig })

	err := WriteFileAtomic(path, []byte("new"), 0o644)
	if err == nil {
		t.Fatal("expected directory sync error")
	}
	b, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(b) != "new" {
		t.Fatalf("content = %q, want new", b)
	}
}
