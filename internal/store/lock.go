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
// waiting until ctx ends while another process holds it or is ahead in the
// queue for it. holder labels the taker and is written into the lock file;
// if there is a wait, waiting is called once, with the current holder's
// label, or "" if that isn't known. The returned func releases it.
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
	defer func() {
		if err != nil {
			f.Close()
		}
	}()

	queue := mergeQueue{
		dir:   filepath.Join(dir, project+".merge.queue"),
		guard: filepath.Join(dir, project+".merge.queue.lock"),
	}
	// Even with the lock free: it may just have been released, with a
	// waiter yet to notice.
	ticket, err := queue.join(ctx)
	if err != nil {
		return nil, err
	}
	defer queue.leave(ticket)

	for told := false; ; told = true {
		ahead, err := queue.ahead(ctx, ticket)
		if err != nil {
			return nil, err
		}
		if ahead == 0 {
			err := lockFile(f)
			if err == nil {
				break
			}
			if !errors.Is(err, ErrLocked) {
				return nil, err
			}
		}
		if !told && waiting != nil {
			b, _ := os.ReadFile(path)
			waiting(strings.TrimSpace(string(b)))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(mergeLockPoll):
		}
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(holder+"\n"), 0)
	}
	return func() {
		// A waiter held back only by the queue would report a finished
		// holder's label.
		_ = f.Truncate(0)
		f.Close()
	}, nil
}
