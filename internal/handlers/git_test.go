package handlers

import (
	"archive/tar"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"arker/internal/archivers"
	"arker/internal/gitcache"
	"arker/internal/models"
	"arker/internal/storage"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// storeBareRepoTar builds a bare repository the way the git archiver does
// (bare clone, tarred with AddDirToTar) and stores it under key.
func storeBareRepoTar(t *testing.T, store storage.Storage, key string) {
	t.Helper()
	work := t.TempDir()
	runGit(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte("hello from the archive\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, work, "add", ".")
	runGit(t, work, "commit", "-q", "-m", "initial")
	bare := filepath.Join(t.TempDir(), "bare")
	runGit(t, work, "clone", "-q", "--bare", work, bare)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := archivers.AddDirToTar(tw, bare, ""); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	w, err := store.Writer(key)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(buf.Bytes())
	w.Close()
}

func seedGitCapture(t *testing.T, db *gorm.DB, shortID, key, status string) {
	t.Helper()
	u := models.ArchivedURL{Original: "https://github.com/example/" + shortID}
	if err := db.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	capture := models.Capture{ArchivedURLID: u.ID, Timestamp: time.Now(), ShortID: shortID}
	if err := db.Create(&capture).Error; err != nil {
		t.Fatal(err)
	}
	item := models.ArchiveItem{CaptureID: capture.ID, Type: "git", Status: status, StorageKey: key, Extension: ".tar"}
	if err := db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
}

var gitTestDBSeq int64

// newGitTestDB opens a private in-memory database. A name unique per call
// (not just per test) keeps -count=N repeats from sharing rows.
func newGitTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("file:gittest_%d_%d?mode=memory&cache=shared", os.Getpid(), atomic.AddInt64(&gitTestDBSeq, 1))
	db, err := gorm.Open(sqlite.Open(name), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.ArchivedURL{}, &models.Capture{}, &models.ArchiveItem{}, &models.ArchiveItemLog{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return db
}

type gitTestEnv struct {
	db     *gorm.DB
	store  *storage.MemoryStorage
	cache  *gitcache.Cache
	router *gin.Engine
}

func newGitTestEnv(t *testing.T, cfg gitcache.Config) *gitTestEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	db := newGitTestDB(t)
	store := storage.NewMemoryStorage()
	if cfg.Root == "" {
		cfg.Root = t.TempDir()
	}
	cache, err := gitcache.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/robots.txt", ServeRobotsTxt)
	r.Any("/git/*path", func(c *gin.Context) { GitHandler(c, store, db, cache) })
	return &gitTestEnv{db: db, store: store, cache: cache, router: r}
}

func (e *gitTestEnv) do(method, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func cacheDirs(t *testing.T, root string) []string {
	t.Helper()
	ents, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestGitCloneThroughCache(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{})
	storeBareRepoTar(t, env.store, "repo1/git.tar")
	seedGitCapture(t, env.db, "repo1", "repo1/git.tar", "completed")

	srv := httptest.NewServer(env.router)
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "clone")
	runGit(t, t.TempDir(), "clone", "-q", srv.URL+"/git/repo1", dest)
	data, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	if err != nil || string(data) != "hello from the archive\n" {
		t.Fatalf("cloned file = %q, %v", data, err)
	}
	s := env.cache.Stats()
	if s.Entries != 1 || s.InUse != 0 || s.Bytes <= 0 {
		t.Fatalf("cache stats after clone = %+v", s)
	}
	// A second clone reuses the copy.
	runGit(t, t.TempDir(), "clone", "-q", srv.URL+"/git/repo1", filepath.Join(t.TempDir(), "clone2"))
	if got := env.cache.Stats().Entries; got != 1 {
		t.Fatalf("entries = %d", got)
	}
}

func TestGitCloneEvictsOldCopiesOverCap(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{MaxBytes: 1}) // keep at most nothing idle
	srv := httptest.NewServer(env.router)
	defer srv.Close()
	for _, id := range []string{"repoA", "repoB", "repoC"} {
		storeBareRepoTar(t, env.store, id+"/git.tar")
		seedGitCapture(t, env.db, id, id+"/git.tar", "completed")
		runGit(t, t.TempDir(), "clone", "-q", srv.URL+"/git/"+id, filepath.Join(t.TempDir(), id))
		if dirs := cacheDirs(t, env.cache.Root()); len(dirs) != 0 {
			t.Fatalf("after cloning %s, cache holds %v; want every idle copy evicted", id, dirs)
		}
	}
}

func TestGitBareCloneLinkDoesNotUnpack(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{})
	storeBareRepoTar(t, env.store, "repo1/git.tar")
	seedGitCapture(t, env.db, "repo1", "repo1/git.tar", "completed")

	for _, target := range []string{"/git/repo1", "/git/repo1/"} {
		w := env.do(http.MethodGet, target)
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/repo1" {
			t.Fatalf("GET %s = %d Location=%q, want 302 to /repo1", target, w.Code, w.Header().Get("Location"))
		}
		if got := w.Header().Get("X-Robots-Tag"); got != GitRobotsTag {
			t.Fatalf("X-Robots-Tag = %q", got)
		}
	}
	if dirs := cacheDirs(t, env.cache.Root()); len(dirs) != 0 {
		t.Fatalf("opening the clone link unpacked: %v", dirs)
	}
}

func TestGitNonProtocolPathsDoNotUnpack(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{})
	storeBareRepoTar(t, env.store, "repo1/git.tar")
	seedGitCapture(t, env.db, "repo1", "repo1/git.tar", "completed")

	cases := []struct {
		method, target string
		want           int
	}{
		{http.MethodGet, "/git/repo1/README.md", http.StatusNotFound},
		{http.MethodGet, "/git/repo1/config", http.StatusNotFound},
		{http.MethodGet, "/git/repo1/tree/main", http.StatusNotFound},
		{http.MethodGet, "/git/repo1/objects/zz/notanobject", http.StatusNotFound},
		{http.MethodGet, "/git/repo1/git-upload-pack", http.StatusNotFound},
		{http.MethodPost, "/git/repo1/git-receive-pack", http.StatusNotFound},
		{http.MethodGet, "/git/repo1/info/refs?service=git-receive-pack", http.StatusForbidden},
		{http.MethodGet, "/git/", http.StatusNotFound},
	}
	for _, tc := range cases {
		w := env.do(tc.method, tc.target)
		if w.Code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.target, w.Code, tc.want)
		}
		if got := w.Header().Get("X-Robots-Tag"); got != GitRobotsTag {
			t.Errorf("%s %s X-Robots-Tag = %q", tc.method, tc.target, got)
		}
	}
	if dirs := cacheDirs(t, env.cache.Root()); len(dirs) != 0 {
		t.Fatalf("non-protocol requests unpacked: %v", dirs)
	}
}

func TestGitUnknownOrIncompleteCaptureDoesNotUnpack(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{})
	storeBareRepoTar(t, env.store, "pend1/git.tar")
	seedGitCapture(t, env.db, "pend1", "pend1/git.tar", "processing")
	for _, target := range []string{"/git/nope1/info/refs?service=git-upload-pack", "/git/pend1/info/refs?service=git-upload-pack"} {
		w := env.do(http.MethodGet, target)
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d", target, w.Code)
		}
		if got := w.Header().Get("X-Robots-Tag"); got != GitRobotsTag {
			t.Fatalf("X-Robots-Tag = %q", got)
		}
	}
	if dirs := cacheDirs(t, env.cache.Root()); len(dirs) != 0 {
		t.Fatalf("unpacked: %v", dirs)
	}
}

func TestGitInfoRefsServesAndSetsRobotsTag(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{})
	storeBareRepoTar(t, env.store, "repo1/git.tar")
	seedGitCapture(t, env.db, "repo1", "repo1/git.tar", "completed")
	w := env.do(http.MethodGet, "/git/repo1/info/refs?service=git-upload-pack")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "refs/heads/main") {
		t.Fatalf("info/refs body missing main: %q", w.Body.String())
	}
	if got := w.Header().Get("X-Robots-Tag"); got != GitRobotsTag {
		t.Fatalf("X-Robots-Tag = %q", got)
	}
}

func TestGitReturns503WhenDiskTooFull(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{
		MinFreeBytes: 10 << 30,
		FreeSpace:    func(string) (int64, bool) { return 5 << 30, true },
	})
	storeBareRepoTar(t, env.store, "repo1/git.tar")
	seedGitCapture(t, env.db, "repo1", "repo1/git.tar", "completed")
	w := env.do(http.MethodGet, "/git/repo1/info/refs?service=git-upload-pack")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d Retry-After=%q", w.Code, w.Header().Get("Retry-After"))
	}
	if dirs := cacheDirs(t, env.cache.Root()); len(dirs) != 0 {
		t.Fatalf("unpacked despite full disk: %v", dirs)
	}
}

func TestGitProtocolPathAllowed(t *testing.T) {
	hex40 := strings.Repeat("a", 40)
	hex64 := strings.Repeat("b", 64)
	allowed := []struct{ method, rest, service string }{
		{"GET", "info/refs", "git-upload-pack"},
		{"GET", "info/refs", ""},
		{"HEAD", "info/refs", ""},
		{"POST", "git-upload-pack", ""},
		{"GET", "HEAD", ""},
		{"GET", "objects/info/packs", ""},
		{"GET", "objects/ab/" + hex40[:38], ""},
		{"GET", "objects/pack/pack-" + hex40 + ".pack", ""},
		{"GET", "objects/pack/pack-" + hex64 + ".idx", ""},
	}
	for _, a := range allowed {
		if !gitProtocolPathAllowed(a.method, a.rest, a.service) {
			t.Errorf("%v should be allowed", a)
		}
	}
	denied := []struct{ method, rest, service string }{
		{"GET", "", ""},
		{"GET", "info/refs", "git-receive-pack"},
		{"POST", "info/refs", "git-upload-pack"},
		{"GET", "git-upload-pack", ""},
		{"POST", "git-receive-pack", ""},
		{"GET", "config", ""},
		{"GET", "description", ""},
		{"GET", "objects/ab/../../config", ""},
		{"GET", "objects/pack/pack-" + hex40 + ".keep", ""},
		{"PUT", "HEAD", ""},
	}
	for _, d := range denied {
		if gitProtocolPathAllowed(d.method, d.rest, d.service) {
			t.Errorf("%v should be denied", d)
		}
	}
}

func TestUnpackGitRejectsPathTraversal(t *testing.T) {
	ms := storage.NewMemoryStorage()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	tw.Write([]byte("x"))
	tw.Close()
	w, _ := ms.Writer("evil")
	w.Write(buf.Bytes())
	w.Close()

	parent := t.TempDir()
	target := filepath.Join(parent, "repo")
	if err := unpackGit("evil", target, ms); err == nil {
		t.Fatal("expected traversal to be rejected")
	}
	if _, err := os.Stat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(err) {
		t.Fatal("tar entry escaped the target directory")
	}
}

func TestRobotsTxtDisallowsGit(t *testing.T) {
	env := newGitTestEnv(t, gitcache.Config{})
	w := env.do(http.MethodGet, "/robots.txt")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("status = %d content-type=%q", w.Code, w.Header().Get("Content-Type"))
	}
	body := w.Body.String()
	if !strings.Contains(body, "User-agent: *\n") || !strings.Contains(body, "Disallow: /git/\n") {
		t.Fatalf("robots.txt = %q", body)
	}
	// Archived pages and downloads must stay crawlable.
	for _, line := range strings.Split(body, "\n") {
		if line == "Disallow: /" || line == "Disallow: /archive/" {
			t.Fatalf("robots.txt blocks archived content: %q", line)
		}
	}
}
