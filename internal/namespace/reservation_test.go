package namespace

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestReservationInvalidatesOpenAlreadyInFlight(t *testing.T) {
	// This is the namespace's existing default query timeout, used only as a
	// deadlock guard. Channels determine the interleaving, not elapsed time.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opening := make(chan struct{})
	resume := make(chan struct{})
	m := NewManager(Config{BeforeOpen: func(name, _ string) error {
		if name != "target" {
			return nil
		}
		close(opening)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	defer m.Close()
	defer cancel() // unblock BeforeOpen before Close, including on failure
	path := filepath.Join(t.TempDir(), "target.db")
	done := make(chan error, 1)
	go func() {
		done <- m.WithReadContext(ctx, "target", path, func(*sql.DB) error {
			return errors.New("stale open reached its callback")
		})
	}()
	select {
	case <-opening:
	case <-ctx.Done():
		t.Fatal("target open did not start")
	}
	release, err := m.Reserve("target")
	if err != nil {
		t.Fatal(err)
	}
	for name, request := range map[string]func() error{
		"read":    func() error { return m.WithReadContext(ctx, "target", path, func(*sql.DB) error { return nil }) },
		"write":   func() error { return m.WithWriteContext(ctx, "target", path, func(*sql.DB) error { return nil }) },
		"close":   func() error { return m.CloseHandle("target") },
		"reserve": func() error { _, err := m.Reserve("target"); return err },
	} {
		if err := request(); !errors.Is(err, ErrReserved) {
			t.Errorf("%s during reservation: %v", name, err)
		}
	}
	other := filepath.Join(filepath.Dir(path), "other.db")
	if err := m.WithReadContext(ctx, "other", other, func(*sql.DB) error { return nil }); err != nil {
		t.Fatalf("unrelated namespace blocked: %v", err)
	}
	// A failed creation has already released its reservation when the old
	// preflight resumes. It must still be rejected, never cached for reuse.
	release()
	close(resume)
	select {
	case err := <-done:
		if !errors.Is(err, ErrReserved) {
			t.Fatalf("in-flight open was not invalidated: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("in-flight open did not finish")
	}
	if got := m.OpenCount(); got != 1 {
		t.Fatalf("retained %d handles, want only the unrelated namespace", got)
	}
	release, err = m.Reserve("target")
	if err != nil {
		t.Fatalf("target was not released: %v", err)
	}
	release()
}

func TestDetachedCloseBlocksReopenAndRemoval(t *testing.T) {
	for _, kind := range []string{"idle", "excess", "explicit"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), DefaultLifecycleTimeout)
			defer cancel()
			closing, resume := make(chan struct{}), make(chan struct{})
			var once, releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(resume) }) }
			m := NewManager(Config{IdleTimeout: time.Hour, MaxRetained: 2, OnWriteClose: func(name, _ string, _ *sql.DB) {
				if name == "target" {
					once.Do(func() {
						close(closing)
						select {
						case <-resume:
						case <-ctx.Done():
						}
					})
				}
			}})
			defer m.Close()
			defer release()
			dir := t.TempDir()
			path := filepath.Join(dir, "target.db")
			for _, name := range []string{"target", "other"} {
				if err := m.WithWrite(name, filepath.Join(dir, name+".db"), func(*sql.DB) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			m.handles["target"].lastUsed = 1
			m.cfg.MaxRetained = 1
			done := make(chan error, 1)
			go func() {
				switch kind {
				case "idle":
					m.collectIdle()
				case "excess":
					m.collectExcess("other")
				case "explicit":
					done <- m.CloseHandle("target")
					return
				}
				done <- nil
			}()
			select {
			case <-closing:
			case <-ctx.Done():
				t.Fatal("target close did not start")
			}
			// These deliberately shorter caller deadlines prove both waits are
			// cancellable while the pool close remains blocked.
			readCtx, stopRead := context.WithTimeout(ctx, 10*time.Millisecond)
			err := m.WithReadContext(readCtx, "target", path, func(*sql.DB) error { return nil })
			stopRead()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("reopen overtook close: %v", err)
			}
			closeCtx, stopClose := context.WithTimeout(ctx, 10*time.Millisecond)
			unlock, err := m.CloseAndReserve(closeCtx, "target")
			stopClose()
			if unlock != nil {
				unlock()
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("removal overtook close: %v", err)
			}
			if err := m.WithReadContext(ctx, "other", filepath.Join(dir, "other.db"), func(*sql.DB) error { return nil }); err != nil {
				t.Fatalf("unrelated namespace blocked: %v", err)
			}
			release()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("target close did not finish")
			}
			if err := m.WithReadContext(ctx, "target", path, func(*sql.DB) error { return nil }); err != nil {
				t.Fatalf("reopen after close: %v", err)
			}
		})
	}
}

func TestCloseAndReserveHonorsCancellation(t *testing.T) {
	m := NewManager(Config{})
	defer m.Close()
	path := filepath.Join(t.TempDir(), "target.db")
	guard, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	started := make(chan struct{})
	resume := make(chan struct{})
	defer close(resume)
	readerDone := make(chan error, 1)
	go func() {
		readerDone <- m.WithReadContext(guard, "target", path, func(*sql.DB) error {
			close(started)
			select {
			case <-resume:
				return nil
			case <-guard.Done():
				return guard.Err()
			}
		})
	}()
	select {
	case <-started:
	case <-guard.Done():
		t.Fatal("reader did not start")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.CloseAndReserve(ctx, "target")
		done <- err
	}()
	// The reader stays pinned until the test returns. Wait for the close to
	// reserve its name, then cancel while it is actually draining that reader.
	for m.CheckAvailable("target") == nil {
		select {
		case <-guard.Done():
			t.Fatal("close did not reserve the name")
		default:
			runtime.Gosched()
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled close: %v", err)
		}
	case <-guard.Done():
		t.Fatal("close ignored cancellation")
	}
	if err := m.CheckAvailable("target"); err != nil {
		t.Fatalf("canceled close left the name reserved: %v", err)
	}
	if got := m.OpenCount(); got != 1 {
		t.Fatalf("canceled close removed the active handle: %d", got)
	}
}
