package gitcache

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const payload = 64 << 10 // bytes written per fake repository

// writeRepo is an UnpackFunc that writes a marker file of payload bytes.
func writeRepo(id string) UnpackFunc {
	return func(dir string) error {
		data := []byte(strings.Repeat(id[:1], payload))
		return os.WriteFile(filepath.Join(dir, "marker"), data, 0o644)
	}
}

func countingUnpack(id string, n *int32) UnpackFunc {
	return func(dir string) error {
		atomic.AddInt32(n, 1)
		return writeRepo(id)(dir)
	}
}

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

func newTestCache(t *testing.T, cfg Config) (*Cache, *fakeClock) {
	t.Helper()
	if cfg.Root == "" {
		cfg.Root = t.TempDir()
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	clk := &fakeClock{t: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	c.now = clk.Now
	return c, clk
}

// oneRepoSize measures what writeRepo occupies on this filesystem.
func oneRepoSize(t *testing.T) int64 {
	t.Helper()
	dir := t.TempDir()
	if err := writeRepo("x")(dir); err != nil {
		t.Fatal(err)
	}
	return dirSize(dir)
}

func acquire(t *testing.T, c *Cache, id string) *Handle {
	t.Helper()
	h, err := c.Acquire(context.Background(), id, 0, writeRepo(id))
	if err != nil {
		t.Fatalf("Acquire(%s): %v", id, err)
	}
	return h
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// leftovers lists hidden temporary directories in root.
func leftovers(t *testing.T, root string) []string {
	t.Helper()
	ents, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestAcquireUnpacksOnceAndReuses(t *testing.T) {
	c, _ := newTestCache(t, Config{})
	var n int32
	for i := 0; i < 3; i++ {
		h, err := c.Acquire(context.Background(), "abc12", 0, countingUnpack("abc12", &n))
		if err != nil {
			t.Fatal(err)
		}
		if h.Dir() != filepath.Join(c.Root(), "abc12") {
			t.Fatalf("Dir = %s", h.Dir())
		}
		if !exists(filepath.Join(h.Dir(), "marker")) {
			t.Fatal("marker missing")
		}
		h.Release()
		h.Release() // idempotent
	}
	if n != 1 {
		t.Fatalf("unpacked %d times, want 1", n)
	}
	s := c.Stats()
	if s.Entries != 1 || s.InUse != 0 || s.Bytes <= 0 || s.ReservedBytes != 0 {
		t.Fatalf("stats = %+v", s)
	}
	if l := leftovers(t, c.Root()); len(l) != 0 {
		t.Fatalf("temporary directories left behind: %v", l)
	}
}

func TestConcurrentAcquireSharesOneUnpack(t *testing.T) {
	c, _ := newTestCache(t, Config{})
	var n int32
	gate := make(chan struct{})
	unpack := func(dir string) error {
		atomic.AddInt32(&n, 1)
		<-gate
		return writeRepo("abc12")(dir)
	}
	var wg sync.WaitGroup
	handles := make([]*Handle, 20)
	errs := make([]error, 20)
	for i := range handles {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			handles[i], errs[i] = c.Acquire(context.Background(), "abc12", 0, unpack)
		}(i)
	}
	// Wait until every goroutine has pinned the pending entry.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		e := c.entries["abc12"]
		refs := 0
		if e != nil {
			refs = e.refs
		}
		c.mu.Unlock()
		if refs == 20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d waiters joined", refs)
		}
		time.Sleep(time.Millisecond)
	}
	close(gate)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
	}
	if n != 1 {
		t.Fatalf("unpacked %d times, want 1", n)
	}
	if got := c.Stats().InUse; got != 1 {
		t.Fatalf("InUse = %d, want 1", got)
	}
	for _, h := range handles {
		h.Release()
	}
	if got := c.Stats().InUse; got != 0 {
		t.Fatalf("InUse after release = %d", got)
	}
}

func TestEvictsLeastRecentlyUsedOverMaxBytes(t *testing.T) {
	one := oneRepoSize(t)
	c, clk := newTestCache(t, Config{MaxBytes: 3*one + one/2})
	for _, id := range []string{"aaaaa", "bbbbb", "ccccc"} {
		acquire(t, c, id).Release()
		clk.Advance(time.Minute)
	}
	// Touch aaaaa so bbbbb becomes least recently used.
	acquire(t, c, "aaaaa").Release()
	clk.Advance(time.Minute)

	acquire(t, c, "ddddd").Release()

	root := c.Root()
	if exists(filepath.Join(root, "bbbbb")) {
		t.Fatal("least recently used copy bbbbb was not evicted")
	}
	for _, id := range []string{"aaaaa", "ccccc", "ddddd"} {
		if !exists(filepath.Join(root, id)) {
			t.Fatalf("%s was evicted", id)
		}
	}
	s := c.Stats()
	if s.Entries != 3 || s.Bytes > c.cfg.MaxBytes {
		t.Fatalf("stats = %+v, max %d", s, c.cfg.MaxBytes)
	}
	if s.Bytes != dirSize(filepath.Join(root, "aaaaa"))*3 {
		t.Fatalf("accounted %d bytes, disk has %d", s.Bytes, dirSize(filepath.Join(root, "aaaaa"))*3)
	}
	if l := leftovers(t, root); len(l) != 0 {
		t.Fatalf("evicted directories left behind: %v", l)
	}
}

func TestEvictedCopyIsUnpackedAgain(t *testing.T) {
	one := oneRepoSize(t)
	c, clk := newTestCache(t, Config{MaxBytes: one + one/2})
	var n int32
	h, _ := c.Acquire(context.Background(), "aaaaa", 0, countingUnpack("aaaaa", &n))
	h.Release()
	clk.Advance(time.Minute)
	acquire(t, c, "bbbbb").Release()
	if exists(filepath.Join(c.Root(), "aaaaa")) {
		t.Fatal("aaaaa should have been evicted")
	}
	h, err := c.Acquire(context.Background(), "aaaaa", 0, countingUnpack("aaaaa", &n))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if n != 2 || !exists(filepath.Join(h.Dir(), "marker")) {
		t.Fatalf("unpacks = %d, marker exists = %v", n, exists(filepath.Join(h.Dir(), "marker")))
	}
}

func TestInUseCopyIsNeverEvicted(t *testing.T) {
	one := oneRepoSize(t)
	c, clk := newTestCache(t, Config{MaxBytes: one + one/2})
	held := acquire(t, c, "aaaaa")
	clk.Advance(time.Minute)
	// Over the cap while aaaaa is pinned: aaaaa must survive, bbbbb is
	// still served.
	b := acquire(t, c, "bbbbb")
	if !exists(filepath.Join(held.Dir(), "marker")) {
		t.Fatal("pinned copy was deleted")
	}
	if !exists(filepath.Join(b.Dir(), "marker")) {
		t.Fatal("new copy missing")
	}
	b.Release()
	// bbbbb is idle and over the cap, aaaaa still pinned.
	if exists(b.Dir()) {
		t.Fatal("idle bbbbb should be evicted while over the cap")
	}
	if !exists(held.Dir()) {
		t.Fatal("pinned copy was deleted")
	}
	held.Release()
	if s := c.Stats(); s.Entries != 1 || s.Bytes > c.cfg.MaxBytes {
		t.Fatalf("stats = %+v", s)
	}
}

func TestReleaseEnforcesCapWhenEverythingWasPinned(t *testing.T) {
	one := oneRepoSize(t)
	c, clk := newTestCache(t, Config{MaxBytes: 2*one + one/2})
	var hs []*Handle
	for _, id := range []string{"aaaaa", "bbbbb", "ccccc", "ddddd"} {
		hs = append(hs, acquire(t, c, id))
		clk.Advance(time.Minute)
	}
	if got := c.Stats().Entries; got != 4 {
		t.Fatalf("entries = %d, want 4 while all pinned", got)
	}
	for _, h := range hs {
		h.Release()
	}
	s := c.Stats()
	if s.Bytes > c.cfg.MaxBytes || s.Entries != 2 {
		t.Fatalf("after releases stats = %+v, max %d", s, c.cfg.MaxBytes)
	}
}

// diskModel reports free space as capacity minus what is under root.
func diskModel(root string, capacity int64) func(string) (int64, bool) {
	return func(string) (int64, bool) { return capacity - dirSize(root), true }
}

func TestMinFreeEvictsIdleCopiesToMakeRoom(t *testing.T) {
	one := oneRepoSize(t)
	root := t.TempDir()
	// Room for the floor plus three copies.
	c, clk := newTestCache(t, Config{Root: root, MinFreeBytes: 10 * one, FreeSpace: diskModel(root, 13*one+one/2)})
	for _, id := range []string{"aaaaa", "bbbbb", "ccccc"} {
		acquire(t, c, id).Release()
		clk.Advance(time.Minute)
	}
	// Reserving one more copy must evict the oldest first.
	h, err := c.Acquire(context.Background(), "ddddd", one, writeRepo("ddddd"))
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if exists(filepath.Join(root, "aaaaa")) {
		t.Fatal("oldest copy aaaaa should have been evicted for free space")
	}
	if !exists(filepath.Join(root, "bbbbb")) || !exists(filepath.Join(root, "ddddd")) {
		t.Fatal("evicted more than needed")
	}
	if free, _ := c.freeSpace(root); free < c.cfg.MinFreeBytes {
		t.Fatalf("free %d below floor %d", free, c.cfg.MinFreeBytes)
	}
}

func TestMinFreeRefusesWhenNothingCanBeEvicted(t *testing.T) {
	one := oneRepoSize(t)
	root := t.TempDir()
	c, _ := newTestCache(t, Config{Root: root, MinFreeBytes: 10 * one, FreeSpace: diskModel(root, 11*one+one/2)})
	held := acquire(t, c, "aaaaa")
	defer held.Release()
	var n int32
	_, err := c.Acquire(context.Background(), "bbbbb", one, countingUnpack("bbbbb", &n))
	if !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("err = %v, want ErrInsufficientSpace", err)
	}
	if n != 0 {
		t.Fatal("unpack ran despite the free space floor")
	}
	if exists(filepath.Join(root, "bbbbb")) {
		t.Fatal("refused copy exists on disk")
	}
	s := c.Stats()
	if s.Entries != 1 || s.ReservedBytes != 0 {
		t.Fatalf("stats = %+v", s)
	}
	if l := leftovers(t, root); len(l) != 0 {
		t.Fatalf("leftovers: %v", l)
	}
}

func TestSweepDeletesIdleCopiesPastMaxIdle(t *testing.T) {
	c, clk := newTestCache(t, Config{MaxIdle: time.Hour})
	acquire(t, c, "aaaaa").Release()
	clk.Advance(50 * time.Minute)
	acquire(t, c, "bbbbb").Release()
	held := acquire(t, c, "ccccc")
	clk.Advance(20 * time.Minute)
	c.Sweep()
	if exists(filepath.Join(c.Root(), "aaaaa")) {
		t.Fatal("aaaaa idle 70m should be swept")
	}
	if !exists(filepath.Join(c.Root(), "bbbbb")) {
		t.Fatal("bbbbb idle 20m should stay")
	}
	clk.Advance(2 * time.Hour)
	c.Sweep()
	if exists(filepath.Join(c.Root(), "bbbbb")) {
		t.Fatal("bbbbb should be swept")
	}
	if !exists(held.Dir()) {
		t.Fatal("pinned copy swept")
	}
	held.Release()
}

func TestScanAdoptsExistingCopiesAndTrimsOldestFirst(t *testing.T) {
	one := oneRepoSize(t)
	root := t.TempDir()
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	ids := []string{"old01", "mid02", "new03", "new04"}
	for i, id := range ids {
		dir := filepath.Join(root, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeRepo(id)(dir); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(dir, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	// Leftovers of an interrupted unpack and eviction, and a stray file.
	for _, d := range []string{".unpack-abcde-123", ".evict-fghij-456"} {
		if err := os.MkdirAll(filepath.Join(root, d, "objects"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	c, _ := newTestCache(t, Config{Root: root, MaxBytes: 2*one + one/2})
	if err := c.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(root, "old01")) || exists(filepath.Join(root, "mid02")) {
		t.Fatal("oldest copies should be trimmed after scan")
	}
	if !exists(filepath.Join(root, "new03")) || !exists(filepath.Join(root, "new04")) {
		t.Fatal("newest copies should survive")
	}
	if l := leftovers(t, root); len(l) != 0 {
		t.Fatalf("leftovers not cleaned: %v", l)
	}
	if !exists(filepath.Join(root, "README")) {
		t.Fatal("non-directory entries must be left alone")
	}
	s := c.Stats()
	if s.Entries != 2 || s.Bytes != 2*dirSize(filepath.Join(root, "new03")) {
		t.Fatalf("stats = %+v", s)
	}
	// An adopted copy is served without unpacking.
	var n int32
	h, err := c.Acquire(context.Background(), "new03", 0, countingUnpack("new03", &n))
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if n != 0 {
		t.Fatal("adopted copy was unpacked again")
	}
}

func TestAcquireAdoptsUnscannedCopyWithoutUnpacking(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "prev1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeRepo("prev1")(dir); err != nil {
		t.Fatal(err)
	}
	c, _ := newTestCache(t, Config{Root: root})
	var n int32
	h, err := c.Acquire(context.Background(), "prev1", 0, countingUnpack("prev1", &n))
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if n != 0 {
		t.Fatal("existing copy was unpacked again")
	}
	if got, want := c.Stats().Bytes, dirSize(dir); got != want {
		t.Fatalf("accounted %d, want %d", got, want)
	}
	// A later Scan must not double count it.
	if err := c.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := c.Stats().Bytes, dirSize(dir); got != want {
		t.Fatalf("after scan accounted %d, want %d", got, want)
	}
}

func TestCopyDeletedOutsideCacheIsUnpackedAgain(t *testing.T) {
	c, _ := newTestCache(t, Config{})
	var n int32
	h, _ := c.Acquire(context.Background(), "aaaaa", 0, countingUnpack("aaaaa", &n))
	h.Release()
	// The host-side pruner deletes it behind the cache's back.
	if err := os.RemoveAll(h.Dir()); err != nil {
		t.Fatal(err)
	}
	h, err := c.Acquire(context.Background(), "aaaaa", 0, countingUnpack("aaaaa", &n))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release()
	if n != 2 || !exists(filepath.Join(h.Dir(), "marker")) {
		t.Fatalf("unpacks = %d", n)
	}
	if got, want := c.Stats().Bytes, dirSize(h.Dir()); got != want {
		t.Fatalf("accounted %d, want %d", got, want)
	}
}

func TestFailedUnpackLeavesNothingAndRetries(t *testing.T) {
	c, _ := newTestCache(t, Config{})
	boom := errors.New("corrupt tar")
	_, err := c.Acquire(context.Background(), "aaaaa", 1234, func(dir string) error {
		os.WriteFile(filepath.Join(dir, "partial"), []byte("x"), 0o644)
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if exists(filepath.Join(c.Root(), "aaaaa")) {
		t.Fatal("partial copy left at the served path")
	}
	if l := leftovers(t, c.Root()); len(l) != 0 {
		t.Fatalf("leftovers: %v", l)
	}
	if s := c.Stats(); s.Entries != 0 || s.ReservedBytes != 0 || s.Bytes != 0 {
		t.Fatalf("stats = %+v", s)
	}
	h := acquire(t, c, "aaaaa")
	h.Release()
}

func TestWaiterSeesUnpackError(t *testing.T) {
	c, _ := newTestCache(t, Config{})
	gate := make(chan struct{})
	boom := errors.New("boom")
	bg := make(chan struct{})
	go func() {
		defer close(bg)
		c.Acquire(context.Background(), "aaaaa", 0, func(string) error { <-gate; return boom })
	}()
	defer func() { <-bg }() // finish before TempDir cleanup
	for {
		c.mu.Lock()
		_, ok := c.entries["aaaaa"]
		c.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	done := make(chan error)
	go func() {
		_, err := c.Acquire(context.Background(), "aaaaa", 0, writeRepo("aaaaa"))
		done <- err
	}()
	time.Sleep(10 * time.Millisecond)
	close(gate)
	if err := <-done; !errors.Is(err, boom) {
		t.Fatalf("waiter err = %v", err)
	}
}

func TestWaiterHonorsContextCancellation(t *testing.T) {
	c, _ := newTestCache(t, Config{})
	gate := make(chan struct{})
	bg := make(chan struct{})
	go func() {
		defer close(bg)
		if h, err := c.Acquire(context.Background(), "aaaaa", 0, func(dir string) error { <-gate; return writeRepo("aaaaa")(dir) }); err == nil {
			h.Release()
		}
	}()
	// Let the unpack finish before TempDir cleanup removes its directory.
	defer func() { close(gate); <-bg }()
	for {
		c.mu.Lock()
		_, ok := c.entries["aaaaa"]
		c.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Acquire(ctx, "aaaaa", 0, writeRepo("aaaaa")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	c.mu.Lock()
	refs := c.entries["aaaaa"].refs
	c.mu.Unlock()
	if refs != 1 {
		t.Fatalf("refs = %d after cancelled waiter, want 1", refs)
	}
}

func TestMaxConcurrentUnpacks(t *testing.T) {
	c, _ := newTestCache(t, Config{MaxConcurrentUnpacks: 2})
	var cur, peak int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("r%04d", i)
			h, err := c.Acquire(context.Background(), id, 0, func(dir string) error {
				v := atomic.AddInt32(&cur, 1)
				for {
					p := atomic.LoadInt32(&peak)
					if v <= p || atomic.CompareAndSwapInt32(&peak, p, v) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				atomic.AddInt32(&cur, -1)
				return writeRepo(id)(dir)
			})
			if err != nil {
				t.Error(err)
				return
			}
			h.Release()
		}(i)
	}
	wg.Wait()
	if peak > 2 {
		t.Fatalf("peak concurrent unpacks = %d, want <= 2", peak)
	}
}

func TestInvalidIDsAreRejected(t *testing.T) {
	c, _ := newTestCache(t, Config{})
	for _, id := range []string{"", ".", "..", ".unpack-x", "a/b", `a\b`, "../etc"} {
		if _, err := c.Acquire(context.Background(), id, 0, writeRepo("x")); err == nil {
			t.Errorf("Acquire(%q) succeeded", id)
		}
	}
}

func TestAcquireTouchesDirectoryMtime(t *testing.T) {
	c, clk := newTestCache(t, Config{})
	acquire(t, c, "aaaaa").Release()
	clk.Advance(3 * time.Hour)
	acquire(t, c, "aaaaa").Release()
	info, err := os.Stat(filepath.Join(c.Root(), "aaaaa"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(clk.Now()) {
		t.Fatalf("mtime = %v, want %v", info.ModTime(), clk.Now())
	}
}

// TestConcurrentChurnKeepsPinnedCopiesIntact hammers a tiny cache from many
// goroutines. Every holder must see a complete copy for as long as it holds
// it, and the accounting must match the disk at the end. Run with -race.
func TestConcurrentChurnKeepsPinnedCopiesIntact(t *testing.T) {
	one := oneRepoSize(t)
	c, _ := newTestCache(t, Config{MaxBytes: 3 * one, MaxConcurrentUnpacks: 3})
	c.now = time.Now
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for i := 0; i < 40; i++ {
				id := fmt.Sprintf("r%04d", rng.Intn(10))
				h, err := c.Acquire(context.Background(), id, int64(rng.Intn(int(one))), writeRepo(id))
				if err != nil {
					t.Error(err)
					return
				}
				data, err := os.ReadFile(filepath.Join(h.Dir(), "marker"))
				if err != nil || len(data) != payload {
					t.Errorf("%s: pinned copy incomplete: %v (len %d)", id, err, len(data))
				}
				if rng.Intn(4) == 0 {
					c.Sweep()
				}
				h.Release()
			}
		}(g)
	}
	wg.Wait()
	s := c.Stats()
	if s.InUse != 0 || s.ReservedBytes != 0 {
		t.Fatalf("stats = %+v", s)
	}
	if s.Bytes > c.cfg.MaxBytes {
		t.Fatalf("idle cache over cap: %+v", s)
	}
	var onDisk int64
	ents, _ := os.ReadDir(c.Root())
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("leftover %s", e.Name())
		}
		onDisk += dirSize(filepath.Join(c.Root(), e.Name()))
	}
	if onDisk != s.Bytes || len(ents) != s.Entries {
		t.Fatalf("disk has %d bytes in %d dirs, accounting says %+v", onDisk, len(ents), s)
	}
}

func TestParseByteSize(t *testing.T) {
	cases := map[string]int64{
		"":         0,
		"0":        0,
		"1024":     1024,
		"20GiB":    20 << 30,
		"20gib":    20 << 30,
		"20G":      20 << 30,
		"1.5 TiB":  3 << 39,
		"500MB":    500_000_000,
		"10 KiB":   10 << 10,
		"7b":       7,
		" 2GB ":    2_000_000_000,
		"100 GiB ": 100 << 30,
	}
	for in, want := range cases {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"GiB", "-1", "20 parsecs", "1.2.3GB", "x"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Errorf("ParseByteSize(%q) succeeded", bad)
		}
	}
}

// burstOfClones fires n concurrent Acquires for different repos, each
// reserving one repo's size, against a disk with initialUnits repo-sized
// units free above nothing and a floor of floorUnits. It checks free space
// from inside every unpack (the moment data is on disk) and returns how many
// were admitted and refused.
func burstOfClones(t *testing.T, n, slots int, initialUnits, floorUnits float64) (admitted, refused int) {
	t.Helper()
	one := oneRepoSize(t)
	root := t.TempDir()
	// Half a unit of slack absorbs the root directory's own block and the
	// temporary directory's entry.
	capacity := int64(initialUnits*float64(one)) + one/2
	floor := int64(floorUnits * float64(one))
	free := diskModel(root, capacity)
	c, _ := newTestCache(t, Config{Root: root, MinFreeBytes: floor, MaxConcurrentUnpacks: slots, FreeSpace: free})

	var mu sync.Mutex
	var lowest int64 = capacity
	observe := func() {
		f, _ := free(root)
		mu.Lock()
		if f < lowest {
			lowest = f
		}
		mu.Unlock()
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var ok, no int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("b%04d", i)
			<-start
			h, err := c.Acquire(context.Background(), id, one, func(dir string) error {
				if err := writeRepo(id)(dir); err != nil {
					return err
				}
				observe()
				time.Sleep(2 * time.Millisecond) // let other admissions overlap
				return nil
			})
			switch {
			case err == nil:
				atomic.AddInt32(&ok, 1)
				// Hold the copy so it cannot be evicted to make room.
				t.Cleanup(h.Release)
			case errors.Is(err, ErrInsufficientSpace):
				atomic.AddInt32(&no, 1)
			default:
				t.Errorf("Acquire(%s): %v", id, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	observe()

	if lowest < floor {
		t.Fatalf("free space fell to %.2f units, below the %.0f-unit floor (admitted %d, refused %d)",
			float64(lowest)/float64(one), floorUnits, ok, no)
	}
	if s := c.Stats(); s.ReservedBytes != 0 {
		t.Fatalf("reservations leaked: %+v", s)
	}
	if l := leftovers(t, root); len(l) != 0 {
		t.Fatalf("leftovers: %v", l)
	}
	return int(ok), int(no)
}

// TestConcurrentBurstCannotCrossFreeFloor is the regression for a burst of
// clones all passing the free-space check against the same reading and then
// jointly writing past MinFreeBytes (15 units free, 10-unit floor, 20 clones
// of 1-unit repos once admitted 20 and left -5 units free).
func TestConcurrentBurstCannotCrossFreeFloor(t *testing.T) {
	t.Run("one slot", func(t *testing.T) {
		admitted, refused := burstOfClones(t, 20, 1, 15, 10)
		if admitted != 5 || refused != 15 {
			t.Fatalf("admitted %d, refused %d; want 5 and 15", admitted, refused)
		}
	})
	for _, slots := range []int{4, 20} {
		t.Run(fmt.Sprintf("%d slots", slots), func(t *testing.T) {
			admitted, refused := burstOfClones(t, 20, slots, 15, 10)
			// Bytes already written by an in-progress unpack are counted
			// both on disk and in its reservation, so concurrent admission
			// may refuse a little early, never late.
			if admitted > 5 || admitted < 1 || admitted+refused != 20 {
				t.Fatalf("admitted %d, refused %d; want 1..5 admitted, rest refused", admitted, refused)
			}
		})
	}
	t.Run("no slot limit", func(t *testing.T) {
		admitted, refused := burstOfClones(t, 20, 0, 15, 10)
		if admitted > 5 || admitted < 1 || admitted+refused != 20 {
			t.Fatalf("admitted %d, refused %d", admitted, refused)
		}
	})
}

// TestBurstEvictsIdleCopiesForAllReservations checks that eviction frees
// room for every pending reservation, not only the newest: with 6 idle
// copies on a disk that fits the floor plus 6, a burst of 4 new clones must
// evict at least 4 idle copies and admit all 4.
func TestBurstEvictsIdleCopiesForAllReservations(t *testing.T) {
	one := oneRepoSize(t)
	root := t.TempDir()
	capacity := 16*one + one/2
	free := diskModel(root, capacity)
	c, clk := newTestCache(t, Config{Root: root, MinFreeBytes: 10 * one, MaxConcurrentUnpacks: 4, FreeSpace: free})
	for i := 0; i < 6; i++ {
		acquire(t, c, fmt.Sprintf("idle%d", i)).Release()
		clk.Advance(time.Minute)
	}
	// Hold every write until all four are admitted: once an unpack has
	// written, its bytes count both on disk and in its reservation, which
	// would (conservatively) refuse later admissions and make this test
	// depend on scheduling.
	var entered sync.WaitGroup
	entered.Add(4)
	allAdmitted := make(chan struct{})
	go func() { entered.Wait(); close(allAdmitted) }()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("new%02d", i)
			h, err := c.Acquire(context.Background(), id, one, func(dir string) error {
				entered.Done()
				select {
				case <-allAdmitted:
				case <-time.After(5 * time.Second):
					return errors.New("not every clone was admitted")
				}
				if err := writeRepo(id)(dir); err != nil {
					return err
				}
				if f, _ := free(root); f < 10*one {
					return fmt.Errorf("free %d below floor during unpack", f)
				}
				return nil
			})
			errs[i] = err
			if err == nil {
				t.Cleanup(h.Release)
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("clone %d: %v", i, err)
		}
	}
	if f, _ := free(root); f < 10*one {
		t.Fatalf("free %d below floor", f)
	}
	if s := c.Stats(); s.ReservedBytes != 0 {
		t.Fatalf("reservations leaked: %+v", s)
	}
	if l := leftovers(t, root); len(l) != 0 {
		t.Fatalf("leftovers: %v", l)
	}
}
