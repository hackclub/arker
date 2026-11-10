package apify

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"arker/internal/archivers"
)

// instagramAvatarURL is the publishing account's profile picture as the
// record offers it: the HD rendition when there is one. An account with no
// picture of its own has Instagram's default silhouette, which is not its
// picture, so it is left out.
func instagramAvatarURL(record map[string]any) string {
	user := nestedObject(record, "user")
	if user == nil {
		user = nestedObject(record, "owner")
	}
	if user == nil {
		return ""
	}
	if anonymous, ok := user["has_anonymous_profile_picture"].(bool); ok && anonymous {
		return ""
	}
	if hd := nestedObject(user, "hd_profile_pic_url_info"); hd != nil {
		if u := stringField(hd, "url"); u != "" {
			return u
		}
	}
	return stringField(user, "profile_pic_url_hd", "profile_pic_url")
}

// fetchGalleryAvatar stores the author's profile picture next to the slides as
// avatar.<ext> and fills in meta.Avatar. Like the soundtrack, a picture that
// will not download is left out rather than failing the post: the slides are
// the post, and completeness is a claim about slides.
func fetchGalleryAvatar(ctx context.Context, dir, avatarURL string, meta *archivers.GalleryMetadata, fetch mediaFetcher, logWriter io.Writer) int64 {
	if avatarURL == "" {
		return 0
	}
	entry := mediaEntry{URL: avatarURL, Type: "Photo"}
	name := "avatar" + entry.extension()
	path := filepath.Join(dir, name)
	fmt.Fprintf(logWriter, "Downloading %s (author's profile picture)...\n", name)
	size, err := fetch(ctx, entry, path)
	if err == nil {
		err = rejectHTMLDocument(path)
	}
	if err != nil {
		removeFile(path)
		fmt.Fprintf(logWriter, "Author avatar: download failed (%v); left out\n", err)
		return 0
	}
	canonicalName, contentType, err := canonicalizeDownloadedGalleryMedia(dir, name, logWriter)
	if err != nil || !strings.HasPrefix(contentType, "image/") {
		// Only an image is a profile picture; do not store an unknown blob
		// under that name.
		if canonicalName != "" {
			removeFile(filepath.Join(dir, canonicalName))
		}
		removeFile(path)
		fmt.Fprintf(logWriter, "Author avatar: download was %q, not an image; left out\n", contentType)
		return 0
	}
	meta.Avatar = &archivers.GalleryAvatar{File: canonicalName, ContentType: contentType, Size: size}
	fmt.Fprintf(logWriter, "Author avatar: stored as %s, %d bytes\n", canonicalName, size)
	return size
}
