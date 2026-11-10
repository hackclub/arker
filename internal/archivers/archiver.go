package archivers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"gorm.io/gorm"
)

// ErrSocialThumbnailUnavailable means a successful, conclusive lookup found no
// provider-authored poster. Backfill workers preserve any legacy preview and
// mark the group attempted instead of retrying this permanent condition.
var ErrSocialThumbnailUnavailable = errors.New("social thumbnail unavailable")

// ErrContentUnavailable means the platform itself reported that there is
// nothing to fetch (a removed video, a livestream that has not started or
// whose recording was never published). The failure is about the content,
// not about Arker's access to it, so a paid fallback would fail the same way.
var ErrContentUnavailable = errors.New("content unavailable at the source")

// ErrSourceAccessRequired is a source-specific permission restriction, not a
// generic login wall or bot check that a public paid extractor might solve.
var ErrSourceAccessRequired = errors.New("source access requires authorized credentials")

// ErrPhotoSlideshow means a URL routed to the video archiver turned out to be
// an image post: a TikTok photo post reached through its /video/<id> spelling
// (TikTok's own share URLs and Display API use that form for every post, and
// the page redirects to /photo/<id>). yt-dlp does not fail on these — it
// silently yields the soundtrack as an audio-only "video" — so the archiver
// has to notice and refuse, and the worker hands the post to gallery-dl,
// which stores the stills. A paid fallback cannot rescue this: the post has
// no video to buy.
var ErrPhotoSlideshow = errors.New("post is a photo slideshow, not a video")

// contentUnavailableMarkers are the platform messages yt-dlp relays verbatim
// when the content is gone rather than gated. Access problems (bot checks,
// login walls, HTTP 400/403, rate limits) are deliberately absent: those are
// exactly the cases the fallback exists for.
var contentUnavailableMarkers = []string{
	"This live stream recording is not available",
	"This live event will begin in",
	"This live event has ended",
	"Video unavailable",
	"This video has been removed",
	"This video is no longer available",
	"Private video",
	"Offline.",
}

// contentGoneMarkers are the subset of contentUnavailableMarkers that mean
// the content will not come back on its own: a removed, deleted or blocked
// video (a worldwide copyright block also reads "Video unavailable") or a
// live stream whose recording was never published. A live event that has not
// begun, one that has just ended, or a private video can all turn into a
// downloadable recording later, so they stay retryable.
var contentGoneMarkers = []string{
	"This live stream recording is not available",
	"Video unavailable",
	"This video has been removed",
	"This video is no longer available",
}

// ContentGone reports whether a failure reason produced by
// classifyYtDlpFailure names content that no later attempt can fetch.
func ContentGone(reason string) bool {
	if !strings.Contains(reason, ErrContentUnavailable.Error()) {
		return false
	}
	for _, marker := range contentGoneMarkers {
		if strings.Contains(reason, marker) {
			return true
		}
	}
	return false
}

// classifyYtDlpFailure only classifies actual error lines. A warning or a
// printed title elsewhere in combined output is not an availability verdict.
func classifyYtDlpFailure(err error, output string) error {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ERROR:") {
			continue
		}
		if strings.Contains(line, "This content is only available for registered users who follow this account") {
			return fmt.Errorf("%w: the extractor reports follower-only access: %v", ErrSourceAccessRequired, err)
		}
		// Some extractors prefix access errors with "Video unavailable".
		// Do not turn those into permanent content verdicts or skip fallback.
		lower := strings.ToLower(line)
		accessFailure := strings.Contains(lower, "sign in") || strings.Contains(lower, "log in") ||
			strings.Contains(lower, "login") || strings.Contains(lower, "http error") ||
			strings.Contains(lower, "rate limit") || strings.Contains(lower, "not a bot")
		for _, marker := range contentUnavailableMarkers {
			// Explicit private/removed diagnoses still apply even if the
			// source also suggests signing in. Only the generic prefix is
			// ambiguous in an access-error message.
			if marker == "Video unavailable" && accessFailure {
				continue
			}
			if strings.Contains(line, marker) {
				return fmt.Errorf("%w: %s: %v", ErrContentUnavailable, marker, err)
			}
		}
	}
	return err
}

// Thumbnail is an encoded preview image produced alongside the main artifact.
//
// It carries bytes rather than an io.Reader on purpose. Derived screenshot
// previews are tens of KB and original social posters are explicitly bounded
// by the thumbnail package. The main artifact's reader is already a live
// process or a goroutine writing into an io.Pipe whose close semantics are
// delicate; a second reader with the same lifetime rules would be a second way
// to leak a blocked goroutine for no benefit.
type Thumbnail struct {
	Data   []byte
	Width  int
	Height int
	// Kind describes whether Data is a provider-authored social image or an
	// Arker-derived page preview. It is stored with the archive item so legacy
	// social derivatives can be identified and backfilled exactly once.
	Kind string
}

// Sidecar is a small durable artifact stored beside the primary archive.
// Video captures use one for normalized metadata and one for the sanitized raw
// extractor/provider record. Sidecars are bytes because JSON metadata is small
// and must remain available after an archiver's temp directory is removed.
type Sidecar struct {
	Data []byte
}

// Result is what an archiver produces for one item.
//
// This is a struct rather than a list of return values so that adding a derived
// artifact -- a thumbnail today, extracted metadata or a transcript later -- does
// not churn the signature of every archiver again.
type Result struct {
	// Data is the archived content. The worker owns closing it if it is also an
	// io.Closer; see saveArchiveData.
	Data      io.Reader
	Extension string
	// ContentType is advisory. Serving derives its own content type from the
	// archive type and extension, since that is what survives a restart.
	ContentType string
	// Bundle is the Playwright bundle for browser-based archivers. It must be
	// returned even on the error paths so the worker can always clean it up.
	Bundle *PWBundle
	// Thumbnail is optional. A nil thumbnail is not an error: most archive
	// types cannot produce one cheaply, and no caller may treat its absence as
	// a failure.
	Thumbnail *Thumbnail

	// ProfilePicture is the optional, original image for the post's author.
	ProfilePicture *ProfilePicture
	// Source identifies which flow produced the artifact when it matters for
	// provenance (see models.ArchiveItem.Source). Empty means the item's
	// regular native archiver.
	Source string
	// Metadata is the stable, normalized machine-readable record for an
	// artifact. RawMetadata preserves the sanitized provider-native record for
	// auditability. They are optional for archive types that do not use separate
	// sidecars and for legacy test archivers.
	Metadata    *Sidecar
	RawMetadata *Sidecar
	// Extras are additional durable artifacts stored beside the main one under
	// the same key base — subtitle tracks today. They are bytes for the same
	// reason sidecars are: they are small, and they must outlive the archiver's
	// temp directory, which is swept the moment Archive returns.
	Extras []ExtraArtifact
	// Completeness is the archiver's claim about whether it stored every
	// obtainable source asset: one of CompletenessComplete, CompletenessPartial
	// or CompletenessUnknown. Empty means the archiver does not speak to
	// completeness (mhtml, screenshot, git, itch), and is stored as-is so those
	// types stay distinguishable from a social capture that answered "unknown".
	Completeness string
}

// ExtraArtifact is one additional stored object belonging to an archive item.
//
// NameSuffix is appended to the item's storage key base, so an artifact's
// location is derivable from the item and recorded in the normalized metadata.
// An extra is never load-bearing: failing to store one must not fail or degrade
// the archive it belongs to.
type ExtraArtifact struct {
	NameSuffix  string
	ContentType string
	Data        []byte
}

// Archiver captures a URL into a single stored artifact.
type Archiver interface {
	Archive(ctx context.Context, url string, logWriter io.Writer, db *gorm.DB, itemID uint) (Result, error)
}

// VideoMetadataRefresher is implemented by video archivers that can rebuild an
// item's sidecars — normalized metadata, sanitized raw record, caption tracks,
// poster — without downloading the media again. media describes the stored
// artifact the refreshed record must keep describing. The returned Result
// carries no Data: the caller reuses the bytes that are already in storage.
type VideoMetadataRefresher interface {
	RefreshVideoMetadata(ctx context.Context, url string, logWriter io.Writer, media VideoMedia) (Result, error)
}

// VideoContractMetadataRefresher is the lean historical-repair form. Unlike a
// fresh/repeat capture, the consumer contract needs normalized and raw
// sidecars but not a new poster, captions, or transcript. Implementations can
// use this to avoid ancillary upstream requests while still never downloading
// the media itself.
type VideoContractMetadataRefresher interface {
	RefreshVideoContractMetadata(ctx context.Context, url string, logWriter io.Writer, media VideoMedia) (Result, error)
}

// SocialThumbnailRefresher fetches only a video's provider-authored poster.
// Unlike VideoMetadataRefresher it does not download media, captions, or
// sidecars, which makes it safe to run gradually across the historical corpus.
type SocialThumbnailRefresher interface {
	RefreshSocialThumbnail(ctx context.Context, url string, logWriter io.Writer) (*Thumbnail, error)
}
