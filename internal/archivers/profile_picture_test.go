package archivers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arker/internal/testfixtures"
)

type profileTestTransport func(*http.Request) (*http.Response, error)

func (f profileTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNativeInstagramVideoCapturesAuthorProfilePicture(t *testing.T) {
	testfixtures.InstallFakeYtDlp(t, testfixtures.YtDlpFake{Fixture: "instagram_reel"})
	const avatarURL = "https://scontent.example.cdninstagram.com/author.jpg?oh=signed"
	bin := t.TempDir()
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n case \"$arg\" in\n https://www.instagram.com/id:58392011/avatar/) printf '%s\\n' '" + avatarURL + "'; exit 0;;\n esac\ndone\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "gallery-dl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	avatar := testfixtures.PlaceholderJPEG(t, 16, 16)
	http.DefaultTransport = profileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != avatarURL || req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected avatar request: %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(avatar))}, nil
	})
	var log strings.Builder
	result, err := (&YtDlpArchiver{}).Archive(context.Background(), "https://www.instagram.com/reel/DbktPO1Eopi/", &log, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Data.(io.Closer).Close()
	if result.ProfilePicture == nil || !bytes.Equal(result.ProfilePicture.Data, avatar) || result.ProfilePicture.Extension != ".jpg" {
		t.Fatalf("missing original profile picture: %s", log.String())
	}
	if strings.Contains(log.String(), avatarURL) {
		t.Fatal("signed profile URL leaked into log")
	}
}

func TestProfilePictureRejectsNonImagesAndUntrustedRedirects(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusFound} {
		fetcher := ProfilePictureFetcher{Transport: profileTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "pbs.twimg.com" {
				t.Fatalf("unexpected host %s", req.URL.Host)
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Location": {"https://untrusted.example/image.png"}},
				Body:       io.NopCloser(strings.NewReader("<html>login</html>")),
			}, nil
		})}
		if picture := fetcher.downloadProfilePicture(context.Background(), "https://pbs.twimg.com/profile_images/author.png"); picture != nil {
			t.Fatalf("invalid picture accepted with response status %d", status)
		}
	}
}
