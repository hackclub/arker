package archivers

import (
	"path/filepath"
	"strings"
)

// GalleryAvatar is the profile picture of the account that published the
// post, as it was when the post was captured. A feed shows every post under
// its account's picture, so it is part of how the post was seen; consumers
// that redraw the post need the picture itself, not a provider URL, because
// those are signed and expire within days.
//
// Like the soundtrack it is never a slide: it is not counted in FileCount or
// completeness and not listed in Files.
type GalleryAvatar struct {
	// File is the ZIP entry holding the picture (avatar.jpg, avatar.webp).
	File        string `json:"file"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size,omitempty"`
}

// galleryAvatarBasename is the ZIP entry name for the author's picture, with
// the extension its bytes sniff as. Not numbered, for the same reason as the
// audio track: it has no place in the post's swipe order.
const galleryAvatarBasename = "avatar"

// GalleryAvatarFilename reports whether a ZIP entry is the author's picture.
func GalleryAvatarFilename(name string) bool {
	base := strings.TrimSuffix(name, ".json")
	return strings.TrimSuffix(base, filepath.Ext(base)) == galleryAvatarBasename
}
