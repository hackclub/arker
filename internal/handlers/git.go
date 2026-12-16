package handlers

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"arker/internal/gitcache"
	"arker/internal/models"
	"arker/internal/storage"
)

// GitRobotsTag is sent on every /git/ response. Clone URLs are for git
// clients, not search engines: each one makes the server unpack a whole
// repository onto disk (see internal/gitcache).
const GitRobotsTag = "noindex, nofollow"

var (
	looseObjectPath = regexp.MustCompile(`^objects/[0-9a-f]{2}/([0-9a-f]{38}|[0-9a-f]{62})$`)
	packFilePath    = regexp.MustCompile(`^objects/pack/pack-([0-9a-f]{40}|[0-9a-f]{64})\.(pack|idx)$`)
)

// gitProtocolPathAllowed reports whether rest (the path after
// /git/<shortid>/) is a request a read-only git client makes. Only these
// requests unpack a repository; anything else (a browser or crawler opening
// the bare clone link) is answered without touching the disk.
func gitProtocolPathAllowed(method, rest, service string) bool {
	switch rest {
	case "info/refs":
		return (method == http.MethodGet || method == http.MethodHead) &&
			(service == "" || service == "git-upload-pack")
	case "git-upload-pack":
		return method == http.MethodPost
	case "HEAD", "objects/info/packs", "objects/info/alternates", "objects/info/http-alternates":
		return method == http.MethodGet || method == http.MethodHead
	}
	if looseObjectPath.MatchString(rest) || packFilePath.MatchString(rest) {
		return method == http.MethodGet || method == http.MethodHead
	}
	return false
}

// GitHandler serves archived repositories over Git's HTTP protocol
// (read-only) from unpacked copies kept in cache.
func GitHandler(c *gin.Context, store storage.Storage, db *gorm.DB, cache *gitcache.Cache) {
	c.Header("X-Robots-Tag", GitRobotsTag)

	path := c.Param("path") // e.g., /hc139d/info/refs?service=git-upload-pack
	if len(path) < 2 {
		c.Status(http.StatusNotFound)
		return
	}
	parts := strings.SplitN(path[1:], "/", 2)
	shortID := parts[0]
	rest := ""
	if len(parts) == 2 {
		rest = parts[1]
	}
	if shortID == "" {
		c.Status(http.StatusNotFound)
		return
	}

	// The bare clone link (what a browser or crawler opens) is not a git
	// protocol request. Send people to the capture page instead of unpacking.
	if rest == "" {
		c.Redirect(http.StatusFound, "/"+shortID)
		return
	}
	if !gitProtocolPathAllowed(c.Request.Method, rest, c.Query("service")) {
		if rest == "info/refs" && c.Query("service") == "git-receive-pack" {
			c.String(http.StatusForbidden, "archived repositories are read-only\n")
			return
		}
		c.Status(http.StatusNotFound)
		return
	}

	// Alias captures redirect to the canonical clone URL; git clients follow
	// the redirect on the initial info/refs request and rebase from there.
	if redirectIfAlias(c, db, shortID) {
		return
	}
	var capture models.Capture
	if db.Where("short_id = ?", shortID).First(&capture).Error != nil {
		c.Status(http.StatusNotFound)
		return
	}
	var item models.ArchiveItem
	if db.Where("capture_id = ? AND type = ?", capture.ID, "git").First(&item).Error != nil {
		c.Status(http.StatusNotFound)
		return
	}
	if item.Status != "completed" || item.StorageKey == "" {
		c.Status(http.StatusNotFound)
		return
	}

	// The stored tar's size approximates the unpacked size; reserving it
	// lets the cache make room before unpacking.
	expected, err := store.Size(item.StorageKey)
	if err != nil {
		expected = 0
	}
	handle, err := cache.Acquire(c.Request.Context(), shortID, expected, func(dir string) error {
		return unpackGit(item.StorageKey, dir, store)
	})
	if err != nil {
		if errors.Is(err, gitcache.ErrInsufficientSpace) {
			c.Header("Retry-After", "300")
			c.String(http.StatusServiceUnavailable, "server is low on disk space; try again later\n")
			return
		}
		if c.Request.Context().Err() != nil {
			return // client went away
		}
		slog.Error("Git cache unpack failed", "short_id", shortID, "error", err)
		c.Status(http.StatusInternalServerError)
		return
	}
	defer handle.Release()

	env := append(os.Environ(),
		"GIT_PROJECT_ROOT="+cache.Root(),
		"GIT_HTTP_EXPORT_ALL=true",
		"PATH_INFO="+path,
		"QUERY_STRING="+c.Request.URL.RawQuery,
		"REQUEST_METHOD="+c.Request.Method,
		"CONTENT_TYPE="+c.GetHeader("Content-Type"),
	)
	h := &cgi.Handler{
		Path: gitBinary(),
		Args: []string{"http-backend"},
		Env:  env,
	}
	h.ServeHTTP(c.Writer, c.Request)
}

func gitBinary() string {
	if p, err := exec.LookPath("git"); err == nil {
		return p
	}
	return "/usr/bin/git"
}

func unpackGit(key string, targetDir string, storage storage.Storage) (err error) {
	r, err := storage.Reader(key)
	if err != nil {
		return err
	}
	defer r.Close()
	tr := tar.NewReader(r)
	if err = os.MkdirAll(targetDir, 0755); err != nil {
		return err
	}
	// If unpacking fails partway, remove the partial directory so a later
	// request re-unpacks instead of serving a corrupt repo.
	defer func() {
		if err != nil {
			os.RemoveAll(targetDir)
		}
	}()
	root := filepath.Clean(targetDir) + string(os.PathSeparator)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		tpath := filepath.Join(targetDir, hdr.Name)
		if !strings.HasPrefix(tpath+string(os.PathSeparator), root) {
			return fmt.Errorf("tar entry %q escapes the repository directory", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(tpath, os.FileMode(hdr.Mode)); err != nil {
				return err
			}
		case tar.TypeReg:
			if err = os.MkdirAll(filepath.Dir(tpath), 0755); err != nil {
				return err
			}
			f, err := os.OpenFile(tpath, os.O_CREATE|os.O_RDWR, os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err = io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			f.Close()
		}
	}
	return nil
}
