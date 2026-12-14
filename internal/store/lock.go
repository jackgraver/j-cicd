package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// LockProject takes the lock that allows one run of project at a time,
// across every j-cicd process using this store. The returned func releases
// it.
func (s *Store) LockProject(project string) (unlock func(), err error) {
	dir := filepath.Join(s.root, "locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, project+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening lock: %w", err)
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

var mergeLockPoll = time.Second

// LockMerge takes the lock that lets one merge of project run at a time,
// waiting until ctx ends while another process holds it. holder labels the
// taker and is written into the lock file; if the lock is busy, waiting is
// called once, with the current holder's label. The returned func releases
// it.
func (s *Store) LockMerge(ctx context.Context, project, holder string, waiting func(holder string)) (unlock func(), err error) {
	dir := filepath.Join(s.root, "locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, project+".merge.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening merge lock: %w", err)
	}
	for told := false; ; told = true {
		err := lockFile(f)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrLocked) {
			f.Close()
			return nil, err
		}
		if !told && waiting != nil {
			// Empty if the holder is between truncating and writing it.
			b, _ := os.ReadFile(path)
			waiting(strings.TrimSpace(string(b)))
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(mergeLockPoll):
		}
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(holder+"\n"), 0)
	}
	return func() { f.Close() }, nil
}
