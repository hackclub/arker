package archivers

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arker/internal/testfixtures"
	"arker/internal/utils"
)

type profileTestTransport func(*http.Request) (*http.Response, error)

func (f profileTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProfileDialRejectsNonPublicDNSAnswers(t *testing.T) {
	for _, address := range []string{
		"127.0.0.1", "169.254.169.254", "10.1.2.3", "172.16.1.1", "192.168.1.1",
		"100.64.0.1", "224.0.0.1", "0.0.0.0", "::", "::1", "::ffff:127.0.0.1",
		"fe80::1", "fd00::1", "ff02::1", "64:ff9b::a00:1",
	} {
		t.Run(address, func(t *testing.T) {
			dial := publicProfileDialContext(func(_ context.Context, host string) ([]net.IPAddr, error) {
				if host != "cdn.bsky.app" {
					t.Fatalf("resolved unexpected host %s", host)
				}
				return []net.IPAddr{{IP: net.ParseIP(address)}}, nil
			}, func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("dial attempted for a non-public destination")
				return nil, nil
			})
			if _, err := dial(context.Background(), "tcp", "cdn.bsky.app:443"); err == nil {
				t.Fatal("non-public destination accepted")
			}
		})
	}
}

func TestProfileRedirectRejectsNonPublicDNSAnswer(t *testing.T) {
	const source = "https://cdn.bsky.app/avatar"
	const target = "https://pbs.twimg.com/profile_images/author.jpg"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer server.Close()

	for _, address := range []string{"127.0.0.1", "169.254.169.254"} {
		t.Run(address, func(t *testing.T) {
			resolved := make(chan string, 2)
			transport := server.Client().Transport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()
			transport.TLSClientConfig.ServerName = server.Certificate().DNSNames[0]
			transport.DialContext = publicProfileDialContext(func(_ context.Context, host string) ([]net.IPAddr, error) {
				resolved <- host
				if host == "pbs.twimg.com" {
					return []net.IPAddr{{IP: net.ParseIP(address)}}, nil
				}
				// Exercise a mixed DNS response and verify that only the
				// checked public address is passed to the underlying dialer.
				return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("1.1.1.1")}}, nil
			}, func(ctx context.Context, network, destination string) (net.Conn, error) {
				if destination != "1.1.1.1:443" {
					t.Errorf("unexpected dial destination %q", destination)
					return nil, io.ErrUnexpectedEOF
				}
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			})
			fetcher := ProfilePictureFetcher{Transport: transport}
			if picture := fetcher.downloadProfilePicture(context.Background(), source); picture != nil {
				t.Fatal("profile picture request accepted non-public redirect")
			}
			close(resolved)
			if first, second := <-resolved, <-resolved; first != "cdn.bsky.app" || second != "pbs.twimg.com" {
				t.Fatalf("resolved %q then %q, want the source and redirect hosts", first, second)
			}
		})
	}
}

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
	transport := profileTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != avatarURL || req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected avatar request: %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(avatar))}, nil
	})
	var log strings.Builder
	result, err := (&YtDlpArchiver{profilePictureTransport: transport}).Archive(context.Background(), "https://www.instagram.com/reel/DbktPO1Eopi/", &log, nil, 1)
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

func TestProfilePictureHostsAndHeaders(t *testing.T) {
	for _, tc := range []struct {
		url, referer string
	}{
		{"https://p16-common-sign.us.tiktok.com/avatar", ""},
		{"https://styles.redditmedia.com/avatar", ""},
		{"https://i.pximg.net/avatar", "https://www.pixiv.net/"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			var requests int
			fetcher := ProfilePictureFetcher{Transport: profileTestTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Header.Get("Referer") != tc.referer || !strings.HasPrefix(req.UserAgent(), "Arker/") {
					t.Fatalf("headers = %v", req.Header)
				}
				if requests == 1 {
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"/original"}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(testfixtures.PlaceholderJPEG(t, 16, 16)))}, nil
			})}
			if picture := fetcher.downloadProfilePicture(context.Background(), tc.url); picture == nil || requests != 2 {
				t.Fatalf("picture = %v, requests = %d", picture != nil, requests)
			}
		})
	}
}

func TestNativeProfilePictureUsesConfiguredProxy(t *testing.T) {
	requests := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.Host
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	oldProxy := utils.YtDlpProxyURL()
	utils.InitYtDlpProxy(proxy.URL)
	t.Cleanup(func() { utils.InitYtDlpProxy(oldProxy) })

	fetcher := ProfilePictureFetcher{UseMediaProxy: true}
	fetcher.Capture(context.Background(), "bluesky", "", "", map[string]any{
		"author": map[string]any{"avatar": "https://cdn.bsky.app/avatar"},
	}, io.Discard)
	select {
	case request := <-requests:
		if request != "CONNECT cdn.bsky.app:443" {
			t.Fatalf("proxy request = %q", request)
		}
	default:
		t.Fatal("profile picture request bypassed configured proxy")
	}
}

func TestProfilePictureAcceptsBMFFStills(t *testing.T) {
	for _, brand := range []string{"avif", "heic"} {
		data := testfixtures.BMFFStillHeader(brand)
		fetcher := ProfilePictureFetcher{Transport: profileTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
		})}
		picture := fetcher.downloadProfilePicture(context.Background(), "https://cdn.bsky.app/avatar")
		if picture == nil || picture.Extension != "."+brand || !bytes.Equal(picture.Data, data) {
			t.Fatalf("%s image did not retain its bytes and extension", brand)
		}
	}
}
