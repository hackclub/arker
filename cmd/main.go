package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/joho/godotenv"
	"github.com/kelseyhightower/envconfig"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"arker/internal/accesslog"
	"arker/internal/apify"
	"arker/internal/archivers"
	"arker/internal/gitcache"
	"arker/internal/handlers"
	"arker/internal/models"
	"arker/internal/monitoring"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"riverqueue.com/riverui"

	"arker/internal/storage"
	"arker/internal/utils"
	"arker/internal/workers"
)

type Config struct {
	DBURL          string `envconfig:"DB_URL" default:"host=localhost user=user password=pass dbname=arker port=5432 sslmode=disable"`
	StoragePath    string `envconfig:"STORAGE_PATH" default:"./storage"`
	CachePath      string `envconfig:"CACHE_PATH" default:"./cache"`
	MaxWorkers     int    `envconfig:"MAX_WORKERS" default:"5"`
	Port           string `envconfig:"PORT" default:"8080"`
	GinMode        string `envconfig:"GIN_MODE" default:"release"`
	TrustedProxies string `envconfig:"TRUSTED_PROXIES" default:"127.0.0.1,::1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"`
	SessionSecret  string `envconfig:"SESSION_SECRET"`
	AdminUsername  string `envconfig:"ADMIN_USERNAME" default:"admin"`
	AdminPassword  string `envconfig:"ADMIN_PASSWORD" default:"admin"`
	LoginText      string `envconfig:"LOGIN_TEXT"`

	// S3 Configuration
	StorageType      string `envconfig:"STORAGE_TYPE" default:"filesystem"` // "filesystem" or "s3"
	S3Endpoint       string `envconfig:"S3_ENDPOINT"`                       // For S3-compatible services
	S3Region         string `envconfig:"S3_REGION" default:"us-east-1"`
	S3AccessKeyID    string `envconfig:"S3_ACCESS_KEY_ID"`
	S3SecretKey      string `envconfig:"S3_SECRET_ACCESS_KEY"`
	S3Bucket         string `envconfig:"S3_BUCKET"`
	S3Prefix         string `envconfig:"S3_PREFIX"`                           // Optional prefix for all keys
	S3ForcePathStyle bool   `envconfig:"S3_FORCE_PATH_STYLE" default:"false"` // Required for MinIO
	S3TempDir        string `envconfig:"S3_TEMP_DIR" default:"/tmp"`          // Temp directory for upload buffering
	S3PublicBaseURL  string `envconfig:"S3_PUBLIC_BASE_URL"`                  // Optional public bucket/CDN base URL

	// S3DirectURLExpiration controls presigned archive download URL lifetime.
	S3DirectURLExpiration time.Duration `envconfig:"S3_DIRECT_URL_EXPIRATION" default:"12h"`

	// Itch.io Configuration
	ItchAPIKey string `envconfig:"ITCH_API_KEY"`
	ItchDlPath string `envconfig:"ITCH_DL_PATH" default:"itch-dl"`

	// Media tool authentication: Instagram (and some other sites) refuse media
	// requests from logged-out clients, so captures need session cookies. The
	// same jar and proxy serve both yt-dlp and gallery-dl; the env vars keep
	// their YTDLP_ names for compatibility with existing deployments.
	YtDlpCookiesFile string `envconfig:"YTDLP_COOKIES_FILE"` // Path to a Netscape-format cookies.txt
	YtDlpCookiesB64  string `envconfig:"YTDLP_COOKIES_B64"`  // Base64-encoded cookies.txt content (used when no file path is set)
	YtDlpProxy       string `envconfig:"YTDLP_PROXY"`        // Optional proxy (e.g. residential); Instagram throttles datacenter IPs
	YtDlpImpersonate string `envconfig:"YTDLP_IMPERSONATE"`  // Optional yt-dlp --impersonate target (Docker defaults to chrome)
	// SubtitleLangs overrides which caption tracks are fetched. Empty computes
	// the default per video: its own language plus English. Passed to yt-dlp's
	// --sub-langs verbatim, so "all,-live_chat" hoards every translation.
	SubtitleLangs string `envconfig:"ARKER_SUB_LANGS"`

	// gallery-dl Configuration (photo posts and mixed photo/video carousels)
	GalleryDlUserAgent    string `envconfig:"GALLERYDL_USER_AGENT"`    // Optional UA override; empty keeps gallery-dl's per-site defaults
	GalleryDlSleepRequest string `envconfig:"GALLERYDL_SLEEP_REQUEST"` // Optional inter-request delay ("1", "0.5-1.5"); empty keeps per-site defaults

	// Apify fallback for social media (Instagram, TikTok, YouTube, Facebook,
	// Reddit, X, Pinterest). An empty token disables the fallback entirely.
	ApifyAPIToken      string        `envconfig:"APIFY_API_TOKEN"`
	ApifyRunTimeout    time.Duration `envconfig:"APIFY_RUN_TIMEOUT" default:"10m"`      // bound on one actor run; overrunning runs are aborted
	ApifyMaxRunCostUSD float64       `envconfig:"APIFY_MAX_RUN_COST_USD" default:"0.5"` // per-run spend that triggers a loud warning

	// Git clone cache (unpacked repositories under CACHE_PATH served by
	// /git/). Unbounded, unpacked copies can fill the server's disk. Sizes
	// accept units ("20GiB", "500MB"); 0 disables a limit.
	GitCacheMaxSize              string        `envconfig:"GIT_CACHE_MAX_SIZE" default:"20GiB"`           // total size of unpacked copies
	GitCacheMinFree              string        `envconfig:"GIT_CACHE_MIN_FREE" default:"10GiB"`           // free disk space to always leave
	GitCacheMaxIdle              time.Duration `envconfig:"GIT_CACHE_MAX_IDLE" default:"24h"`             // delete copies unused this long
	GitCacheMaxConcurrentUnpacks int           `envconfig:"GIT_CACHE_MAX_CONCURRENT_UNPACKS" default:"4"` // parallel unpacks
	GitCacheSweepInterval        time.Duration `envconfig:"GIT_CACHE_SWEEP_INTERVAL" default:"5m"`        // how often limits are re-checked
}

// gitCacheConfig converts the environment into gitcache limits.
func gitCacheConfig(cfg Config) (gitcache.Config, error) {
	maxBytes, err := gitcache.ParseByteSize(cfg.GitCacheMaxSize)
	if err != nil {
		return gitcache.Config{}, fmt.Errorf("GIT_CACHE_MAX_SIZE: %w", err)
	}
	minFree, err := gitcache.ParseByteSize(cfg.GitCacheMinFree)
	if err != nil {
		return gitcache.Config{}, fmt.Errorf("GIT_CACHE_MIN_FREE: %w", err)
	}
	return gitcache.Config{
		Root:                 cfg.CachePath,
		MaxBytes:             maxBytes,
		MinFreeBytes:         minFree,
		MaxIdle:              cfg.GitCacheMaxIdle,
		MaxConcurrentUnpacks: cfg.GitCacheMaxConcurrentUnpacks,
	}, nil
}

// CustomErrorHandler implements the River ErrorHandler interface and updates archive items.
type CustomErrorHandler struct {
	db *gorm.DB
}

func (h *CustomErrorHandler) HandleError(ctx context.Context, job *rivertype.JobRow, err error) *river.ErrorHandlerResult {
	slog.Error("Job error", "job_id", job.ID, "kind", job.Kind, "attempt", job.Attempt, "max_attempts", job.MaxAttempts, "error", err)

	// Only mark archive item as failed on the final attempt to avoid premature failures.
	if job.Kind == (workers.ArchiveJobArgs{}).Kind() && job.Attempt >= job.MaxAttempts {
		h.markArchiveItemAsFailed(job, fmt.Sprintf("River job errored on final attempt (%d/%d): %v", job.Attempt, job.MaxAttempts, err))
	}
	return nil // Let River manage retries normally
}

func (h *CustomErrorHandler) HandlePanic(ctx context.Context, job *rivertype.JobRow, panicErr any, trace string) *river.ErrorHandlerResult {
	slog.Error("Job panicked", "job_id", job.ID, "kind", job.Kind, "attempt", job.Attempt, "max_attempts", job.MaxAttempts, "panic", panicErr, "trace", trace)

	// Same policy: only flip to failed on final attempt
	if job.Kind == (workers.ArchiveJobArgs{}).Kind() && job.Attempt >= job.MaxAttempts {
		h.markArchiveItemAsFailed(job, fmt.Sprintf("River job panicked on final attempt (%d/%d): %v", job.Attempt, job.MaxAttempts, panicErr))
	}
	return nil
}

func (h *CustomErrorHandler) markArchiveItemAsFailed(job *rivertype.JobRow, reason string) {
	// Parse archive job args safely
	var args workers.ArchiveJobArgs
	if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
		slog.Error("Failed to parse job args for archive failure update", "job_id", job.ID, "error", err)
		return
	}
	if args.ShortID == "" || args.Type == "" {
		slog.Error("Invalid archive job args for failure update", "job_id", job.ID, "args", args)
		return
	}

	var item models.ArchiveItem
	if err := h.db.Joins("JOIN captures ON archive_items.capture_id = captures.id").
		Where("captures.short_id = ? AND archive_items.type = ? AND archive_items.status IN ('pending','processing')", args.ShortID, args.Type).
		First(&item).Error; err != nil {
		if err != gorm.ErrRecordNotFound {
			slog.Error("Failed to find archive item after job discard", "short_id", args.ShortID, "type", args.Type, "error", err)
		}
		return
	}

	// Update archive item: only touch items still pending/processing
	msg := fmt.Sprintf("River job discarded after %d attempts at %s: %s", job.MaxAttempts, time.Now().Format(time.RFC3339), reason)
	result := h.db.Model(&models.ArchiveItem{}).
		Where("id = ? AND status IN ('pending','processing')", item.ID).
		Updates(map[string]interface{}{
			"status":     "failed",
			"updated_at": time.Now(),
		})

	if result.Error != nil {
		slog.Error("Failed to update archive item after job discard", "short_id", args.ShortID, "type", args.Type, "error", result.Error)
		return
	}
	if result.RowsAffected > 0 {
		if err := utils.AppendArchiveItemLog(h.db, item.ID, job.Attempt, "\n\n"+msg); err != nil {
			slog.Error("Failed to append archive item failure log", "short_id", args.ShortID, "type", args.Type, "error", err)
		}
		slog.Info("Marked archive item as failed due to final River job failure", "short_id", args.ShortID, "type", args.Type)
	}
}

func generateRandomSecret() string {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		log.Fatalf("Failed to generate random session secret: %v", err)
	}
	return hex.EncodeToString(bytes)
}

// getOrCreateConfigValue retrieves a config value from database or creates it with a default
func getOrCreateConfigValue(db *gorm.DB, key string, defaultValue string) (string, error) {
	return utils.GetOrCreateConfigValue(db, key, defaultValue)
}

// migrateLegacyArchiveTypes rewrites rows still carrying a retired type name
// ("youtube" -> "yt-dlp"). Requests and jobs using the old name are normalized
// on the way in, so this only has to run once; it is idempotent and a no-op on
// every boot after the first.
//
// archive_items and queued river_job arguments must move together, in one
// transaction. The cleanup worker pairs an item with its job by comparing
// archive_items.type to river_job.args->>'type'; if only the items were
// renamed, every in-flight item would look orphaned and get force-failed while
// its job was still queued and about to succeed.
func migrateLegacyArchiveTypes(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for legacy, canonical := range utils.LegacyArchiveTypeAliases() {
			// UpdateColumn, not Update: rewriting updated_at on every historical
			// row would corrupt "last updated" ordering and shift the cleanup
			// worker's staleness window. Unscoped so soft-deleted rows are
			// renamed too and cannot resurface under an unreachable type.
			result := tx.Unscoped().Model(&models.ArchiveItem{}).
				Where("type = ?", legacy).
				UpdateColumn("type", canonical)
			if result.Error != nil {
				return fmt.Errorf("rename archive type %q to %q: %w", legacy, canonical, result.Error)
			}
			itemsRenamed := result.RowsAffected

			jobResult := tx.Exec(`
				UPDATE river_job
				SET args = jsonb_set(args::jsonb, '{type}', to_jsonb(?::text))
				WHERE args->>'type' = ?
				  AND state IN ('available', 'running', 'retryable', 'scheduled', 'pending')
			`, canonical, legacy)
			if jobResult.Error != nil {
				return fmt.Errorf("rename queued job type %q to %q: %w", legacy, canonical, jobResult.Error)
			}

			if itemsRenamed > 0 || jobResult.RowsAffected > 0 {
				slog.Info("Renamed legacy archive type",
					"from", legacy, "to", canonical,
					"items", itemsRenamed, "queued_jobs", jobResult.RowsAffected)
			}
		}
		return nil
	})
}

// ensureCanonicalURLSchema creates archived_urls.canonical_url and its index
// explicitly, instead of trusting AutoMigrate to have done it.
//
// This is not belt-and-braces. With this repo's gorm.io/driver/postgres + pgx
// pairing, AutoMigrate fails with "insufficient arguments" against any table
// that already exists — it dies probing column types with
// `SELECT * FROM "archived_urls" LIMIT 1`, before it would emit any ALTER. That
// is why startup logs "Continuing startup despite AutoMigrate error" and keeps
// going. A fresh database is unaffected (table creation works), so the failure
// only shows up where it matters most: an existing production database.
//
// Without this, canonical_url would never appear in production, and every
// find-or-create lookup would then reference a column that does not exist and
// fail the request outright. It is the same explicit-DDL approach already used
// below for the archive_items status/created_at index.
//
// Both statements are additive and idempotent. ADD COLUMN with no default is a
// catalog-only change in PostgreSQL 11+, so it does not rewrite the table and
// does not depend on row count. The index build takes a brief ACCESS EXCLUSIVE
// lock, which on a table of this size is milliseconds and happens before the
// server accepts traffic.
func ensureCanonicalURLSchema(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		// Other dialects only appear in tests, where AutoMigrate builds the
		// table from the model and the column is already present.
		return nil
	}
	if err := db.Exec(`ALTER TABLE archived_urls ADD COLUMN IF NOT EXISTS canonical_url text`).Error; err != nil {
		return fmt.Errorf("add archived_urls.canonical_url: %w", err)
	}
	// Not UNIQUE: several spellings of one post share an identity by design.
	if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_archived_urls_canonical_url ON archived_urls (canonical_url)`).Error; err != nil {
		return fmt.Errorf("index archived_urls.canonical_url: %w", err)
	}
	return nil
}

// ensureThumbnailKindSchema adds the source marker used by the social
// thumbnail backfill. AutoMigrate cannot alter existing production tables with
// this repo's current GORM/pgx pairing (see ensureCanonicalURLSchema), so the
// additive column and index must be explicit and idempotent.
func ensureThumbnailKindSchema(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	if err := db.Exec(`ALTER TABLE archive_items ADD COLUMN IF NOT EXISTS thumbnail_kind text`).Error; err != nil {
		return fmt.Errorf("add archive_items.thumbnail_kind: %w", err)
	}
	if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_archive_items_thumbnail_kind ON archive_items (thumbnail_kind)`).Error; err != nil {
		return fmt.Errorf("index archive_items.thumbnail_kind: %w", err)
	}
	return nil
}

// Use explicit DDL for legacy PostgreSQL tables, as with thumbnail_kind.
func ensureProfilePictureSchema(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`ALTER TABLE archive_items ADD COLUMN IF NOT EXISTS profile_picture_key text`).Error
}

// ensureApifyCostSchema is explicit because AutoMigrate cannot alter existing
// production tables with the current GORM/pgx pairing (see above).
func ensureApifyCostSchema(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}
	return db.Exec(`ALTER TABLE fallback_usages ADD COLUMN IF NOT EXISTS cost_reconciled_at timestamptz`).Error
}

// canonicalURLBackfillBatch bounds how many rows one transaction rewrites.
// Small enough that no statement holds row locks on a meaningful slice of the
// table, large enough that 50k rows is 50 round trips rather than 50k.
const canonicalURLBackfillBatch = 1000

// backfillCanonicalURLs fills archived_urls.canonical_url for rows created
// before the column existed. New rows get their canonical identity at insert
// time, so this converges and is a no-op on every boot after the first.
//
// Three properties make it safe to run unattended against production:
//
//   - Idempotent. It only ever selects rows whose canonical_url is still unset,
//     and re-running after a partial pass resumes where it stopped. A row is
//     never rewritten twice, and canonicalization is itself idempotent.
//   - Additive. It writes one new column and reads Original; nothing existing is
//     modified, and no row is merged or deleted. Several rows may end up sharing
//     one canonical_url — that is expected, which is why the column is indexed
//     rather than unique, and why find-or-create gathers candidates across every
//     row sharing an identity.
//   - Bounded. Batches are keyed off an ascending id cursor, so memory is
//     O(batch) regardless of table size, and each transaction is short. The id
//     cursor (not just the IS NULL filter) is what guarantees termination for a
//     row whose canonical value is the empty string.
//
// UpdateColumn, not Update: bumping updated_at across the whole table would
// rewrite history that operators read as "when did this URL last change".
func backfillCanonicalURLs(db *gorm.DB) error {
	start := time.Now()
	var lastID uint
	total := 0
	for {
		var rows []models.ArchivedURL
		if err := db.Where("(canonical_url IS NULL OR canonical_url = '') AND id > ?", lastID).
			Order("id").Limit(canonicalURLBackfillBatch).Find(&rows).Error; err != nil {
			return fmt.Errorf("select archived_urls to backfill: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			for _, row := range rows {
				canonical := utils.CanonicalizeArchiveURL(row.Original)
				if err := tx.Model(&models.ArchivedURL{}).Where("id = ?", row.ID).
					UpdateColumn("canonical_url", canonical).Error; err != nil {
					return fmt.Errorf("set canonical_url for archived_url %d: %w", row.ID, err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
		lastID = rows[len(rows)-1].ID
		total += len(rows)
	}
	if total > 0 {
		slog.Info("Backfilled canonical URLs", "rows", total, "duration", time.Since(start))
	}
	return nil
}

func populateFileSizes(db *gorm.DB, storage storage.Storage) {
	var items []models.ArchiveItem
	// Find completed archive items that don't have file size set
	db.Where("status = ? AND (file_size = 0 OR file_size IS NULL) AND storage_key != ''", "completed").Find(&items)

	if len(items) == 0 {
		return
	}

	log.Printf("Populating file sizes for %d existing archives...", len(items))
	updated := 0

	for _, item := range items {
		if item.StorageKey == "" {
			continue
		}

		size, err := storage.Size(item.StorageKey)
		if err != nil {
			log.Printf("Warning: Could not get size for %s: %v", item.StorageKey, err)
			continue
		}

		if size > 0 {
			db.Model(&item).Update("file_size", size)
			updated++
		}
	}

	if updated > 0 {
		log.Printf("Updated file sizes for %d archives", updated)
	}
}

func normalizeGinMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case gin.DebugMode:
		return gin.DebugMode
	case gin.TestMode:
		return gin.TestMode
	default:
		return gin.ReleaseMode
	}
}

func parseTrustedProxies(value string) []string {
	parts := strings.Split(value, ",")
	proxies := make([]string, 0, len(parts))
	for _, part := range parts {
		proxy := strings.TrimSpace(part)
		if proxy != "" {
			proxies = append(proxies, proxy)
		}
	}
	return proxies
}

func main() {
	// Initialize structured logging
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level:     slog.LevelInfo,
		AddSource: false,
	})))

	// Load .env file if it exists
	if err := godotenv.Load(); err != nil {
		// .env file is optional, so we don't fail if it doesn't exist
		slog.Debug("No .env file found or error loading .env file", "error", err)
	} else {
		slog.Info("Loaded .env file")
	}

	var cfg Config
	err := envconfig.Process("", &cfg)
	if err != nil {
		slog.Error("Failed to process environment variables", "error", err)
		log.Fatalf("Failed to process config: %v", err)
	}

	gin.SetMode(normalizeGinMode(cfg.GinMode))

	slog.Info("Starting Arker archive server",
		"max_workers", cfg.MaxWorkers,
		"storage_path", cfg.StoragePath,
		"cache_path", cfg.CachePath)

	// Note: Session secret is now handled after database connection

	// Create shared pgx pool for both River and GORM
	pgxConfig, err := pgxpool.ParseConfig(cfg.DBURL)
	if err != nil {
		log.Fatalf("Failed to parse database URL: %v", err)
	}
	dbPool, err := pgxpool.NewWithConfig(context.Background(), pgxConfig)
	if err != nil {
		log.Fatalf("Failed to create database pool: %v", err)
	}
	defer dbPool.Close()

	// Create GORM DB using the shared pgx pool
	sqlDB := stdlib.OpenDBFromPool(dbPool)
	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn: sqlDB,
	}), &gorm.Config{PrepareStmt: true})
	if err != nil {
		log.Fatalf("Failed to initialize GORM with shared pool: %v", err)
	}

	// Auto-migrate database models.
	if err := db.AutoMigrate(&models.User{}, &models.APIKey{}, &models.ArchivedURL{}, &models.Capture{}, &models.ArchiveItem{}, &models.ArchiveItemLog{}, &models.Config{}, &models.FallbackUsage{}); err != nil {
		slog.Error("AutoMigrate failed with detailed error", "error", err, "error_type", fmt.Sprintf("%T", err), "error_string", err.Error())
		slog.Info("Continuing startup despite AutoMigrate error")
	}
	// Composite index for the queue-position and status-count queries that run on
	// every archive page view / dashboard load. CreatedAt is embedded in
	// gorm.Model, so this is expressed as raw SQL rather than a struct tag.
	if err := db.Exec("CREATE INDEX IF NOT EXISTS idx_archive_items_status_created_at ON archive_items (status, created_at)").Error; err != nil {
		slog.Error("Failed to create archive_items status/created_at index", "error", err)
	}
	if err := utils.MigrateBrightDataUsage(db); err != nil {
		slog.Error("Failed to carry Bright Data usage history into fallback_usages", "error", err)
	}
	if err := ensureApifyCostSchema(db); err != nil {
		log.Fatalf("Apify billing schema migration failed: %v", err)
	}
	// Explicit DDL, not AutoMigrate: AutoMigrate cannot add a column to a table
	// that already exists with these driver versions, and it fails silently.
	// See EnsureCompletenessSchema.
	if err := utils.EnsureCompletenessSchema(db); err != nil {
		slog.Error("Completeness column migration failed", "error", err)
	}
	if err := ensureThumbnailKindSchema(db); err != nil {
		slog.Error("Thumbnail kind schema configuration failed", "error", err)
	}
	if err := ensureProfilePictureSchema(db); err != nil {
		slog.Error("Profile picture schema configuration failed", "error", err)
	}
	if err := utils.ConfigureArchiveItemLogSchema(db); err != nil {
		slog.Error("Archive log schema configuration failed", "error", err)
	} else if err := utils.BackfillLegacyArchiveItemLogs(db); err != nil {
		slog.Error("Legacy archive log backfill failed", "error", err)
	} else {
		slog.Info("Archive log schema and legacy backfill completed successfully")
	}
	if err := ensureCanonicalURLSchema(db); err != nil {
		slog.Error("Canonical URL schema configuration failed", "error", err)
	} else if err := backfillCanonicalURLs(db); err != nil {
		// Not fatal: find-or-create still matches un-backfilled rows on
		// original, which is exactly its pre-canonicalization behavior.
		slog.Error("Canonical URL backfill failed", "error", err)
	}

	// Get or generate session secret from database (overrides environment variable if not set)
	var sessionSecret string
	if cfg.SessionSecret != "" {
		// Use environment variable if provided
		sessionSecret = cfg.SessionSecret
		log.Println("Using session secret from environment variable")
	} else {
		// Get or create session secret in database
		generatedSecret := generateRandomSecret()
		dbSecret, err := getOrCreateConfigValue(db, "session_secret", generatedSecret)
		if err != nil {
			log.Fatalf("Failed to get/create session secret: %v", err)
		}
		sessionSecret = dbSecret
		if dbSecret == generatedSecret {
			log.Println("Generated new session secret and stored in database")
		} else {
			log.Println("Using existing session secret from database")
		}
	}

	// Initialize storage backend
	var baseStorage storage.SeekableStorage
	var storageErr error

	switch cfg.StorageType {
	case "s3":
		log.Printf("Initializing S3 storage (bucket: %s, region: %s)", cfg.S3Bucket, cfg.S3Region)
		if cfg.S3Bucket == "" {
			log.Fatal("S3_BUCKET environment variable is required when using S3 storage")
		}

		s3Config := storage.S3Config{
			Endpoint:            cfg.S3Endpoint,
			Region:              cfg.S3Region,
			AccessKeyID:         cfg.S3AccessKeyID,
			SecretAccessKey:     cfg.S3SecretKey,
			Bucket:              cfg.S3Bucket,
			Prefix:              cfg.S3Prefix,
			ForcePathStyle:      cfg.S3ForcePathStyle,
			TempDir:             cfg.S3TempDir,
			PublicBaseURL:       cfg.S3PublicBaseURL,
			DirectURLExpiration: cfg.S3DirectURLExpiration,
		}

		baseStorage, storageErr = storage.NewS3Storage(context.Background(), s3Config)
		if storageErr != nil {
			log.Fatalf("Failed to initialize S3 storage: %v", storageErr)
		}

	default: // "filesystem"
		log.Printf("Initializing filesystem storage (path: %s)", cfg.StoragePath)
		baseStorage = storage.NewFSStorage(cfg.StoragePath)
	}

	storageInstance := baseStorage

	// Populate file sizes for existing archives
	populateFileSizes(db, storageInstance)

	// Configure cookies for sites that require authentication (e.g. Instagram).
	// Shared by yt-dlp and gallery-dl.
	//
	// A bad cookie path must not be fatal: a mis-typed mount once took
	// production down for minutes because an unreadable file crash-looped the
	// app and the orchestrator gave up on it. Losing logged-in archiving is bad;
	// losing the whole server, including every archive type that needs no
	// cookies at all, is much worse.
	// When no cookie configuration is given, look for a jar at the
	// conventional secrets-mount paths. The bind mount is orchestrator-managed
	// config that survives redeploys, while env vars set on the running
	// container have repeatedly been wiped by container recreation (the canary
	// vars, then YTDLP_COOKIES_FILE itself) — a redeploy must not silently
	// demote YouTube archiving to the paid 360p fallback again.
	if cfg.YtDlpCookiesFile == "" && cfg.YtDlpCookiesB64 == "" {
		for _, candidate := range []string{"/data/secrets/media-cookies.txt", "/data/secrets/ig-cookies.txt"} {
			if _, statErr := os.Stat(candidate); statErr == nil {
				cfg.YtDlpCookiesFile = candidate
				break
			}
		}
	}
	cookiesPath, err := utils.InitYtDlpCookies(cfg.YtDlpCookiesFile, cfg.YtDlpCookiesB64, os.TempDir())
	switch {
	case err != nil:
		slog.Error("Failed to configure media cookies; continuing without them. "+
			"Logged-in-only sites (e.g. Instagram) will fail to archive until this is fixed.",
			"error", err)
	case cookiesPath != "":
		slog.Info("Media cookies configured", "path", cookiesPath)
	default:
		slog.Warn("No media cookies configured; posts on sites requiring login (e.g. Instagram) will fail to archive")
	}
	if proxy := utils.InitYtDlpProxy(cfg.YtDlpProxy); proxy != "" {
		slog.Info("Media proxy configured")
	}
	if impersonate := utils.InitYtDlpImpersonate(cfg.YtDlpImpersonate); impersonate != "" {
		slog.Info("yt-dlp browser impersonation configured", "target", impersonate)
	}
	if langs := utils.InitYtDlpSubtitleLangs(cfg.SubtitleLangs); langs != "" {
		slog.Info("Subtitle language override configured", "sub_langs", langs)
	}
	if userAgent := utils.InitGalleryDlUserAgent(cfg.GalleryDlUserAgent); userAgent != "" {
		slog.Info("gallery-dl user agent override configured", "user_agent", userAgent)
	}
	if sleepRequest := utils.InitGalleryDlSleepRequest(cfg.GalleryDlSleepRequest); sleepRequest != "" {
		slog.Info("gallery-dl request interval override configured", "sleep_request", sleepRequest)
	}

	// Perform health checks on startup
	log.Println("Performing startup health checks...")
	healthConfig := utils.DefaultHealthCheckConfig()
	if err := utils.RunHealthChecks(healthConfig); err != nil {
		log.Printf("Health check warning: %v", err)
		// Continue startup even if health checks fail (non-critical)
	} else {
		log.Println("All health checks passed")
	}

	// Default user
	var user models.User
	if db.First(&user).Error == gorm.ErrRecordNotFound {
		hashed, err := bcrypt.GenerateFromPassword([]byte(cfg.AdminPassword), bcrypt.DefaultCost)
		if err != nil {
			log.Fatal(err)
		}
		user = models.User{Username: cfg.AdminUsername, PasswordHash: string(hashed)}
		db.Create(&user)
		log.Printf("Created default admin user: %s/%s", cfg.AdminUsername, cfg.AdminPassword)
	}

	// No shared browser manager - each job creates its own browser instance
	archiversMap := map[string]archivers.Archiver{
		utils.ArchiveTypeMHTML:      &archivers.MHTMLArchiver{},
		utils.ArchiveTypeScreenshot: &archivers.ScreenshotArchiver{},
		utils.ArchiveTypeGit:        &archivers.GitArchiver{},
		utils.ArchiveTypeYtDlp:      &archivers.YtDlpArchiver{},
		utils.ArchiveTypeGalleryDl:  &archivers.GalleryDLArchiver{},
		utils.ArchiveTypeItch:       &archivers.ItchArchiver{ItchDlPath: cfg.ItchDlPath, APIKey: cfg.ItchAPIKey},
	}

	// Apify fallback: wraps the media archivers so a failed native run on a
	// covered URL (Instagram, TikTok, YouTube, Facebook, Reddit, X, Pinterest)
	// gets one paid second chance. Native flows stay preferred; the fallback
	// only runs after they fail.
	var socialThumbnailProvider workers.SocialThumbnailProvider
	var videoMetadataProvider workers.VideoContractMetadataProvider
	// Same redeploy-survival rule as the cookie jar: an env var on the
	// container is lost on recreation, a file on the secrets mount is not.
	if cfg.ApifyAPIToken == "" {
		if raw, readErr := os.ReadFile("/data/secrets/apify-token"); readErr == nil {
			cfg.ApifyAPIToken = strings.TrimSpace(string(raw))
			if cfg.ApifyAPIToken != "" {
				slog.Info("Apify token read from the secrets mount", "path", "/data/secrets/apify-token")
			}
		} else if !errors.Is(readErr, fs.ErrNotExist) {
			// Present but unreadable (e.g. root:600 while the app runs as
			// non-root) silently disabled every paid fallback once.
			slog.Error("Apify token on the secrets mount is unreadable; paid fallbacks are disabled",
				"path", "/data/secrets/apify-token", "uid", os.Getuid(), "error", readErr)
		}
	}
	if cfg.ApifyAPIToken != "" {
		apifyClient := apify.New(apify.Config{
			Token:         cfg.ApifyAPIToken,
			RunTimeout:    cfg.ApifyRunTimeout,
			MaxRunCostUSD: cfg.ApifyMaxRunCostUSD,
		})
		reconcileCtx, stopReconciler := context.WithCancel(context.Background())
		defer stopReconciler()
		go apifyClient.RunCostReconciler(reconcileCtx, db)
		archiversMap[utils.ArchiveTypeYtDlp] = apify.WithFallback(archiversMap[utils.ArchiveTypeYtDlp], utils.ArchiveTypeYtDlp, apifyClient)
		archiversMap[utils.ArchiveTypeGalleryDl] = apify.WithFallback(archiversMap[utils.ArchiveTypeGalleryDl], utils.ArchiveTypeGalleryDl, apifyClient)
		socialThumbnailProvider = apifyClient
		videoMetadataProvider = apifyClient
		// Routing asks the client itself whether a login-only URL has a paid
		// path to success before queueing an item for it, so the coverage
		// table lives in exactly one place.
		utils.SetMediaFallback(apifyClient.SupportsFallback)
		slog.Info("Apify media fallback configured",
			"run_timeout", cfg.ApifyRunTimeout,
			"max_run_cost_usd", cfg.ApifyMaxRunCostUSD)
	} else {
		slog.Info("Apify media fallback not configured (APIFY_API_TOKEN unset)")
	}

	os.MkdirAll(cfg.CachePath, 0755)
	if probe, probeErr := os.MkdirTemp(cfg.CachePath, ".write-probe-"); probeErr != nil {
		slog.Error("Cache path is not writable; serving unpacked archives will fail",
			"path", cfg.CachePath, "uid", os.Getuid(), "error", probeErr)
	} else {
		_ = os.Remove(probe)
	}
	gitCacheCfg, err := gitCacheConfig(cfg)
	if err != nil {
		log.Fatalf("Invalid git cache configuration: %v", err)
	}
	gitCache, err := gitcache.New(gitCacheCfg)
	if err != nil {
		log.Fatalf("Failed to initialize git cache: %v", err)
	}
	// Scanning copies left by the previous process walks the whole cache, and
	// trimming it can delete many GiB, so neither blocks startup.
	go gitCache.Run(context.Background(), cfg.GitCacheSweepInterval)

	// Initialize browser monitoring
	monitor := monitoring.GetGlobalMonitor()
	slog.Info("Browser monitoring initialized")

	// Initialize River job queue
	slog.Info("Starting River job queue", "worker_count", cfg.MaxWorkers)

	// Run River migrations using shared pool
	migrator, err := rivermigrate.New(riverpgxv5.New(dbPool), nil)
	if err != nil {
		log.Fatalf("Failed to create River migrator: %v", err)
	}
	if _, err := migrator.Migrate(context.Background(), rivermigrate.DirectionUp, nil); err != nil {
		log.Fatalf("Failed to run River migrations: %v", err)
	}
	slog.Info("River migrations completed successfully")

	// Runs here, not next to AutoMigrate, because it has to rewrite queued
	// River job arguments too and river_job does not exist until the migration
	// above has run. It still completes before riverClient.Start below, so no
	// worker can observe a half-renamed queue.
	if err := migrateLegacyArchiveTypes(db); err != nil {
		slog.Error("Archive type rename migration failed", "error", err)
	}

	// Create worker registry
	riverWorkers := river.NewWorkers()
	archiveWorker := workers.NewArchiveWorker(storageInstance, db, archiversMap)
	river.AddWorker(riverWorkers, archiveWorker)
	// Backfills thumbnails for archives captured before the feature existed.
	// New captures produce theirs inline and never enqueue this.
	river.AddWorker(riverWorkers, workers.NewThumbnailWorker(storageInstance, db))
	// Bulk historical repair runs separately with one worker: it may make
	// thousands of lightweight platform requests and must never crowd out new
	// archives. Duplicate captures share one job and one corrected object.
	river.AddWorker(riverWorkers, workers.NewSocialThumbnailBackfillWorker(
		storageInstance, db, &archivers.YtDlpArchiver{}, socialThumbnailProvider,
	))
	river.AddWorker(riverWorkers, workers.NewVideoMetadataBackfillWorker(
		storageInstance, db, &archivers.YtDlpArchiver{}, videoMetadataProvider,
	))
	// Create River client with configuration
	errorHandler := &CustomErrorHandler{db: db}
	timeoutConfig := utils.DefaultTimeoutConfig()
	jobTimeout := timeoutConfig.YtDlpMaxTimeout + 30*time.Minute
	rescueStuckJobsAfter := jobTimeout + 5*time.Minute
	riverConfig := &river.Config{
		Queues: map[string]river.QueueConfig{
			river.QueueDefault:        {MaxWorkers: cfg.MaxWorkers},
			"high_priority":           {MaxWorkers: max(2, cfg.MaxWorkers/2)}, // At least 2 workers, or half of total workers
			"thumbnail_backfill":      {MaxWorkers: 1},                        // gradual, resumable historical social-poster repair
			"video_metadata_backfill": {MaxWorkers: 4},                        // metadata-only; bounded concurrency keeps historical repair moving
		},
		Workers:              riverWorkers,
		JobTimeout:           jobTimeout,
		RescueStuckJobsAfter: rescueStuckJobsAfter,
		ErrorHandler:         errorHandler,
	}
	riverClient, err := river.NewClient(riverpgxv5.New(dbPool), riverConfig)
	if err != nil {
		log.Fatalf("Failed to create River client: %v", err)
	}

	// Start River client
	if err := riverClient.Start(context.Background()); err != nil {
		log.Fatalf("Failed to start River client: %v", err)
	}
	defer riverClient.Stop(context.Background())

	// Initialize cleanup worker and start periodic cleanup
	cleanupWorker := workers.NewCleanupWorker(db)

	// Kick off an initial pass on startup (non-blocking):
	go func() {
		if err := cleanupWorker.RunCleanup(context.Background()); err != nil {
			slog.Error("Initial cleanup routine failed", "error", err)
		}
	}()

	// Then run every 10 minutes:
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			if err := cleanupWorker.RunCleanup(context.Background()); err != nil {
				slog.Error("Cleanup routine failed", "error", err)
			}
		}
	}()

	// Setup River UI
	riverUIServer, err := riverui.NewServer(&riverui.ServerOpts{
		Client: riverClient,
		DB:     dbPool,
		Logger: slog.Default(),
		Prefix: "/queue",
	})
	if err != nil {
		log.Fatalf("Failed to create River UI server: %v", err)
	}

	// Start River UI server
	if err := riverUIServer.Start(context.Background()); err != nil {
		log.Fatalf("Failed to start River UI server: %v", err)
	}

	// Log initial browser status
	monitor.LogCurrentStatus()

	slog.Info("River job queue started successfully")

	// gin.New instead of gin.Default: gin's own logger records neither the
	// User-Agent nor the forwarding headers a Cloudflare-tunneled request
	// needs to be attributed (see internal/accesslog).
	r := gin.New()
	r.Use(accesslog.Middleware(nil), gin.Recovery())
	if err := r.SetTrustedProxies(parseTrustedProxies(cfg.TrustedProxies)); err != nil {
		log.Fatalf("Failed to configure trusted proxies: %v", err)
	}
	r.LoadHTMLGlob("templates/*.html")
	store := cookie.NewStore([]byte(sessionSecret))
	store.Options(sessions.Options{
		Path:     "/",
		MaxAge:   7 * 24 * 60 * 60, // 7 days
		HttpOnly: true,
		Secure:   gin.Mode() == gin.ReleaseMode, // HTTPS-only in production; allows local HTTP dev
		SameSite: http.SameSiteLaxMode,
	})
	r.Use(sessions.Sessions("session", store))

	// Setup routes
	r.GET("/health", handlers.HealthCheckHandler(db))
	r.GET("/robots.txt", handlers.ServeRobotsTxt)
	r.GET("/metrics/browser", func(c *gin.Context) {
		if !handlers.RequireLogin(c) {
			return
		}
		handlers.BrowserMetricsHandler()(c)
	})
	r.GET("/status/browser", func(c *gin.Context) {
		if !handlers.RequireLogin(c) {
			return
		}
		handlers.BrowserStatusHandler()(c)
	})
	r.GET("/status/db-storage", func(c *gin.Context) {
		if !handlers.RequireLogin(c) {
			return
		}
		handlers.DBStorageStatusHandler(db)(c)
	})
	r.GET("/login", func(c *gin.Context) { handlers.LoginGet(c, cfg.LoginText) })
	r.POST("/login", func(c *gin.Context) { handlers.LoginPost(c, db, cfg.LoginText) })
	admin := r.Group("/admin", handlers.RequireLoginMiddleware())
	admin.GET("/api-keys", func(c *gin.Context) { handlers.ApiKeysGet(c, db) })
	admin.POST("/api-keys", func(c *gin.Context) { handlers.ApiKeysCreate(c, db) })
	admin.POST("/api-keys/:id/toggle", func(c *gin.Context) { handlers.ApiKeysToggle(c, db) })
	admin.DELETE("/api-keys/:id", func(c *gin.Context) { handlers.ApiKeysDelete(c, db) })
	admin.POST("/retry-failed", func(c *gin.Context) { handlers.RetryAllFailedJobs(c, db, riverClient) })
	admin.GET("/fallback-usage", func(c *gin.Context) { handlers.FallbackUsage(c, db) })
	admin.GET("/brightdata-usage", func(c *gin.Context) { c.Redirect(http.StatusMovedPermanently, "/admin/fallback-usage") })
	admin.POST("/backfill-media", func(c *gin.Context) { handlers.BackfillMissingMediaItems(c, db, riverClient) })
	admin.POST("/backfill-social-thumbnails", func(c *gin.Context) { handlers.BackfillSocialThumbnails(c, db, riverClient) })
	admin.GET("/backfill-social-thumbnails", func(c *gin.Context) { handlers.SocialThumbnailBackfillStatus(c, db) })
	admin.POST("/backfill-video-metadata", func(c *gin.Context) { handlers.BackfillVideoMetadata(c, db, riverClient) })
	admin.GET("/backfill-video-metadata", func(c *gin.Context) { handlers.VideoMetadataBackfillStatus(c, db) })
	// Retained: the previous name for the endpoint above, kept working for
	// existing operator scripts and runbooks.
	admin.POST("/backfill-videos", func(c *gin.Context) { handlers.BackfillMissingMediaItems(c, db, riverClient) })
	admin.POST("/url/:id/capture", func(c *gin.Context) { handlers.RequestCapture(c, db, riverClient) })
	admin.POST("/archive", func(c *gin.Context) { handlers.AdminArchive(c, db, riverClient) })
	admin.GET("/item/:id/log", func(c *gin.Context) { handlers.GetItemLog(c, db) })
	// Create protected River UI routes
	r.GET("/queue", func(c *gin.Context) {
		if !handlers.RequireLogin(c) {
			return
		}
		riverUIServer.ServeHTTP(c.Writer, c.Request)
	})
	r.Any("/queue/*path", func(c *gin.Context) {
		if !handlers.RequireLogin(c) {
			return
		}
		riverUIServer.ServeHTTP(c.Writer, c.Request)
	})
	r.GET("/docs", handlers.DocsGet)
	r.POST("/api/v1/archive", handlers.RequireAPIKey(db), func(c *gin.Context) { handlers.ApiArchive(c, db, riverClient) })
	r.POST("/api/v1/archive/find-or-create", handlers.RequireAPIKey(db), func(c *gin.Context) {
		handlers.ApiFindOrCreateArchive(c, db, riverClient)
	})
	r.GET("/api/v1/archive/:shortid", handlers.RequireAPIKey(db), func(c *gin.Context) { handlers.ApiArchiveResult(c, storageInstance, db) })
	r.GET("/api/v1/past-archives", handlers.RequireAPIKey(db), func(c *gin.Context) { handlers.ApiPastArchives(c, db) })
	r.GET("/web/past-archives", func(c *gin.Context) { handlers.WebPastArchives(c, db) })
	r.GET("/logs/:shortid/:type", func(c *gin.Context) { handlers.GetLogs(c, db) })
	r.GET("/archive/:shortid/:type", func(c *gin.Context) { handlers.ServeArchive(c, storageInstance, db) })
	r.HEAD("/archive/:shortid/:type", func(c *gin.Context) { handlers.ServeArchive(c, storageInstance, db) })
	r.GET("/archive/:shortid/mhtml/html", func(c *gin.Context) { handlers.ServeMHTMLAsHTML(c, storageInstance, db) })
	// Video metadata routes expose a stable post manifest without changing the
	// long-lived /archive/:shortid/yt-dlp media URL.
	r.GET("/video/:shortid/manifest", func(c *gin.Context) { handlers.ServeVideoManifest(c, storageInstance, db) })
	r.GET("/video/:shortid/raw", func(c *gin.Context) { handlers.ServeVideoRawMetadata(c, storageInstance, db) })
	r.GET("/video/:shortid/transcript", func(c *gin.Context) { handlers.ServeVideoTranscript(c, storageInstance, db) })
	r.GET("/video/:shortid/subtitle/:name", func(c *gin.Context) { handlers.ServeVideoSubtitle(c, storageInstance, db) })

	profilePictureHandler := func(c *gin.Context) { handlers.ServeProfilePicture(c, storageInstance, db) }
	r.GET("/avatar/:shortid/:type", profilePictureHandler)
	r.HEAD("/avatar/:shortid/:type", profilePictureHandler)

	// Thumbnail routes - MUST come before /:shortid/:type catch-all.
	// HEAD is registered alongside GET, matching /archive/:shortid/:type:
	// caches and link-preview crawlers probe with HEAD before fetching.
	thumbHandler := func(c *gin.Context) { handlers.ServeThumbnail(c, storageInstance, db, riverClient) }
	r.GET("/thumb/:shortid", thumbHandler)
	r.HEAD("/thumb/:shortid", thumbHandler)
	r.GET("/thumb/:shortid/*type", thumbHandler)
	r.HEAD("/thumb/:shortid/*type", thumbHandler)

	// Itch routes - MUST come before /:shortid/:type catch-all
	r.GET("/itch/health", handlers.ServeItchHealth)
	r.GET("/itch/:shortid/file/*filepath", func(c *gin.Context) { handlers.ServeItchFile(c, storageInstance, db) })
	r.GET("/itch/:shortid/list", func(c *gin.Context) { handlers.ServeItchGameList(c, storageInstance, db) })

	// Gallery routes - MUST come before /:shortid/:type catch-all
	r.GET("/gallery/:shortid/manifest", func(c *gin.Context) { handlers.ServeGalleryManifest(c, storageInstance, db) })
	r.GET("/gallery/:shortid/list", func(c *gin.Context) { handlers.ServeGalleryList(c, storageInstance, db) })
	r.GET("/gallery/:shortid/raw", func(c *gin.Context) { handlers.ServeGalleryRawMetadata(c, storageInstance, db) })
	r.GET("/gallery/:shortid/file/*filepath", func(c *gin.Context) { handlers.ServeGalleryFile(c, storageInstance, db) })

	r.Any("/git/*path", func(c *gin.Context) { handlers.GitHandler(c, storageInstance, db, gitCache) })

	// Catch-all routes - MUST come last
	r.GET("/:shortid/:type", func(c *gin.Context) { handlers.DisplayType(c, db) })
	r.GET("/:shortid", func(c *gin.Context) { handlers.DisplayDefault(c, db) })
	r.GET("/", func(c *gin.Context) { handlers.AdminGet(c, db) })

	slog.Info("Starting HTTP server", "port", cfg.Port, "address", "0.0.0.0:"+cfg.Port)
	r.Run("0.0.0.0:" + cfg.Port)
}
