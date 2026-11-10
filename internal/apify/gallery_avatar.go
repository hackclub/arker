package apify

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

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
func (c *Client) fetchGalleryAvatar(ctx context.Context, dir, avatarURL string, meta *archivers.GalleryMetadata, logWriter io.Writer) int64 {
	if avatarURL == "" {
		return 0
	}
	picture := c.profilePictureFetcher("").Capture(ctx, "", "", "", nil, logWriter, avatarURL)
	if picture == nil {
		return 0
	}
	name := "avatar" + picture.Extension
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, picture.Data, 0o600); err != nil {
		removeFile(path)
		fmt.Fprintln(logWriter, "Author avatar could not be written into the bundle")
		return 0
	}
	size := int64(len(picture.Data))
	meta.Avatar = &archivers.GalleryAvatar{File: name, ContentType: picture.ContentType, Size: size}
	return size
}
