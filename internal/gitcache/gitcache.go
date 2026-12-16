// Package gitcache keeps unpacked copies of archived Git repositories on local
// disk so `git http-backend` can serve clones, and bounds how much disk those
// copies may use.
//
// Every clone of an archived repo needs the repo unpacked onto disk. Before this
// package existed those copies were never deleted, so a crawler walking many
// clone links could fill the server's disk and take down everything else on
// it.
//
// The cache enforces three limits:
//
//   - MaxBytes: total size of unpacked copies. Least recently used copies that
//     no request is serving are deleted first.
//   - MinFreeBytes: free space the cache always leaves on its filesystem. If
//     an unpack would cross this floor and nothing idle can be deleted, the
//     request fails with ErrInsufficientSpace instead of filling the disk.
//   - MaxIdle: copies not used for this long are deleted by Sweep.
//
// A copy is never deleted while a request holds a Handle for it, and a copy
// is unpacked into a hidden temporary directory and renamed into place, so a
// request never sees a half-written repository.
package gitcache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// unpackPrefix names in-progress unpacks. They are hidden (leading dot)
	// so git http-backend can never serve one and no archive short ID can
	// collide with one.
	unpackPrefix = ".unpack-"
	// evictPrefix names copies renamed out of the way before deletion.
	evictPrefix = ".evict-"
)

// ErrInsufficientSpace means a copy could not be unpacked without dropping the
// filesystem below MinFreeBytes, and every copy that could have been deleted to
// make room is in use.
var ErrInsufficientSpace = errors.New("gitcache: not enough free disk space to unpack repository")

// Config bounds the cache. Zero disables the corresponding limit.
type Config struct {
	// Root is the directory holding one subdirectory per short ID.
	Root string
	// MaxBytes caps the total disk usage of unpacked copies.
	MaxBytes int64
	// MinFreeBytes is the free space to leave on Root's filesystem.
	MinFreeBytes int64
	// MaxIdle deletes copies not used for this long (enforced by Sweep).
	MaxIdle time.Duration
	// MaxConcurrentUnpacks limits how many repositories unpack at once.
	MaxConcurrentUnpacks int
	// FreeSpace reports the bytes available on Root's filesystem. Nil uses
	// statfs. Tests substitute a model of the disk.
	FreeSpace func(path string) (int64, bool)
}

// UnpackFunc writes a repository into dir, which already exists and is empty.
type UnpackFunc func(dir string) error

type entry struct {
	id       string
	size     int64
	lastUsed time.Time
	refs     int
	reserve  int64         // bytes reserved while pending
	ready    chan struct{} // closed when the unpack finishes
	err      error         // set before ready closes if the unpack failed
}

func (e *entry) isReady() bool {
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
}

// Cache is safe for concurrent use.
type Cache struct {
	cfg Config
	sem chan struct{}

	// Injection points for tests.
	now       func() time.Time
	freeSpace func(path string) (int64, bool)

	// space serializes every "read free space, evict, delete" sequence,
	// so no admission reads the filesystem's free figure while copies it
	// (or another request) evicted are half deleted. Lock order: space, mu.
	space sync.Mutex

	mu       sync.Mutex
	entries  map[string]*entry
	total    int64 // bytes used by ready entries
	reserved int64 // bytes reserved by pending unpacks
}

// New creates the root directory and returns a cache. Call Scan to account
// for copies left on disk by a previous process.
func New(cfg Config) (*Cache, error) {
	if cfg.Root == "" {
		return nil, errors.New("gitcache: root directory is required")
	}
	if err := os.MkdirAll(cfg.Root, 0o755); err != nil {
		return nil, err
	}
	c := &Cache{
		cfg:       cfg,
		now:       time.Now,
		freeSpace: diskFree,
		entries:   make(map[string]*entry),
	}
	if cfg.FreeSpace != nil {
		c.freeSpace = cfg.FreeSpace
	}
	if cfg.MaxConcurrentUnpacks > 0 {
		c.sem = make(chan struct{}, cfg.MaxConcurrentUnpacks)
	}
	return c, nil
}

// Root returns the cache directory.
func (c *Cache) Root() string { return c.cfg.Root }

// Handle pins one unpacked copy. The copy is not deleted until Release.
type Handle struct {
	c    *Cache
	e    *entry
	dir  string
	once sync.Once
}

// Dir is the unpacked repository directory.
func (h *Handle) Dir() string { return h.dir }

// Release unpins the copy and enforces the cache limits. It is safe to call
// more than once.
func (h *Handle) Release() {
	h.once.Do(func() {
		h.c.space.Lock()
		defer h.c.space.Unlock()
		h.c.mu.Lock()
		h.e.refs--
		if h.c.entries[h.e.id] == h.e {
			h.e.lastUsed = h.c.now()
		}
		victims, _, _ := h.c.evictLocked("")
		h.c.mu.Unlock()
		h.c.remove(victims)
	})
}

// Stats is a point-in-time view of the cache.
type Stats struct {
	Entries       int
	Bytes         int64
	ReservedBytes int64
	InUse         int
}

// Stats reports the cache's accounting.
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Stats{Entries: len(c.entries), Bytes: c.total, ReservedBytes: c.reserved}
	for _, e := range c.entries {
		if e.refs > 0 {
			s.InUse++
		}
	}
	return s
}

func validID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.HasPrefix(id, ".") &&
		!strings.ContainsAny(id, `/\`)
}

// Acquire returns a pinned, fully unpacked copy of the repository with the
// given short ID, unpacking it with unpack if needed. expectedSize (the
// stored archive's size, or 0 if unknown) is reserved before unpacking:
// admission checks free space against every reservation still pending, so a
// burst of concurrent unpacks cannot jointly cross MinFreeBytes. Concurrent
// requests for the same ID share one unpack.
func (c *Cache) Acquire(ctx context.Context, id string, expectedSize int64, unpack UnpackFunc) (*Handle, error) {
	if !validID(id) {
		return nil, fmt.Errorf("gitcache: invalid repository id %q", id)
	}
	dir := filepath.Join(c.cfg.Root, id)
	if expectedSize < 0 {
		expectedSize = 0
	}

	c.mu.Lock()
	if e, ok := c.entries[id]; ok {
		// A ready, idle copy whose directory vanished (an operator or the
		// host-side pruner deleted it) is stale: forget it and unpack again.
		if e.isReady() && e.refs == 0 && !isDir(dir) {
			c.dropLocked(e)
		} else {
			e.refs++
			c.mu.Unlock()
			return c.wait(ctx, e, dir)
		}
	}

	e := &entry{id: id, refs: 1, ready: make(chan struct{})}
	c.entries[id] = e
	c.mu.Unlock()

	// fill accounts the copy's size (and settles its reservation) itself.
	err := c.fill(ctx, e, dir, expectedSize, unpack)

	c.space.Lock()
	defer c.space.Unlock()
	c.mu.Lock()
	if err != nil {
		e.err = err
		if c.entries[id] == e {
			delete(c.entries, id)
		}
		close(e.ready)
		c.mu.Unlock()
		return nil, err
	}
	e.lastUsed = c.now()
	close(e.ready)
	victims, _, _ := c.evictLocked("")
	c.mu.Unlock()
	c.remove(victims)
	c.touch(dir)
	return &Handle{c: c, e: e, dir: dir}, nil
}

func (c *Cache) wait(ctx context.Context, e *entry, dir string) (*Handle, error) {
	select {
	case <-e.ready:
	case <-ctx.Done():
		c.mu.Lock()
		e.refs--
		c.mu.Unlock()
		return nil, ctx.Err()
	}
	if e.err != nil {
		return nil, e.err
	}
	c.mu.Lock()
	e.lastUsed = c.now()
	c.mu.Unlock()
	c.touch(dir)
	return &Handle{c: c, e: e, dir: dir}, nil
}

// fill makes dir hold the repository and adds its disk usage to the
// cache's total. e is the caller's pending entry.
func (c *Cache) fill(ctx context.Context, e *entry, dir string, expectedSize int64, unpack UnpackFunc) error {
	// A copy left by a previous process that Scan has not reached yet.
	if isDir(dir) {
		c.account(e, dirSize(dir))
		return nil
	}
	// Take the unpack slot before admission, so the space check sees every
	// unpack that will run before this one finishes.
	if c.sem != nil {
		select {
		case c.sem <- struct{}{}:
			defer func() { <-c.sem }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := c.admit(e, expectedSize); err != nil {
		return err
	}
	// Runs before the slot is released (defers are LIFO), so the next
	// admission never counts this unpack twice (once on disk, once
	// reserved).
	defer c.unreserve(e)

	tmp, err := os.MkdirTemp(c.cfg.Root, unpackPrefix+e.id+"-")
	if err != nil {
		return err
	}
	if err := unpack(tmp); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	size := dirSize(tmp)
	if err := os.Rename(tmp, dir); err != nil {
		os.RemoveAll(tmp)
		if isDir(dir) {
			c.account(e, dirSize(dir))
			return nil
		}
		return err
	}
	c.account(e, size)
	return nil
}

// account records the disk usage of e's unpacked copy.
func (c *Cache) account(e *entry, size int64) {
	c.mu.Lock()
	e.size = size
	if c.entries[e.id] == e {
		c.total += size
	}
	c.mu.Unlock()
}

// unreserve releases e's reservation.
func (c *Cache) unreserve(e *entry) {
	c.mu.Lock()
	c.reserved -= e.reserve
	e.reserve = 0
	c.mu.Unlock()
}

// admit reserves need bytes for e, first evicting idle copies if the cache
// would exceed its limits. Check and reservation happen under one lock, so
// concurrent admissions cannot all pass against the same free-space reading.
// It refuses with ErrInsufficientSpace when free space, minus every pending
// reservation including this one, would fall below MinFreeBytes.
func (c *Cache) admit(e *entry, need int64) error {
	c.space.Lock()
	c.mu.Lock()
	c.reserved += need
	e.reserve = need
	victims, free, freeKnown := c.evictLocked(e.id)
	refuse := c.cfg.MinFreeBytes > 0 && freeKnown && free-c.reserved < c.cfg.MinFreeBytes
	reserved := c.reserved
	if refuse {
		c.reserved -= need
		e.reserve = 0
	}
	c.mu.Unlock()
	// Delete before releasing space: the check counted these as free.
	c.remove(victims)
	c.space.Unlock()
	if refuse {
		slog.Warn("Git cache refused unpack: disk too full",
			"free_bytes", free, "need_bytes", need, "reserved_bytes", reserved,
			"min_free_bytes", c.cfg.MinFreeBytes)
		return ErrInsufficientSpace
	}
	return nil
}

// evictLocked picks idle copies to delete, least recently used first, until
// the cache fits its limits counting every pending reservation, and renames
// each out of the way so a new request cannot pin it. keep is never evicted.
// It returns the renamed copies, which the caller must pass to remove after
// unlocking, and the free space projected once they are deleted (freeKnown
// is false when MinFreeBytes is unset or the filesystem cannot report it).
//
// The caller must hold c.space, so the free figure is not read while
// earlier victims are half deleted. The projection is conservative: bytes an
// in-progress unpack has already written are both off the filesystem's free
// count and still in c.reserved.
func (c *Cache) evictLocked(keep string) (victims []victim, free int64, freeKnown bool) {
	if c.cfg.MinFreeBytes > 0 {
		free, freeKnown = c.freeSpace(c.cfg.Root)
	}
	var candidates []*entry
	for _, e := range c.entries {
		if e.id != keep && e.refs == 0 && e.isReady() && e.err == nil {
			candidates = append(candidates, e)
		}
	}
	if len(candidates) == 0 {
		return nil, free, freeKnown
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].lastUsed.Before(candidates[j].lastUsed)
	})

	now := c.now()
	over := func(e *entry) bool {
		if c.cfg.MaxIdle > 0 && now.Sub(e.lastUsed) > c.cfg.MaxIdle {
			return true
		}
		if c.cfg.MaxBytes > 0 && c.total+c.reserved > c.cfg.MaxBytes {
			return true
		}
		if freeKnown && free-c.reserved < c.cfg.MinFreeBytes {
			return true
		}
		return false
	}

	for _, e := range candidates {
		if !over(e) {
			continue
		}
		dir := filepath.Join(c.cfg.Root, e.id)
		c.dropLocked(e)
		free += e.size
		// Rename while locked: once this returns, Acquire sees no directory
		// and unpacks a fresh copy rather than pinning one being deleted.
		tmp := filepath.Join(c.cfg.Root, fmt.Sprintf("%s%s-%d", evictPrefix, e.id, now.UnixNano()))
		if err := os.Rename(dir, tmp); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("Git cache could not move copy for deletion", "id", e.id, "error", err)
			}
			continue
		}
		victims = append(victims, victim{path: tmp})
	}
	return victims, free, freeKnown
}

func (c *Cache) dropLocked(e *entry) {
	if c.entries[e.id] == e {
		delete(c.entries, e.id)
		c.total -= e.size
	}
}

// victim is an evicted copy renamed out of the way, awaiting deletion.
type victim struct {
	path string
}

// remove deletes evicted copies outside the lock.
func (c *Cache) remove(victims []victim) {
	for _, v := range victims {
		if err := os.RemoveAll(v.path); err != nil {
			slog.Warn("Git cache could not delete evicted copy", "path", v.path, "error", err)
		}
	}
	if len(victims) > 0 {
		s := c.Stats()
		slog.Info("Git cache evicted copies", "evicted", len(victims),
			"entries", s.Entries, "bytes", s.Bytes, "max_bytes", c.cfg.MaxBytes)
	}
}

// touch updates the directory's mtime so host-side tooling that prunes by
// age (and Scan after a restart) sees when the copy was last used.
func (c *Cache) touch(dir string) {
	t := c.now()
	_ = os.Chtimes(dir, t, t)
}

// Sweep deletes idle copies past MaxIdle and enforces the size and free
// space limits. Free space can shrink for reasons outside the cache, so this
// runs periodically, not only when a request finishes.
func (c *Cache) Sweep() {
	c.space.Lock()
	defer c.space.Unlock()
	c.mu.Lock()
	victims, _, _ := c.evictLocked("")
	c.mu.Unlock()
	c.remove(victims)
}

// Scan accounts for copies already on disk (from before a restart) and
// deletes leftovers of interrupted unpacks and evictions. Each copy's last
// use is taken from its directory's mtime. It finishes with a Sweep, so an
// over-limit cache is trimmed at startup.
func (c *Cache) Scan(ctx context.Context) error {
	dirents, err := os.ReadDir(c.cfg.Root)
	if err != nil {
		return err
	}
	adopted := 0
	for _, d := range dirents {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := d.Name()
		path := filepath.Join(c.cfg.Root, name)
		if strings.HasPrefix(name, unpackPrefix) || strings.HasPrefix(name, evictPrefix) {
			if err := os.RemoveAll(path); err != nil {
				slog.Warn("Git cache could not delete leftover directory", "path", path, "error", err)
			}
			continue
		}
		if !d.IsDir() || !validID(name) {
			continue
		}
		c.mu.Lock()
		_, known := c.entries[name]
		c.mu.Unlock()
		if known {
			continue
		}
		info, err := d.Info()
		if err != nil {
			continue
		}
		size := dirSize(path)
		c.mu.Lock()
		if _, known := c.entries[name]; !known && isDir(path) {
			e := &entry{id: name, size: size, lastUsed: info.ModTime(), ready: make(chan struct{})}
			close(e.ready)
			c.entries[name] = e
			c.total += size
			adopted++
		}
		c.mu.Unlock()
	}
	s := c.Stats()
	slog.Info("Git cache scanned existing copies", "adopted", adopted,
		"entries", s.Entries, "bytes", s.Bytes, "max_bytes", c.cfg.MaxBytes,
		"min_free_bytes", c.cfg.MinFreeBytes, "max_idle", c.cfg.MaxIdle)
	c.Sweep()
	return nil
}

// Run scans existing copies, then sweeps every interval until ctx ends.
func (c *Cache) Run(ctx context.Context, interval time.Duration) {
	if err := c.Scan(ctx); err != nil && ctx.Err() == nil {
		slog.Error("Git cache startup scan failed", "error", err)
	}
	if interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.Sweep()
		}
	}
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// dirSize returns the disk usage of a directory tree.
func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += diskUsage(info)
		return nil
	})
	return total
}
