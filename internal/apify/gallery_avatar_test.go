package apify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"arker/internal/archivers"
)

// The account's profile picture is on the record's user (or owner) object.
func TestInstagramAvatarURLReadsTheAuthorsProfilePicture(t *testing.T) {
	if got := instagramAvatarURL(loadRecord(t, "instagram_carousel.json")); !strings.HasPrefix(got, "https://scontent-ams2-1.cdninstagram.com/") {
		t.Errorf("avatar url = %q", got)
	}
	owner := map[string]any{"owner": map[string]any{"username": "x", "profile_pic_url": "https://cdn.example/owner.jpg"}}
	if got := instagramAvatarURL(owner); got != "https://cdn.example/owner.jpg" {
		t.Errorf("owner avatar url = %q", got)
	}
	hd := map[string]any{"user": map[string]any{"profile_pic_url": "https://cdn.example/small.jpg", "hd_profile_pic_url_info": map[string]any{"url": "https://cdn.example/hd.jpg"}}}
	if got := instagramAvatarURL(hd); got != "https://cdn.example/hd.jpg" {
		t.Errorf("hd avatar url = %q, want the larger picture", got)
	}
	anonymous := map[string]any{"user": map[string]any{"profile_pic_url": "https://cdn.example/default.jpg", "has_anonymous_profile_picture": true}}
	if got := instagramAvatarURL(anonymous); got != "" {
		t.Errorf("anonymous avatar url = %q, want none: the default silhouette is not the account's picture", got)
	}
	if got := instagramAvatarURL(map[string]any{"code": "x"}); got != "" {
		t.Errorf("avatar url = %q, want none", got)
	}
}

// The profile picture is stored as avatar.<ext> beside the slides, never
// counted as a slide, and reported in metadata.json.
func TestBuildGalleryArchiveStoresAvatarOutsideTheCount(t *testing.T) {
	network := newFakeNetwork()
	client, _ := newTestClient(t, network)
	const avatarURL = "https://scontent.example.cdninstagram.com/avatar.jpg"
	image := fakeJPEG(t)
	avatar := fakeJPEG(t)
	network.serve(avatarURL, avatar)
	entries := []mediaEntry{{URL: "https://cdn.example/a.jpg", Type: "Photo"}}
	meta := &archivers.GalleryMetadata{SourceURL: "https://example.com/post", Extractor: "instagram"}

	fetch := func(ctx context.Context, entry mediaEntry, dest string) (int64, error) {
		if entry.URL != entries[0].URL {
			t.Fatalf("generic fetch called for %s", entry.URL)
		}
		return int64(len(image)), os.WriteFile(dest, image, 0o644)
	}
	result, completeness, totalBytes, err := client.buildGalleryArchive(context.Background(), entries, nil, avatarURL, meta, map[string]any{}, fetch, io.Discard)
	if err != nil {
		t.Fatalf("buildGalleryArchive: %v", err)
	}
	if completeness.State != archivers.CompletenessComplete || completeness.Stored != 1 || *completeness.Expected != 1 {
		t.Errorf("completeness = %+v; the avatar must not be a slide", completeness)
	}
	if totalBytes != int64(len(image)+len(avatar)) {
		t.Errorf("bytes = %d", totalBytes)
	}
	if meta.FileCount != 1 || len(meta.Files) != 1 {
		t.Errorf("files = %+v", meta.Files)
	}
	if meta.Avatar == nil || meta.Avatar.File != "avatar.jpg" || meta.Avatar.ContentType != "image/jpeg" || meta.Avatar.Size != int64(len(avatar)) {
		t.Fatalf("avatar = %+v", meta.Avatar)
	}
	reader := resultZip(t, result)
	names := strings.Join(zipNames(reader), " ")
	if !strings.Contains(names, "avatar.jpg") || !strings.Contains(names, "001.jpg") {
		t.Errorf("zip = %s", names)
	}
	var stored archivers.GalleryMetadata
	if err := json.Unmarshal(zipEntry(t, reader, "metadata.json"), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Avatar == nil || stored.Avatar.File != "avatar.jpg" {
		t.Errorf("metadata.json avatar = %+v", stored.Avatar)
	}
	if strings.Contains(string(zipEntry(t, reader, "metadata.json")), avatarURL) {
		t.Error("metadata.json must not keep the signed source URL of the avatar")
	}
}

// A profile picture the CDN refuses, or that is not an image, is left out;
// the post is archived exactly as it would have been without one.
func TestBuildGalleryArchiveAvatarFailureIsSkipped(t *testing.T) {
	const trustedURL = "https://scontent.example.cdninstagram.com/avatar.jpg"
	const untrustedURL = "https://cdn.example/avatar.jpg"
	for _, tc := range []struct {
		name, url, redirect, body string
		status, requests          int
	}{
		{"refused", trustedURL, "", "", 403, 1},
		{"html", trustedURL, "", "<html>login</html>", 200, 1},
		{"untrusted source", untrustedURL, "", "", 0, 0},
		{"untrusted redirect", trustedURL, untrustedURL, "", 302, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newTestClient(t, newFakeNetwork())
			requests := 0
			client.profilePictureTransport = billingTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.URL.String() != trustedURL {
					t.Fatalf("unexpected avatar request: %s", req.URL)
				}
				response := httpResponse(req, tc.status, []byte(tc.body))
				response.Header.Set("Location", tc.redirect)
				return response, nil
			})
			image := fakeJPEG(t)
			entries := []mediaEntry{{URL: "https://cdn.example/a.jpg", Type: "Photo"}}
			meta := &archivers.GalleryMetadata{SourceURL: "https://example.com/post", Extractor: "instagram"}
			fetch := func(ctx context.Context, entry mediaEntry, dest string) (int64, error) {
				if entry.URL != entries[0].URL {
					t.Fatalf("generic fetch called for %s", entry.URL)
				}
				return int64(len(image)), os.WriteFile(dest, image, 0o644)
			}
			result, completeness, _, err := client.buildGalleryArchive(context.Background(), entries, nil, tc.url, meta, map[string]any{}, fetch, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if completeness.State != archivers.CompletenessComplete || requests != tc.requests {
				t.Errorf("completeness = %+v, requests = %d (want %d)", completeness, requests, tc.requests)
			}
			if meta.Avatar != nil {
				t.Errorf("avatar = %+v, want none", meta.Avatar)
			}
			if names := strings.Join(zipNames(resultZip(t, result)), " "); strings.Contains(names, "avatar") {
				t.Errorf("zip = %s", names)
			}
		})
	}
}

func TestGalleryAvatarFilename(t *testing.T) {
	for name, want := range map[string]bool{"avatar.jpg": true, "avatar.webp": true, "001.jpg": false, "audio.m4a": false, "avatars.jpg": false} {
		if got := archivers.GalleryAvatarFilename(name); got != want {
			t.Errorf("GalleryAvatarFilename(%q) = %v, want %v", name, got, want)
		}
	}
}
