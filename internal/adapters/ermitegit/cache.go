// SPDX-License-Identifier: AGPL-3.0-or-later

package ermitegit

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	git "bnema.dev/ermite-git"

	"bnema.dev/ermite/internal/domain"
)

// DefaultMaxRepos is the number of repositories kept open when Config.MaxRepos
// is zero.
const DefaultMaxRepos = 64

// DefaultRefreshEvery is how long a repository goes without a Refresh when
// Config.RefreshEvery is zero. See Config.RefreshEvery for what depends on it.
// A write that goes through ermite refreshes the repository at once (see
// Adapter.Refresh), so this is only the safety net for the other writers.
const DefaultRefreshEvery = 5 * time.Second

// DefaultIdleTTL is how long a repository may go unused before it is closed,
// when Config.IdleTTL is zero.
const DefaultIdleTTL = 10 * time.Minute

// DefaultDeltaCacheSize is the budget of the cache of delta bases of each open
// repository when Config.DeltaCacheSize is zero (the library's own is 32 MiB).
const DefaultDeltaCacheSize = 8 << 20

// DefaultMaxObjectSize is the largest object a repository holds in memory when
// Config.MaxObjectSize is zero (the library's own is 128 MiB). A bigger one
// is read by the wrapped reader.
const DefaultMaxObjectSize = 16 << 20

// unsupportedRetry is how long a repository that ermite-git cannot read is
// served by git before Open is tried again (a repack, or the removal of a
// replace ref, can make it readable).
const unsupportedRetry = time.Minute

// entry is the state of one repository in the cache: an open *git.Repo, or
// the reason it is not readable by ermite-git.
//
// The fields below the line belong to the cache and are guarded by its mutex.
type entry struct {
	id   domain.RepoID
	dir  string
	ino  uint64 // of the directory: another directory at the same path differs
	dev  uint64
	once sync.Once
	// opened is the result of git.Open, published by the Once; nil before.
	opened atomic.Pointer[opened]

	refreshed atomic.Int64 // unix nanoseconds of the last Refresh

	elem     *list.Element
	users    int
	lastUsed time.Time // of the last get or release: the LRU is ordered by it
	dropped  bool      // out of the cache: close when the last user is done
}

// opened is what git.Open answered for an entry.
type opened struct {
	repo *git.Repo // nil when unsupported
	err  error     // Open failed with something else than ErrUnsupported
	at   time.Time
}

// handle is a use of an entry; release it when the read is over. repo is nil
// when git must serve the read.
type handle struct {
	c    *cache
	e    *entry
	repo *git.Repo
	peek bool // from peek: its release is not a use
}

func (h *handle) release() { h.c.release(h.e, !h.peek) }

// cache is a bounded LRU of open repositories keyed by repository ID: two IDs
// never share an entry, even when they resolve to the same path. A repository
// leaves it by eviction, by idling longer than the TTL, by Forget (the
// repository was deleted) or because its directory is no longer the same one
// (checked on each use through its path and inode); it is closed once the
// reads that use it are done, by the goroutine that made it leave or that was
// the last to use it.
type cache struct {
	max          int
	refreshEvery time.Duration
	idleTTL      time.Duration // <= 0: never
	openOpts     []git.Option
	onUnsupport  func(ctx context.Context, id domain.RepoID, dir string, cause error)

	mu      sync.Mutex
	entries map[domain.RepoID]*entry
	lru     *list.List // front = most recently used
	doomed  []*entry   // dropped without users: closed by unlock
	closed  bool

	stop    chan struct{} // closed by close; ends the sweeper
	swept   sync.WaitGroup
	stopped sync.Once
}

// cacheConfig is what newCache needs.
type cacheConfig struct {
	max          int
	refreshEvery time.Duration
	idleTTL      time.Duration
	openOpts     []git.Option
	onUnsupport  func(context.Context, domain.RepoID, string, error)
}

func newCache(cfg cacheConfig) *cache {
	if cfg.max <= 0 {
		cfg.max = DefaultMaxRepos
	}
	c := &cache{
		max: cfg.max, refreshEvery: cfg.refreshEvery, idleTTL: cfg.idleTTL, openOpts: cfg.openOpts,
		onUnsupport: cfg.onUnsupport, entries: make(map[domain.RepoID]*entry), lru: list.New(), stop: make(chan struct{}),
	}
	if c.idleTTL > 0 {
		c.swept.Add(1)
		go c.sweeper()
	}
	return c
}

// sweeper closes the repositories that idle past the TTL. It is the only
// goroutine of the cache, whatever the number of repositories, and close ends
// it.
func (c *cache) sweeper() {
	defer c.swept.Done()
	tick := time.NewTicker(max(c.idleTTL/4, time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-c.stop:
			return
		case now := <-tick.C:
			c.sweep(now)
		}
	}
}

// sweep drops the entries nobody used since now-idleTTL. The LRU is ordered by
// lastUsed, so the walk from the back stops at the first recent entry; one
// that is in use is not idle and stays.
func (c *cache) sweep(now time.Time) {
	c.mu.Lock()
	for el := c.lru.Back(); el != nil; {
		prev := el.Prev()
		e := el.Value.(*entry)
		if now.Sub(e.lastUsed) <= c.idleTTL {
			break
		}
		if e.users == 0 {
			c.dropLocked(e)
		}
		el = prev
	}
	c.unlock()
}

// unlock releases the mutex, then closes what was dropped without users while
// it was held: in the calling goroutine, so that when close returns the
// mappings are released, and not under the mutex, since Close takes the
// repository's own.
func (c *cache) unlock() {
	doomed := c.doomed
	c.doomed = nil
	c.mu.Unlock()
	for _, e := range doomed {
		e.closeRepo()
	}
}

// get returns the entry of the repository id, whose directory is dir, opened
// and refreshed, or a nil repo when ermite-git does not read the repository.
// A missing directory is domain.ErrNotFound.
func (c *cache) get(ctx context.Context, id domain.RepoID, dir string) (*handle, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("repository %s: %w", id, err)
	}
	if !fi.IsDir() {
		return nil, domain.ErrNotFound
	}
	dev, ino := identity(fi)

	c.mu.Lock()
	if c.closed {
		c.unlock()
		return nil, ErrClosed
	}
	e := c.entries[id]
	if e != nil && (e.dir != dir || e.ino != ino || e.dev != dev || e.stale()) {
		c.dropLocked(e)
		e = nil
	}
	if e == nil {
		e = &entry{id: id, dir: dir, ino: ino, dev: dev}
		e.elem = c.lru.PushFront(e)
		c.entries[id] = e
		c.evictLocked()
	} else {
		c.lru.MoveToFront(e.elem)
	}
	e.users++
	e.lastUsed = time.Now()
	c.unlock()

	h := &handle{c: c, e: e}
	e.once.Do(func() { c.open(ctx, e) })
	op := e.opened.Load()
	if op.err != nil {
		c.forgetEntry(e) // the next read tries again
		h.release()
		return nil, openErr(id, op.err)
	}
	if op.repo == nil {
		return h, nil // unsupported
	}
	if err := c.refresh(e, op.repo); err != nil {
		if errors.Is(err, git.ErrUnsupported) {
			h.fallBack(ctx, err)
			return h, nil
		}
		h.release()
		return nil, fmt.Errorf("refresh repository %s: %w", id, err)
	}
	h.repo = op.repo
	return h, nil
}

// refresh calls Refresh on the repository of e unless one ran less than
// refreshEvery ago (a negative interval refreshes on every read). Of the reads
// that find it due, one wins a compare-and-swap on the time of the last
// Refresh and runs it; the others go on with the snapshot they have. The
// library reads loose refs live, stat-checks packed-refs on each ref read and
// rescans the packs when an object is missing, so a read sees a push whether
// or not Refresh ran; Refresh is what drops replaced packs, picks up a new
// commit-graph and notices that the repository became unsupported.
func (c *cache) refresh(e *entry, repo *git.Repo) error {
	if c.refreshEvery < 0 {
		return repo.Refresh()
	}
	now := time.Now().UnixNano()
	last := e.refreshed.Load()
	if now-last < int64(c.refreshEvery) || !e.refreshed.CompareAndSwap(last, now) {
		return nil
	}
	if err := repo.Refresh(); err != nil {
		e.refreshed.CompareAndSwap(now, last) // the next read tries again
		return err
	}
	return nil
}

// stale reports whether a repository that ermite-git did not read is due for
// another try. The caller holds the cache mutex.
func (e *entry) stale() bool {
	op := e.opened.Load()
	return op != nil && op.repo == nil && op.err == nil && time.Since(op.at) > unsupportedRetry
}

// open runs git.Open once per entry; concurrent users wait in Once.Do.
func (c *cache) open(ctx context.Context, e *entry) {
	op := &opened{at: time.Now()}
	repo, err := git.Open(e.dir, c.openOpts...)
	switch {
	case err == nil:
		op.repo = repo
		e.refreshed.Store(op.at.UnixNano()) // just opened: nothing to refresh yet
	case errors.Is(err, git.ErrUnsupported):
		c.onUnsupport(ctx, e.id, e.dir, err)
	default:
		op.err = err
	}
	e.opened.Store(op)
}

// openErr maps the failure of git.Open: a directory that is not a repository
// is a missing repository, domain.ErrNotFound, whose text reaches the user and
// so names neither the ID nor the directory. Any other failure is internal
// and keeps both for the operator.
func openErr(id domain.RepoID, err error) error {
	if errors.Is(err, git.ErrNotFound) {
		return fmt.Errorf("open repository: %w", domain.ErrNotFound)
	}
	return fmt.Errorf("open repository %s: %w", id, err)
}

// markUnsupported turns a repository that stopped being readable (a replace
// ref was pushed, say) into an unsupported one: git serves it from now on.
func (c *cache) markUnsupported(ctx context.Context, e *entry, cause error) {
	c.onUnsupport(ctx, e.id, e.dir, cause)
	c.mu.Lock()
	defer c.unlock()
	if c.entries[e.id] == e {
		c.dropLocked(e)
		n := &entry{id: e.id, dir: e.dir, ino: e.ino, dev: e.dev, lastUsed: time.Now()}
		n.once.Do(func() { n.opened.Store(&opened{at: time.Now()}) }) // no repo, no error: unsupported
		n.elem = c.lru.PushFront(n)
		c.entries[e.id] = n
	}
}

// fallBack records that the repository stopped being readable by ermite-git
// (a replace ref was pushed, a feature appeared midway): git serves it from
// now on, and this read too.
func (h *handle) fallBack(ctx context.Context, cause error) {
	h.repo = nil
	h.c.markUnsupported(ctx, h.e, cause)
}

// peek returns a handle on the open repository id, or nil when the cache has
// none (it opens nothing and does not count as a use).
func (c *cache) peek(id domain.RepoID) *handle {
	c.mu.Lock()
	defer c.unlock()
	e := c.entries[id]
	if c.closed || e == nil {
		return nil
	}
	if op := e.opened.Load(); op == nil || op.repo == nil {
		return nil
	}
	e.users++
	return &handle{c: c, e: e, repo: e.opened.Load().repo, peek: true}
}

// refreshNow runs Refresh on the open repository id, if the cache has it,
// whatever the time of the last one.
func (c *cache) refreshNow(ctx context.Context, id domain.RepoID) error {
	h := c.peek(id)
	if h == nil {
		return nil
	}
	defer h.release()
	if err := h.repo.Refresh(); err != nil {
		if errors.Is(err, git.ErrUnsupported) {
			h.fallBack(ctx, err)
			return nil
		}
		return fmt.Errorf("refresh repository %s: %w", id, err)
	}
	h.e.refreshed.Store(time.Now().UnixNano())
	return nil
}

func (c *cache) release(e *entry, use bool) {
	c.mu.Lock()
	e.users--
	if e.dropped {
		if e.users == 0 {
			c.doomed = append(c.doomed, e)
		}
	} else if use {
		e.lastUsed = time.Now() // a long read is a use, up to its end
		c.lru.MoveToFront(e.elem)
	}
	c.unlock()
}

// closeRepo closes the repository of an entry that left the cache and has no
// user. An entry whose open has not finished has no repository yet: its last
// user closes it.
func (e *entry) closeRepo() {
	if op := e.opened.Load(); op != nil && op.repo != nil {
		_ = op.repo.Close()
	}
}

// dropLocked removes e from the cache. The caller holds the mutex and gives it
// up with unlock, which closes the repository if e has no user; else the last
// user closes it on release.
func (c *cache) dropLocked(e *entry) {
	if e.dropped {
		return
	}
	e.dropped = true
	c.lru.Remove(e.elem)
	delete(c.entries, e.id)
	if e.users == 0 {
		c.doomed = append(c.doomed, e)
	}
}

// evictLocked drops the least recently used entries beyond the bound.
func (c *cache) evictLocked() {
	for c.lru.Len() > c.max {
		c.dropLocked(c.lru.Back().Value.(*entry))
	}
}

// forgetEntry drops e if it is still the entry of its repository.
func (c *cache) forgetEntry(e *entry) {
	c.mu.Lock()
	defer c.unlock()
	if c.entries[e.id] == e {
		c.dropLocked(e)
	}
}

// forget drops the entry of the repository id.
func (c *cache) forget(id domain.RepoID) {
	c.mu.Lock()
	defer c.unlock()
	if e := c.entries[id]; e != nil {
		c.dropLocked(e)
	}
}

// close drops every entry; later gets fail with ErrClosed. The repositories
// nobody uses are closed when it returns; the others when their last reader
// is done. It ends the sweeper and waits for it.
func (c *cache) close() {
	c.stopped.Do(func() { close(c.stop) })
	c.swept.Wait()
	c.mu.Lock()
	defer c.unlock()
	c.closed = true
	for _, e := range c.entries {
		c.dropLocked(e)
	}
}

// size returns the number of cached repositories.
func (c *cache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func identity(fi fs.FileInfo) (dev, ino uint64) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), st.Ino //nolint:unconvert // Dev is uint32 on some platforms
	}
	return 0, 0
}
