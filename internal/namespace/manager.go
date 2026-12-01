package namespace

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

// Config configures namespace manager lifecycle behavior.
type Config struct {
	IdleTimeout  time.Duration
	MaxRetained  int
	ReadConns    int
	BeforeOpen   func(name, path string) error
	OnReadOpen   func(name, path string, db *sql.DB) error
	OnWriteOpen  func(name, path string, db *sql.DB) error
	OnReadClose  func(name, path string, db *sql.DB)
	OnWriteClose func(name, path string, db *sql.DB)
	OnWriteWait  func(name string, wait time.Duration)
	// OpenSQL opens the isolated connection pool for bound SQL on a namespace
	// file. The handle keeps it, so SQLite parses the schema once per
	// connection rather than once per request, and closes it with the handle.
	OpenSQL func(path string, readOnly bool) (*sql.DB, error)
}

type openCall struct {
	done        chan struct{}
	err         error
	invalidated bool
}

// ErrReserved means a namespace name is in use or held for a lifecycle operation.
var ErrReserved = errors.New("namespace name is reserved")

// ErrExists means the name already has a cached namespace handle.
var ErrExists = errors.New("namespace handle already exists")

// DefaultLifecycleTimeout is the default namespace query timeout. It also
// bounds lifecycle waits for callers without a shorter request deadline.
const DefaultLifecycleTimeout = 10 * time.Second

type handle struct {
	name       string
	path       string
	readDB     *sql.DB
	writeDB    *sql.DB
	sqlDB      [2]*sql.DB // isolated bound-SQL pools: [0] read-write, [1] read-only
	poolsMu    sync.Mutex
	lifecycle  sync.RWMutex
	writeSlot  chan struct{}
	readSlots  chan struct{}
	released   chan struct{}
	lastUsed   int64
	referenced atomic.Bool
	element    *list.Element
}

// Manager manages namespace DB handles and per-namespace locks.
type Manager struct {
	mu        sync.RWMutex
	handles   map[string]*handle
	opening   map[string]*openCall
	closing   map[string]chan struct{}
	reserved  map[string]bool
	order     *list.List
	cfg       Config
	closed    chan struct{}
	closeOnce sync.Once
	shutdown  atomic.Bool
	retained  atomic.Int64
}

// NewManager creates a namespace manager.
func NewManager(cfg Config) *Manager {
	if cfg.MaxRetained <= 0 {
		cfg.MaxRetained = 128
	}
	if cfg.ReadConns <= 0 {
		cfg.ReadConns = 1
	}
	m := &Manager{
		handles:  make(map[string]*handle),
		opening:  make(map[string]*openCall),
		closing:  make(map[string]chan struct{}),
		reserved: make(map[string]bool),
		order:    list.New(),
		cfg:      cfg,
		closed:   make(chan struct{}),
	}
	go m.reaper()
	return m
}

func (m *Manager) reaper() {
	if m.cfg.IdleTimeout <= 0 {
		return
	}
	ticker := time.NewTicker(minDuration(m.cfg.IdleTimeout/2, 30*time.Second))
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.collectIdle()
		case <-m.closed:
			return
		}
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if a < b {
		return a
	}
	return b
}

func (m *Manager) collectIdle() {
	if m.cfg.IdleTimeout <= 0 {
		return
	}
	cutoff := time.Now().Add(-m.cfg.IdleTimeout)

	// Claim a bounded number of idle handles under m.mu. Lifecycle locks stay
	// held through close so requests already pinned to a handle can finish.
	type victim struct {
		name string
		h    *handle
	}
	var victims []victim

	m.mu.Lock()
	scans := min(m.order.Len(), 256)
	for range scans {
		element := m.order.Front()
		if element == nil {
			break
		}
		h := element.Value.(*handle)
		if m.reserved[h.name] {
			m.order.MoveToBack(element)
			continue
		}
		if !h.lastUsedAt().Before(cutoff) {
			m.order.MoveToBack(element)
			continue
		}
		if !h.lifecycle.TryLock() {
			m.order.MoveToBack(element)
			continue
		}
		if !h.lastUsedAt().Before(cutoff) {
			h.lifecycle.Unlock()
			m.order.MoveToBack(element)
			continue
		}
		delete(m.handles, h.name)
		m.closing[h.name] = make(chan struct{})
		m.retained.Add(-1)
		m.order.Remove(element)
		h.element = nil
		victims = append(victims, victim{h.name, h})
	}
	m.mu.Unlock()

	// Close phase: outside m.mu so getOrOpen calls for unrelated namespaces
	// stay responsive even if Close() takes time draining connections.
	for _, v := range victims {
		m.closeHandle(v.name, v.h)
		v.h.lifecycle.Unlock()
		m.finishClosing(v.name)
	}
}

// Close closes all open namespace handles. Safe to call multiple times;
// subsequent calls are no-ops. After Close, getOrOpen rejects new work.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.shutdown.Store(true)
		close(m.closed)

		m.mu.RLock()
		opening := make([]*openCall, 0, len(m.opening))
		for _, call := range m.opening {
			opening = append(opening, call)
		}
		m.mu.RUnlock()
		for _, call := range opening {
			<-call.done
		}

		m.mu.Lock()
		handles := make(map[string]*handle, len(m.handles))
		for name, h := range m.handles {
			handles[name] = h
			m.closing[name] = make(chan struct{})
			delete(m.handles, name)
			h.element = nil
		}
		m.order.Init()
		m.retained.Store(0)
		m.mu.Unlock()

		for name, h := range handles {
			h.lifecycle.Lock()
			m.closeHandle(name, h)
			h.lifecycle.Unlock()
			m.finishClosing(name)
		}
		m.mu.RLock()
		closing := make([]chan struct{}, 0, len(m.closing))
		for _, done := range m.closing {
			closing = append(closing, done)
		}
		m.mu.RUnlock()
		for _, done := range closing {
			<-done
		}
	})
	return nil
}

// getOrOpenPinned returns a handle with its lifecycle read lock held. Pinning
// while the manager lock still protects the map closes the race where a newly
// opened handle could be evicted before its request started using it.
func (m *Manager) getOrOpenPinned(ctx context.Context, name, path string) (*handle, error) {
	for {
		if m.shutdown.Load() {
			return nil, fmt.Errorf("namespace manager is shut down")
		}
		m.mu.RLock()
		if m.reserved[name] {
			m.mu.RUnlock()
			return nil, ErrReserved
		}
		if done := m.closing[name]; done != nil {
			m.mu.RUnlock()
			if err := waitLifecycle(ctx, done); err != nil {
				return nil, err
			}
			continue
		}
		if h, ok := m.handles[name]; ok {
			h.lifecycle.RLock()
			h.touch()
			m.mu.RUnlock()
			return h, nil
		}
		m.mu.RUnlock()

		m.mu.Lock()
		if m.shutdown.Load() {
			m.mu.Unlock()
			return nil, fmt.Errorf("namespace manager is shut down")
		}
		if m.reserved[name] {
			m.mu.Unlock()
			return nil, ErrReserved
		}
		if done := m.closing[name]; done != nil {
			m.mu.Unlock()
			if err := waitLifecycle(ctx, done); err != nil {
				return nil, err
			}
			continue
		}
		if h, ok := m.handles[name]; ok {
			h.lifecycle.RLock()
			h.touch()
			m.mu.Unlock()
			return h, nil
		}
		if call, ok := m.opening[name]; ok {
			m.mu.Unlock()
			if err := waitLifecycle(ctx, call.done); err != nil {
				return nil, err
			}
			if call.err != nil {
				if errors.Is(call.err, ErrReserved) {
					// A creation invalidated the old preflight. Recheck the
					// reservation and file instead of reusing its result.
					continue
				}
				return nil, call.err
			}
			continue
		}
		call := &openCall{done: make(chan struct{})}
		m.opening[name] = call
		m.mu.Unlock()

		h, err := m.openHandle(name, path)

		m.mu.Lock()
		if call.invalidated {
			err = ErrReserved
		}
		if err == nil && m.shutdown.Load() {
			err = fmt.Errorf("namespace manager is shut down")
		}
		if err == nil {
			h.lifecycle.RLock()
			m.handles[name] = h
			m.retained.Add(1)
			h.element = m.order.PushBack(h)
		}
		call.err = err
		delete(m.opening, name)
		close(call.done)
		m.mu.Unlock()

		if err != nil {
			if h != nil {
				_ = m.closeHandle(name, h)
			}
			return nil, err
		}
		m.collectExcess(name)
		return h, nil
	}
}

// Reserve claims an unused name without waiting. Requests and CloseHandle
// reject that name until release. An open already checking the file is
// invalidated so it cannot publish a stale handle after a failed creation.
// Existing handles belong to active namespaces and cannot be reserved.
func (m *Manager) Reserve(name string) (release func(), err error) {
	release, _, err = m.reserve(name, false)
	return release, err
}

func (m *Manager) reserve(name string, allowHandle bool) (release func(), h *handle, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shutdown.Load() {
		return nil, nil, fmt.Errorf("namespace manager is shut down")
	}
	h = m.handles[name]
	if m.reserved[name] || (m.closing[name] != nil && !allowHandle) {
		return nil, nil, ErrReserved
	}
	if h != nil && !allowHandle {
		return nil, nil, ErrExists
	}
	m.reserved[name] = true
	if call := m.opening[name]; call != nil {
		call.invalidated = true
	}
	return sync.OnceFunc(func() {
		m.mu.Lock()
		delete(m.reserved, name)
		m.mu.Unlock()
	}), h, nil
}

// CloseAndReserve drains and closes a handle while keeping its name reserved
// until release. Unlike CloseHandle, it prevents reopening between the close
// and a subsequent file removal. The wait for active requests is bounded by ctx.
func (m *Manager) CloseAndReserve(ctx context.Context, name string) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultLifecycleTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, h, err := m.reserve(name, true)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	closing := m.closing[name]
	m.mu.RUnlock()
	if closing != nil {
		if err := waitLifecycle(ctx, closing); err != nil {
			release()
			return nil, err
		}
	}
	if h == nil {
		return release, nil
	}
	for !h.lifecycle.TryLock() {
		select {
		case <-h.released:
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		}
	}
	defer h.lifecycle.Unlock()
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	m.mu.Lock()
	if m.handles[name] != h {
		m.mu.Unlock()
		release()
		return nil, fmt.Errorf("namespace manager is shut down")
	}
	delete(m.handles, name)
	m.closing[name] = make(chan struct{})
	m.retained.Add(-1)
	m.order.Remove(h.element)
	h.element = nil
	m.mu.Unlock()
	err = m.closeHandle(name, h)
	m.finishClosing(name)
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func waitLifecycle(ctx context.Context, done <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultLifecycleTimeout)
	defer cancel()
	select {
	case <-done:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) finishClosing(name string) {
	m.mu.Lock()
	done := m.closing[name]
	delete(m.closing, name)
	close(done)
	m.mu.Unlock()
}

// CheckAvailable rejects a reserved name without opening a database pool.
// SSE admission uses this because subscriptions do not access the database.
func (m *Manager) CheckAvailable(name string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.reserved[name] {
		return ErrReserved
	}
	return nil
}

func (m *Manager) openHandle(name, path string) (*handle, error) {
	if m.cfg.BeforeOpen != nil {
		if err := m.cfg.BeforeOpen(name, path); err != nil {
			return nil, fmt.Errorf("prepare namespace open: %w", err)
		}
	}

	h := &handle{name: name, path: path, writeSlot: make(chan struct{}, 1), readSlots: make(chan struct{}, m.cfg.ReadConns), released: make(chan struct{}, 1)}
	h.touch()
	return h, nil
}

func (m *Manager) readPool(h *handle) (*sql.DB, error) {
	h.poolsMu.Lock()
	defer h.poolsMu.Unlock()
	if h.readDB != nil {
		return h.readDB, nil
	}

	// Defensive mode keeps shadow tables, writable_schema and schema_version
	// out of reach of any statement, including trigger bodies.
	dsn := h.path + "?_defensive=true&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open(sqlite.NamespaceDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open namespace read pool: %w", err)
	}
	db.SetMaxOpenConns(m.cfg.ReadConns)
	db.SetMaxIdleConns(1)
	if m.cfg.OnReadOpen != nil {
		if err := m.cfg.OnReadOpen(h.name, h.path, db); err != nil {
			if m.cfg.OnReadClose != nil {
				m.cfg.OnReadClose(h.name, h.path, db)
			}
			_ = db.Close()
			return nil, fmt.Errorf("configure namespace read pool: %w", err)
		}
	}
	h.readDB = db
	return db, nil
}

func (m *Manager) writePool(h *handle) (*sql.DB, error) {
	h.poolsMu.Lock()
	defer h.poolsMu.Unlock()
	if h.writeDB != nil {
		return h.writeDB, nil
	}

	dsn := h.path + "?_defensive=true&_pragma=busy_timeout(5000)"
	db, err := sql.Open(sqlite.NamespaceDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open namespace write pool: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if m.cfg.OnWriteOpen != nil {
		if err := m.cfg.OnWriteOpen(h.name, h.path, db); err != nil {
			if m.cfg.OnWriteClose != nil {
				m.cfg.OnWriteClose(h.name, h.path, db)
			}
			_ = db.Close()
			return nil, fmt.Errorf("configure namespace write pool: %w", err)
		}
	}
	h.writeDB = db
	return db, nil
}

func (m *Manager) sqlPool(h *handle, readOnly bool) (*sql.DB, error) {
	if m.cfg.OpenSQL == nil {
		return nil, errors.New("namespace SQL pools are not configured")
	}
	i := 0
	if readOnly {
		i = 1
	}
	h.poolsMu.Lock()
	defer h.poolsMu.Unlock()
	if h.sqlDB[i] == nil {
		db, err := m.cfg.OpenSQL(h.path, readOnly)
		if err != nil {
			return nil, fmt.Errorf("open namespace SQL pool: %w", err)
		}
		h.sqlDB[i] = db
	}
	return h.sqlDB[i], nil
}

// WithSQLReadContext is WithReadContext that also passes the namespace's
// read-only SQL pool.
func (m *Manager) WithSQLReadContext(ctx context.Context, name, path string, fn func(crud, sqlDB *sql.DB) error) error {
	return m.withRead(ctx, name, path, func(h *handle, readDB *sql.DB) error {
		sqlDB, err := m.sqlPool(h, true)
		if err != nil {
			return err
		}
		return fn(readDB, sqlDB)
	})
}

// WithSQLWriteContext is WithWriteContext that also passes the namespace's
// read-write SQL pool; the writer slot makes its use exclusive.
func (m *Manager) WithSQLWriteContext(ctx context.Context, name, path string, fn func(crud, sqlDB *sql.DB) error) error {
	return m.withWrite(ctx, name, path, func(h *handle, writeDB *sql.DB) error {
		sqlDB, err := m.sqlPool(h, false)
		if err != nil {
			return err
		}
		return fn(writeDB, sqlDB)
	})
}

// WithRead executes fn under the pinned namespace read lock.
func (m *Manager) WithRead(name, path string, fn func(*sql.DB) error) error {
	return m.WithReadContext(context.Background(), name, path, fn)
}

// WithReadContext bounds both pooled and isolated SQL readers by ReadConns.
// Waiting for a slot is cancellable and keeps the namespace handle pinned.
func (m *Manager) WithReadContext(ctx context.Context, name, path string, fn func(*sql.DB) error) error {
	return m.withRead(ctx, name, path, func(_ *handle, db *sql.DB) error { return fn(db) })
}

func (m *Manager) withRead(ctx context.Context, name, path string, fn func(*handle, *sql.DB) error) error {
	h, err := m.getOrOpenPinned(ctx, name, path)
	if err != nil {
		return err
	}
	defer func() {
		h.unpin()
		m.trimExcess()
	}()
	select {
	case h.readSlots <- struct{}{}:
		defer func() { <-h.readSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	readDB, err := m.readPool(h)
	if err != nil {
		return err
	}
	return fn(h, readDB)
}

// WithWrite executes fn under the pinned namespace write lock.
func (m *Manager) WithWrite(name, path string, fn func(*sql.DB) error) error {
	return m.WithWriteContext(context.Background(), name, path, fn)
}

// WithWriteContext bounds the wait for a namespace writer by ctx.
func (m *Manager) WithWriteContext(ctx context.Context, name, path string, fn func(*sql.DB) error) error {
	return m.withWrite(ctx, name, path, func(_ *handle, db *sql.DB) error { return fn(db) })
}

func (m *Manager) withWrite(ctx context.Context, name, path string, fn func(*handle, *sql.DB) error) error {
	h, err := m.getOrOpenPinned(ctx, name, path)
	if err != nil {
		return err
	}
	defer func() {
		h.unpin()
		m.trimExcess()
	}()

	waitStarted := time.Now()
	select {
	case h.writeSlot <- struct{}{}:
		defer func() { <-h.writeSlot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.cfg.OnWriteWait != nil {
		m.cfg.OnWriteWait(name, time.Since(waitStarted))
	}
	h.touch()
	writeDB, err := m.writePool(h)
	if err != nil {
		return err
	}
	return fn(h, writeDB)
}

// CloseHandle closes and removes a namespace handle from the manager.
func (m *Manager) CloseHandle(name string) error {
	m.mu.Lock()
	if m.reserved[name] {
		m.mu.Unlock()
		return ErrReserved
	}
	if done := m.closing[name]; done != nil {
		m.mu.Unlock()
		return waitLifecycle(context.Background(), done)
	}
	h, ok := m.handles[name]
	if ok {
		delete(m.handles, name)
		m.closing[name] = make(chan struct{})
		m.retained.Add(-1)
		if h.element != nil {
			m.order.Remove(h.element)
			h.element = nil
		}
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	err := m.closeHandle(name, h)
	m.finishClosing(name)
	return err
}

func (h *handle) touch() {
	atomic.StoreInt64(&h.lastUsed, time.Now().UnixNano())
	h.referenced.Store(true)
}

func (h *handle) unpin() {
	h.lifecycle.RUnlock()
	select {
	case h.released <- struct{}{}:
	default:
	}
}

func (h *handle) lastUsedAt() time.Time {
	n := atomic.LoadInt64(&h.lastUsed)
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func (h *handle) closePools() error {
	var errs []error
	// A mode=ro connection cannot checkpoint on close. Close it before the
	// read-write pools so the last connection can drain and remove the WAL.
	for _, db := range []*sql.DB{h.sqlDB[1], h.readDB, h.sqlDB[0], h.writeDB} {
		if db != nil {
			errs = append(errs, db.Close())
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) closeHandle(name string, h *handle) error {
	h.poolsMu.Lock()
	defer h.poolsMu.Unlock()
	if h.readDB != nil && m.cfg.OnReadClose != nil {
		m.cfg.OnReadClose(name, h.path, h.readDB)
	}
	if h.writeDB != nil && m.cfg.OnWriteClose != nil {
		m.cfg.OnWriteClose(name, h.path, h.writeDB)
	}
	return h.closePools()
}

func (m *Manager) collectExcess(exclude string) {
	for {
		m.mu.Lock()
		if len(m.handles) <= m.cfg.MaxRetained {
			m.mu.Unlock()
			return
		}

		var victim *handle
		for pass := range 2 {
			scans := min(m.order.Len(), 64)
			for range scans {
				element := m.order.Front()
				if element == nil {
					break
				}
				h := element.Value.(*handle)
				m.order.MoveToBack(element)
				if h.name == exclude || m.reserved[h.name] {
					continue
				}
				referenced := h.referenced.Swap(false)
				if pass == 0 && referenced {
					continue
				}
				if !h.lifecycle.TryLock() {
					continue
				}
				victim = h
				break
			}
			if victim != nil {
				break
			}
		}
		if victim == nil {
			m.mu.Unlock()
			return
		}
		delete(m.handles, victim.name)
		m.closing[victim.name] = make(chan struct{})
		m.retained.Add(-1)
		if victim.element != nil {
			m.order.Remove(victim.element)
			victim.element = nil
		}
		m.mu.Unlock()

		m.closeHandle(victim.name, victim)
		victim.lifecycle.Unlock()
		m.finishClosing(victim.name)
	}
}

func (m *Manager) trimExcess() {
	if m.retained.Load() > int64(m.cfg.MaxRetained) {
		m.collectExcess("")
	}
}

// OpenCount returns the number of retained namespace handles.
func (m *Manager) OpenCount() int {
	return int(m.retained.Load())
}
