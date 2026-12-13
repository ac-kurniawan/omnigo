package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Test seams for the atomic write path. Production values are the real
// filesystem calls.
var (
	createAtomicTemp = os.CreateTemp
	renameAtomic     = os.Rename
	syncAtomicDir    = syncDir
)

// syncDir fsyncs a directory so a completed rename survives a crash.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// WriteFileAtomic replaces path with data atomically: a same-directory temp
// file is written, synced, and renamed over the destination. A write or rename
// failure leaves the existing file byte-for-byte intact. The destination keeps
// its existing permission bits; perm applies only when it is created.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	mode := perm
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %w", path, err)
	}

	dir := filepath.Dir(path)
	f, err := createAtomicTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	name := f.Name()
	committed := false
	defer func() {
		f.Close()
		if !committed {
			os.Remove(name)
		}
	}()

	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := renameAtomic(name, path); err != nil {
		return fmt.Errorf("rename temp file over %s: %w", path, err)
	}
	committed = true
	if err := syncAtomicDir(dir); err != nil {
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return nil
}

var errEmptyConfig = errors.New("parse config: empty configuration")
