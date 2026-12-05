// Package pathguard checks paths that must not refer to the same file.
package pathguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Resolve resolves symlinks, including parent directories, while allowing a missing final component.
func Resolve(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path")
	}
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".." {
			return "", fmt.Errorf("path contains ..: %s", path)
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, filepath.Base(abs))
	_, err = os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// Distinct rejects equal paths and existing hard links.
func Distinct(a, b string) error {
	x, err := Resolve(a)
	if err != nil {
		return err
	}
	y, err := Resolve(b)
	if err != nil {
		return err
	}
	if x == y {
		return fmt.Errorf("paths alias: %s and %s", a, b)
	}
	xi, err := os.Stat(x)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	yi, err := os.Stat(y)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if xi != nil && yi != nil && os.SameFile(xi, yi) {
		return fmt.Errorf("paths alias: %s and %s", a, b)
	}
	return nil
}

// DatabaseDistinct compares path against the database and SQLite sidecars.
func DatabaseDistinct(db, path string) error {
	resolved, err := Resolve(db)
	if err != nil {
		return err
	}
	for _, base := range []string{db, resolved} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := Distinct(base+suffix, path); err != nil {
				return err
			}
		}
	}
	return nil
}
