package workers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"gorm.io/gorm"

	"arker/internal/archivers"
	"arker/internal/models"
	"arker/internal/storage"
	"arker/internal/thumbnail"
	"arker/internal/utils"
)

// ArchiveJobArgs represents the payload for an archive job in River.
type ArchiveJobArgs struct {
	CaptureID uint   `json:"capture_id"`
	ShortID   string `json:"short_id"`
	Type      string `json:"type"`
	URL       string `json:"url"`
}

// Kind returns the job kind for River.
func (ArchiveJobArgs) Kind() string { return "archive" }

// ArchiveWorker processes archive jobs using River.
type ArchiveWorker struct {
	river.WorkerDefaults[ArchiveJobArgs]
	storage      storage.Storage
	db           *gorm.DB
	archiversMap map[string]archivers.Archiver
}

// NewArchiveWorker creates a new archive worker.
func NewArchiveWorker(storage storage.Storage, db *gorm.DB, archiversMap map[string]archivers.Archiver) *ArchiveWorker {
	return &ArchiveWorker{
		storage:      storage,
		db:           db,
		archiversMap: archiversMap,
	}
}

// Work processes a single archive job from the queue.
func (w *ArchiveWorker) Work(ctx context.Context, job *river.Job[ArchiveJobArgs]) error {
	args := job.Args
	// Jobs enqueued before the yt-dlp rename carry the old type in their args
	// and must still find their archive item and archiver.
	args.Type = utils.NormalizeArchiveType(args.Type)
	logger := slog.With(
		"worker", "river",
		"job_id", job.ID,
		"attempt", job.Attempt,
		"short_id", args.ShortID,
		"type", args.Type,
	)

	logger.Info("Processing archive job")

	var item models.ArchiveItem
	if err := w.db.Joins("JOIN captures ON archive_items.capture_id = captures.id").
		Where("captures.short_id = ? AND archive_items.type = ?", args.ShortID, args.Type).
		First(&item).Error; err != nil {
		logger.Error("Failed to find archive item", "error", err)
		return fmt.Errorf("archive item not found for short_id %s and type %s: %w", args.ShortID, args.Type, err)
	}

	// Update status to processing and set retry count.
	w.db.Model(&item).Updates(map[string]interface{}{
		"status":      "processing",
		"retry_count": job.Attempt,
	})
	item.RetryCount = job.Attempt

	// Process the job. This function contains its own timeout logic.
	err := processArchiveJob(ctx, args, &item, w.storage, w.db, w.archiversMap)

	if err != nil {
		logger.Error("Job processing failed", "error", err)

		// The video archiver found a slideshow behind a /video/ URL. The post
		// is real and archivable, just not by this archiver: hand the item to
		// gallery-dl and stop retrying — every attempt would say the same.
		if errors.Is(err, archivers.ErrPhotoSlideshow) && utils.ArchiveTypesEqual(args.Type, utils.ArchiveTypeYtDlp) {
			if redirectErr := redirectSlideshowToGallery(ctx, w.db, &item, args, err); redirectErr != nil {
				logger.Error("Failed to hand slideshow to gallery-dl", "error", redirectErr)
				return river.JobCancel(fmt.Errorf("%w; gallery-dl hand-off failed: %v", err, redirectErr))
			}
			logger.Info("Slideshow handed to gallery-dl")
			return river.JobCancel(err)
		}

		// On the final attempt, mark as failed permanently and append a clear message
		if job.Attempt >= job.MaxAttempts {
			_ = w.db.Model(&item).Updates(map[string]interface{}{
				"status":     "failed",
				"updated_at": time.Now(),
			}).Error
			_ = utils.AppendArchiveItemLog(w.db, item.ID, job.Attempt, fmt.Sprintf("\n\nFinal attempt failed after %d tries: %v", job.MaxAttempts, err))
			slog.Error("Archive job permanently failed",
				"short_id", args.ShortID, "type", args.Type,
				"attempts", job.MaxAttempts, "error", err)
		}
		// Let River retry (if any attempts left)
		return err
	}

	logger.Info("Job processing completed successfully")
	return nil
}

// redirectSlideshowToGallery re-types a yt-dlp item as gallery-dl and queues
// the gallery job. The item is re-typed rather than failed-and-replaced so
// the capture holds one media item, as it would had the URL been spelled
// /photo/ from the start: the API's social result and find-or-create's
// reuse both read the capture the same way, and there is no failed video
// row left behind for a retry sweep to re-run.
func redirectSlideshowToGallery(ctx context.Context, db *gorm.DB, item *models.ArchiveItem, args ArchiveJobArgs, cause error) error {
	var existing int64
	if err := db.Model(&models.ArchiveItem{}).
		Where("capture_id = ? AND type = ? AND id <> ?", item.CaptureID, utils.ArchiveTypeGalleryDl, item.ID).
		Count(&existing).Error; err != nil {
		return err
	}
	if existing > 0 {
		// A gallery item already exists (an earlier hand-off or a manual
		// backfill); this video row is then just wrong, not redundant work.
		if err := db.Model(item).Updates(map[string]interface{}{"status": "failed", "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		return utils.AppendArchiveItemLog(db, item.ID, item.RetryCount, fmt.Sprintf("\n\n%v; the capture's gallery-dl item holds the post\n", cause))
	}

	if err := db.Model(item).Updates(map[string]interface{}{
		"type":       utils.ArchiveTypeGalleryDl,
		"status":     "pending",
		"updated_at": time.Now(),
	}).Error; err != nil {
		return err
	}
	_ = utils.AppendArchiveItemLog(db, item.ID, item.RetryCount, fmt.Sprintf("\n\n%v\nRe-typed this item as gallery-dl and queued the gallery capture of %s\n", cause, utils.TikTokPhotoPostURL(args.URL)))

	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return fmt.Errorf("no River client in job context: %w", err)
	}
	_, err = client.Insert(ctx, ArchiveJobArgs{
		ShortID: args.ShortID,
		Type:    utils.ArchiveTypeGalleryDl,
		URL:     args.URL,
	}, &river.InsertOpts{
		MaxAttempts: 3,
		Tags:        []string{"archive", utils.ArchiveTypeGalleryDl, "slideshow"},
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByPeriod: 1 * time.Minute},
	})
	return err
}

// processArchiveJob handles the logic for a single job attempt.
func processArchiveJob(ctx context.Context, jobArgs ArchiveJobArgs, item *models.ArchiveItem, storage storage.Storage, db *gorm.DB, archiversMap map[string]archivers.Archiver) error {
	arch, ok := archiversMap[jobArgs.Type]
	if !ok {
		return fmt.Errorf("unknown archiver %s", jobArgs.Type)
	}

	dbLogWriter := utils.NewDBLogWriterForAttempt(db, item.ID, item.RetryCount)
	defer func() {
		if err := dbLogWriter.Flush(); err != nil {
			slog.Error("Failed to flush archive logs", "short_id", jobArgs.ShortID, "type", jobArgs.Type, "error", err)
		}
	}()

	slog.Info("Starting archive operation",
		"short_id", jobArgs.ShortID,
		"type", jobArgs.Type,
		"url", jobArgs.URL,
		"attempt", item.RetryCount)

	timeout := utils.TimeoutForArchiveJob(ctx, jobArgs.Type, jobArgs.URL, dbLogWriter)
	ctx, cancel := context.WithTimeout(ctx, timeout) // respect River cancellation
	defer cancel()

	// A video already archived for this URL — under any capture sharing its
	// canonical identity — is never downloaded again. The metadata, captions,
	// and poster are refreshed so the new capture stays current, while the
	// media bytes are shared with the earlier stored object. See video_reuse.go.
	if utils.ArchiveTypesEqual(jobArgs.Type, utils.ArchiveTypeYtDlp) {
		if prior := findReusableVideoItem(db, jobArgs.URL, item.ID); prior != nil {
			handled, err := refreshVideoFromStored(ctx, jobArgs, item, prior, arch, storage, db, dbLogWriter)
			if handled {
				return err
			}
		}
	}

	// Archive the content. PWBundle is returned for browser-based archivers.
	// A gallery item on a TikTok /video/ URL is a slideshow the video archiver
	// found; gallery-dl gets the /photo/ spelling.
	fetchURL := utils.MediaFetchURLForType(jobArgs.Type, jobArgs.URL)
	if fetchURL != jobArgs.URL {
		fmt.Fprintf(dbLogWriter, "Fetching %s as %s\n", jobArgs.URL, fetchURL)
	}
	result, err := arch.Archive(ctx, fetchURL, dbLogWriter, db, item.ID)

	// CRITICAL: Always defer bundle cleanup to ensure the browser is closed.
	if result.Bundle != nil {
		defer result.Bundle.Cleanup()
	}

	if err != nil {
		slog.Error("Archive operation failed", "short_id", jobArgs.ShortID, "type", jobArgs.Type, "error", err)
		return err
	}

	// Save the resulting data to storage. The archive bucket forbids
	// overwrites and deletes (bucket lock), so every upload attempt writes a
	// fresh object; the item's storage_key records the key that succeeded.
	nonce := uploadNonce()
	keyBase := fmt.Sprintf("%s/%s-%s", jobArgs.ShortID, jobArgs.Type, nonce)
	key := keyBase + result.Extension
	err = saveArchiveResult(ctx, result, keyBase, storage, db, item, dbLogWriter)
	if err != nil {
		slog.Error("Failed to save archive data", "short_id", jobArgs.ShortID, "type", jobArgs.Type, "error", err)
		fmt.Fprintf(dbLogWriter, "\nFailed to save archive data: %v\n", err)
		return err
	}

	slog.Info("Archive saved successfully",
		"short_id", jobArgs.ShortID,
		"type", jobArgs.Type,
		"storage_key", key)

	// Persist the thumbnail after the archive is already marked completed, and
	// never propagate its error. The archive is the product; the preview is
	// not, and failing an otherwise-good capture over a cosmetic artifact would
	// burn a River attempt and re-run the whole download.
	if result.Thumbnail != nil {
		thumbKey := fmt.Sprintf("%s/%s-%s-thumb%s", jobArgs.ShortID, jobArgs.Type, nonce, thumbnail.FileExtension(result.Thumbnail.Data))
		if err := StoreThumbnail(result.Thumbnail, thumbKey, storage, db, item); err != nil {
			slog.Warn("Failed to save thumbnail", "short_id", jobArgs.ShortID, "type", jobArgs.Type, "error", err)
			fmt.Fprintf(dbLogWriter, "\nWarning: failed to save thumbnail: %v\n", err)
		}
	}

	return nil
}

// saveArchiveResult stores the primary artifact and every sidecar before it
// marks the database item completed. The bucket is append-only, so a failure
// can leave unreachable objects behind, but it can never publish a completed
// item whose required metadata is only partly stored.
func saveArchiveResult(ctx context.Context, result archivers.Result, keyBase string, store storage.Storage, db *gorm.DB, item *models.ArchiveItem, logWriter io.Writer) error {
	key := keyBase + result.Extension
	fileSize, err := writeArchiveData(result.Data, key, store)
	if err != nil {
		return err
	}

	// Extras go down before the normalized metadata, because the metadata
	// records where they landed — and before the item is marked completed, so a
	// completed item never advertises an artifact that is not there.
	// An extra is a bonus, never the product: a caption track that will not
	// store must not fail a video that downloaded perfectly. The track is
	// dropped from the metadata instead, so the archive describes exactly what
	// it holds rather than advertising a file that is not there.
	extraKeys := writeExtraArtifacts(result, keyBase, store)

	metadataKey := ""
	if result.Metadata != nil {
		metadataData := result.Metadata.Data
		if isVideoArtifact(result) {
			metadataData = backfillStoredVideoMetadata(ctx, store, key, metadataData, logWriter)
		}
		metadataData, err := archivers.SetSubtitleStorageKeys(metadataData, extraKeys)
		if err != nil {
			return fmt.Errorf("failed to record extra artifact keys: %w", err)
		}
		metadataKey = keyBase + ".metadata.json"
		if err := writeJSONSidecar(store, metadataKey, metadataData); err != nil {
			return fmt.Errorf("failed to store normalized metadata: %w", err)
		}
	}
	rawMetadataKey := ""
	if result.RawMetadata != nil {
		rawMetadataKey = keyBase + ".raw-metadata.json"
		if err := writeJSONSidecar(store, rawMetadataKey, result.RawMetadata.Data); err != nil {
			return fmt.Errorf("failed to store raw metadata: %w", err)
		}
	}

	updates := map[string]interface{}{
		"status":              "completed",
		"storage_key":         key,
		"extension":           result.Extension,
		"file_size":           fileSize,
		"metadata_key":        metadataKey,
		"raw_metadata_key":    rawMetadataKey,
		"profile_picture_key": storeProfilePicture(result.ProfilePicture, keyBase, store),
	}
	if result.Source != "" {
		updates["source"] = result.Source
	}
	// Only archivers that can speak to completeness write the column, so an
	// mhtml item stays distinguishable from a social capture that genuinely
	// answered "unknown". Normalizing here means an unrecognized value can never
	// be stored as something the API might later read as complete.
	if result.Completeness != "" {
		updates["completeness"] = archivers.NormalizeCompletenessState(result.Completeness)
	}
	return db.Model(item).Updates(updates).Error
}

func isVideoArtifact(result archivers.Result) bool {
	return strings.HasPrefix(strings.ToLower(result.ContentType), "video/") ||
		strings.EqualFold(result.Extension, ".mp4") ||
		strings.EqualFold(result.Extension, ".m4v") ||
		strings.EqualFold(result.Extension, ".mov") ||
		strings.EqualFold(result.Extension, ".webm")
}

// backfillStoredVideoMetadata deliberately reads through Storage after the
// primary artifact write succeeds. Provider records can describe a selected
// pre-remux stream or omit facts entirely; the stored bytes are authoritative
// for intrinsic duration, dimensions, codec, frame rate and bitrate facts.
// Probe failures are only a metadata warning and do not change social
// completeness or fail good media.
func backfillStoredVideoMetadata(ctx context.Context, store storage.Storage, key string, metadataJSON []byte, logWriter io.Writer) []byte {
	// Object-backed storage can let ffprobe seek/range-read the media directly.
	// That avoids streaming an entire multi-gigabyte historical video through
	// the app merely to inspect its header and index. Fall back to Storage.Reader
	// for local/test backends and object hosts ffprobe cannot reach.
	if direct, ok := store.(storage.DirectURLStorage); ok {
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if directURL, err := direct.DirectURL(probeCtx, key, storage.DirectURLOptions{}); err == nil {
			if probe, probeErr := archivers.ProbeVideoFile(probeCtx, directURL); probeErr == nil {
				cancel()
				return applyStoredVideoProbe(metadataJSON, probe, key, logWriter)
			}
		}
		cancel()
	}

	reader, err := store.Reader(key)
	if err != nil {
		logVideoProbeWarning(logWriter, key, fmt.Errorf("open stored artifact: %w", err))
		return metadataJSON
	}
	defer reader.Close()

	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	probe, err := archivers.ProbeVideo(probeCtx, reader)
	if err != nil {
		logVideoProbeWarning(logWriter, key, err)
		return metadataJSON
	}
	return applyStoredVideoProbe(metadataJSON, probe, key, logWriter)
}

func applyStoredVideoProbe(metadataJSON []byte, probe archivers.VideoProbe, key string, logWriter io.Writer) []byte {
	backfilled, err := archivers.BackfillVideoMetadata(metadataJSON, probe)
	if err != nil {
		logVideoProbeWarning(logWriter, key, err)
		return metadataJSON
	}
	return backfilled
}

func logVideoProbeWarning(logWriter io.Writer, key string, err error) {
	slog.Warn("Could not probe stored video metadata", "storage_key", key, "error", err)
	if logWriter != nil {
		fmt.Fprintf(logWriter, "\nWarning: could not probe stored video metadata: %v\n", err)
	}
}

// writeExtraArtifacts stores the result's extras under keyBase and returns
// the keys that actually made it into storage, keyed by name suffix. A failed
// extra is logged and skipped, never fatal.
func writeExtraArtifacts(result archivers.Result, keyBase string, store storage.Storage) map[string]string {
	extraKeys := make(map[string]string, len(result.Extras))
	for _, extra := range result.Extras {
		if extra.NameSuffix == "" || len(extra.Data) == 0 {
			continue
		}
		extraKey := keyBase + extra.NameSuffix
		if err := writeExtraArtifact(store, extraKey, extra.Data); err != nil {
			slog.Warn("Failed to store extra archive artifact",
				"key", extraKey, "suffix", extra.NameSuffix, "error", err)
			continue
		}
		extraKeys[extra.NameSuffix] = extraKey
	}
	return extraKeys
}

func writeExtraArtifact(store storage.Storage, key string, data []byte) error {
	w, err := store.Writer(key)
	if err != nil {
		return err
	}
	_, writeErr := io.Copy(w, bytes.NewReader(data))
	if closeErr := w.Close(); closeErr != nil && writeErr == nil {
		writeErr = closeErr
	}
	return writeErr
}

func storeProfilePicture(picture *archivers.ProfilePicture, keyBase string, store storage.Storage) string {
	if picture == nil {
		return ""
	}
	key := keyBase + "-profile" + picture.Extension
	if err := writeExtraArtifact(store, key, picture.Data); err != nil {
		slog.Warn("Failed to store author profile picture", "key", key, "error", err)
		return ""
	}
	return key
}

func writeJSONSidecar(store storage.Storage, key string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("sidecar is empty")
	}
	if !json.Valid(data) {
		return fmt.Errorf("sidecar is not valid JSON")
	}
	w, err := store.Writer(key)
	if err != nil {
		return err
	}
	_, writeErr := io.Copy(w, bytes.NewReader(data))
	if closeErr := w.Close(); closeErr != nil && writeErr == nil {
		writeErr = closeErr
	}
	return writeErr
}

// StoreThumbnail writes an encoded thumbnail to storage and points the archive
// item at it.
//
// Like archive artifacts, thumbnail keys carry an upload nonce: the bucket
// forbids overwrites and deletes, so regenerating a thumbnail means writing a
// new object and repointing the row, never replacing bytes in place.
func StoreThumbnail(thumb *archivers.Thumbnail, key string, store storage.Storage, db *gorm.DB, item *models.ArchiveItem) error {
	if thumb == nil || len(thumb.Data) == 0 {
		return fmt.Errorf("thumbnail is empty")
	}

	w, err := store.Writer(key)
	if err != nil {
		return fmt.Errorf("failed to get thumbnail writer: %w", err)
	}
	_, copyErr := w.Write(thumb.Data)
	if closeErr := w.Close(); closeErr != nil && copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return fmt.Errorf("failed writing thumbnail: %w", copyErr)
	}

	kind := thumb.Kind
	if kind == "" && item != nil {
		switch utils.NormalizeArchiveType(item.Type) {
		case utils.ArchiveTypeGalleryDl, utils.ArchiveTypeYtDlp:
			kind = models.ThumbnailKindSocialPreview
		case utils.ArchiveTypeScreenshot:
			kind = models.ThumbnailKindPagePreview
		}
	}

	return db.Model(item).Updates(map[string]interface{}{
		"thumbnail_key":    key,
		"thumbnail_width":  thumb.Width,
		"thumbnail_height": thumb.Height,
		"thumbnail_status": models.ThumbnailStatusReady,
		"thumbnail_kind":   kind,
	}).Error
}

// uploadNonce returns a short random suffix for storage keys so retries never
// overwrite an existing (locked) object.
func uploadNonce() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// saveArchiveData handles writing archive data to storage and updating the database.
func saveArchiveData(data io.Reader, key, ext, source string, storage storage.Storage, db *gorm.DB, item *models.ArchiveItem) error {
	fileSize, err := writeArchiveData(data, key, storage)
	if err != nil {
		return err
	}

	// Mark as completed and store final metadata.
	updates := map[string]interface{}{
		"status":      "completed",
		"storage_key": key,
		"extension":   ext,
		"file_size":   fileSize,
	}
	// Source is only written when the archiver declared one (the Apify
	// fallback does); native archivers leave the column at its default.
	if source != "" {
		updates["source"] = source
	}
	return db.Model(item).Updates(updates).Error
}

func writeArchiveData(data io.Reader, key string, storage storage.Storage) (int64, error) {
	if data == nil {
		return 0, fmt.Errorf("archive data is nil")
	}
	// Archivers hand back readers backed by a live process or a goroutine
	// writing into an io.Pipe, and closing is what releases them. Every return
	// path below must close, including the early one when Writer fails: an
	// unclosed pipe leaves that goroutine blocked on Write forever, holding its
	// temp directory (a whole gallery-dl download) for the life of the process.
	closed := false
	closeData := func() error {
		if closed {
			return nil
		}
		closed = true
		if c, ok := data.(io.Closer); ok {
			return c.Close()
		}
		return nil
	}
	defer closeData()

	w, err := storage.Writer(key)
	if err != nil {
		return 0, fmt.Errorf("failed to get storage writer: %w", err)
	}

	_, copyErr := io.Copy(w, data)

	// For archivers that return a process (like yt-dlp), we must close the reader to wait for the process to exit.
	if closeErr := closeData(); closeErr != nil && copyErr == nil {
		copyErr = closeErr // Prioritize the close error if copy was successful.
	}

	if closeErr := w.Close(); closeErr != nil && copyErr == nil {
		copyErr = closeErr // Prioritize writer close error.
	}

	if copyErr != nil {
		return 0, fmt.Errorf("failed during data copy/close: %w", copyErr)
	}

	fileSize, err := storage.Size(key)
	if err != nil {
		log.Printf("Warning: Could not get file size for %s: %v", key, err)
		fileSize = 0
	}
	return fileSize, nil
}
