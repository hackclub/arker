package handlers

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"arker/internal/archivers"
	"arker/internal/models"
	"arker/internal/storage"
	"arker/internal/utils"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func profilePictureURL(c *gin.Context, store storage.Storage, shortID string, item *models.ArchiveItem) string {
	if item.Status != "completed" || !objectRetrievable(store, item.ProfilePictureKey) {
		return ""
	}
	return fullPath(c, fmt.Sprintf("avatar/%s/%s", shortID, utils.NormalizeArchiveType(item.Type)))
}

// ServeProfilePicture serves the stored author image for a capture and type.
func ServeProfilePicture(c *gin.Context, store storage.Storage, db *gorm.DB) {
	shortID, archiveType := c.Param("shortid"), c.Param("type")
	if archiveType != utils.ArchiveTypeYtDlp && archiveType != utils.ArchiveTypeGalleryDl {
		c.Status(http.StatusNotFound)
		return
	}
	capture, err := resolveCaptureForMachineEndpoint(db, shortID)
	if err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	var item models.ArchiveItem
	if err := db.Where("capture_id = ? AND type IN ?", capture.ID, utils.ArchiveTypeMatchValues(archiveType)).
		First(&item).Error; err != nil || item.Status != "completed" || item.ProfilePictureKey == "" {
		c.Status(http.StatusNotFound)
		return
	}
	r, err := store.Reader(item.ProfilePictureKey)
	if err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, archivers.MaxProfilePictureSize+1))
	if err != nil || len(data) == 0 || len(data) > archivers.MaxProfilePictureSize {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	contentType := http.DetectContentType(data)
	switch contentType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		c.Status(http.StatusServiceUnavailable)
		return
	}
	c.Header("Content-Type", contentType)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "public, max-age=3600")
	http.ServeContent(c.Writer, c.Request, filepath.Base(item.ProfilePictureKey), time.Time{}, bytes.NewReader(data))
}
