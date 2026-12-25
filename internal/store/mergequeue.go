package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	queueGuardPoll = 5 * time.Millisecond
	// queueLeaveTimeout bounds how long a waiter whose context has already
	// ended waits for the guard to remove its ticket.
	queueLeaveTimeout = time.Second
)

// mergeQueue orders the waiters for a project's merge lock. Each holds a
// flock on a numbered ticket file in dir, so a killed waiter's ticket is
// recognisable by being unlocked. guard is held for every look at or change
// to dir: otherwise a ticket could be taken for dead between its creation
// and its locking.
type mergeQueue struct {
	dir   string
	guard string
}

type mergeTicket struct {
	seq  uint64
	file *os.File
}

// join adds a ticket behind all the others.
func (q mergeQueue) join(ctx context.Context) (mergeTicket, error) {
	unlock, err := q.lock(ctx)
	if err != nil {
		return mergeTicket{}, err
	}
	defer unlock()
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		return mergeTicket{}, err
	}
	seqs, err := q.tickets()
	if err != nil {
		return mergeTicket{}, err
	}
	var last uint64
	for _, seq := range seqs {
		last = max(last, seq)
	}
	for seq := last + 1; ; seq++ {
		f, err := os.OpenFile(q.path(seq), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
		if errors.Is(err, os.ErrExist) {
			// Only without flock, where the guard excludes nobody.
			continue
		}
		if err != nil {
			return mergeTicket{}, fmt.Errorf("creating merge queue ticket: %w", err)
		}
		if err := lockFile(f); err != nil {
			f.Close()
			_ = os.Remove(q.path(seq))
			return mergeTicket{}, fmt.Errorf("locking merge queue ticket: %w", err)
		}
		return mergeTicket{seq: seq, file: f}, nil
	}
}

// ahead counts the live waiters in front of t, removing the tickets of dead
// ones. Once it is 0 it stays 0, as new tickets always go behind t.
func (q mergeQueue) ahead(ctx context.Context, t mergeTicket) (int, error) {
	unlock, err := q.lock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	seqs, err := q.tickets()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, seq := range seqs {
		if seq >= t.seq {
			continue
		}
		f, err := os.OpenFile(q.path(seq), os.O_RDWR, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("checking merge queue ticket: %w", err)
		}
		err = lockFile(f)
		f.Close()
		switch {
		case err == nil:
			_ = os.Remove(q.path(seq))
		case errors.Is(err, ErrLocked):
			n++
		default:
			return 0, fmt.Errorf("checking merge queue ticket: %w", err)
		}
	}
	return n, nil
}

// leave gives up t. If the guard can't be had, the ticket is only unlocked,
// and the next waiter behind it removes it as dead.
func (q mergeQueue) leave(t mergeTicket) {
	defer t.file.Close()
	ctx, cancel := context.WithTimeout(context.Background(), queueLeaveTimeout)
	defer cancel()
	unlock, err := q.lock(ctx)
	if err != nil {
		return
	}
	defer unlock()
	t.file.Close() // Windows can't remove an open file.
	_ = os.Remove(q.path(t.seq))
}

// lock takes the guard. It is only ever held for a few file operations, so
// a busy one is retried quickly, until ctx ends.
func (q mergeQueue) lock(ctx context.Context) (unlock func(), err error) {
	f, err := os.OpenFile(q.guard, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening merge queue lock: %w", err)
	}
	for {
		err := lockFile(f)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, ErrLocked) {
			f.Close()
			return nil, fmt.Errorf("locking merge queue: %w", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(queueGuardPoll):
		}
	}
}

func (q mergeQueue) tickets() ([]uint64, error) {
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return nil, fmt.Errorf("reading merge queue: %w", err)
	}
	var seqs []uint64
	for _, e := range entries {
		if seq, err := strconv.ParseUint(e.Name(), 10, 64); err == nil {
			seqs = append(seqs, seq)
		}
	}
	return seqs, nil
}

func (q mergeQueue) path(seq uint64) string {
	return filepath.Join(q.dir, fmt.Sprintf("%08d", seq))
}
