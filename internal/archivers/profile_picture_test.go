package archivers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"arker/internal/testfixtures"
	"arker/internal/utils"
	"golang.org/x/net/dns/dnsmessage"
)

type profileTestTransport func(*http.Request) (*http.Response, error)

func (f profileTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newProfileTestDNSResolver(t *testing.T, records map[string][]netip.Addr, onQuery func(string)) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 512)
		for {
			n, clientAddr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var parser dnsmessage.Parser
			hdr, err := parser.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := parser.Question()
			if err != nil {
				continue
			}
			host := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
			if onQuery != nil {
				onQuery(host)
			}
			addrs, ok := records[host]
			rcode := dnsmessage.RCodeSuccess
			if !ok {
				rcode = dnsmessage.RCodeNameError
			}
			builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID:                 hdr.ID,
				Response:           true,
				RecursionAvailable: true,
				RCode:              rcode,
			})
			if err := builder.StartQuestions(); err != nil {
				continue
			}
			if err := builder.Question(q); err != nil {
				continue
			}
			if ok {
				if err := builder.StartAnswers(); err != nil {
					continue
				}
				resHdr := dnsmessage.ResourceHeader{
					Name:  q.Name,
					Class: dnsmessage.ClassINET,
					TTL:   60,
				}
				for _, addr := range addrs {
					switch {
					case q.Type == dnsmessage.TypeA && addr.Is4():
						resHdr.Type = dnsmessage.TypeA
						_ = builder.AResource(resHdr, dnsmessage.AResource{A: addr.As4()})
					case q.Type == dnsmessage.TypeAAAA && addr.Is6():
						resHdr.Type = dnsmessage.TypeAAAA
						_ = builder.AAAAResource(resHdr, dnsmessage.AAAAResource{AAAA: addr.As16()})
					}
				}
			}
			if msg, err := builder.Finish(); err == nil {
				_, _ = pc.WriteTo(msg, clientAddr)
			}
		}
	}()

	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
		},
	}
}

func TestProfileDialRejectsNonPublicDNSAnswers(t *testing.T) {
	dialer := newPublicProfileDialer()
	if dialer.FallbackDelay < 0 || dialer.Control == nil {
		t.Fatalf("dialer disabled Happy Eyeballs or Control: FallbackDelay=%v Control=%v", dialer.FallbackDelay, dialer.Control != nil)
	}
	if err := publicProfileDialControl("tcp4", "1.1.1.1:443", nil); err != nil {
		t.Fatalf("public IPv4 rejected: %v", err)
	}
	if err := publicProfileDialControl("tcp6", "[2606:4700:4700::1111]:443", nil); err != nil {
		t.Fatalf("public IPv6 rejected: %v", err)
	}
	for _, tc := range []struct {
		network, address string
	}{
		{"udp4", "1.1.1.1:443"},
		{"tcp4", "cdn.bsky.app:443"},
		{"tcp6", "[fe80::1%lo]:443"},
		{"tcp6", "[2606:4700:4700::1111%lo]:443"},
	} {
		if err := publicProfileDialControl(tc.network, tc.address, nil); !errors.Is(err, errNonPublicProfileAddress) {
			t.Fatalf("publicProfileDialControl(%q, %q) = %v, want %v", tc.network, tc.address, err, errNonPublicProfileAddress)
		}
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{}, 1)
	go func() {
		if conn, err := listener.Accept(); err == nil {
			_ = conn.Close()
			accepted <- struct{}{}
		}
	}()
	if _, err := dialer.DialContext(context.Background(), "tcp", listener.Addr().String()); !errors.Is(err, errNonPublicProfileAddress) {
		_ = listener.Close()
		t.Fatalf("loopback listener dial error = %v, want %v", err, errNonPublicProfileAddress)
	}
	_ = listener.Close()
	select {
	case <-accepted:
		t.Fatal("loopback listener accepted connection despite Control check")
	default:
	}

	for _, tc := range []struct {
		name  string
		addrs []string
	}{
		{"loopback-v4", []string{"127.0.0.1"}},
		{"loopback-v6", []string{"::1"}},
		{"loopback-4in6", []string{"::ffff:127.0.0.1"}},
		{"loopback-dual-stack", []string{"::1", "127.0.0.1"}},
		{"link-local-v4", []string{"169.254.169.254"}},
		{"link-local-v6", []string{"fe80::1"}},
		{"link-local-dual-stack", []string{"fe80::1", "169.254.169.254"}},
		{"rfc1918-10", []string{"10.1.2.3"}},
		{"rfc1918-172", []string{"172.16.1.1"}},
		{"rfc1918-192", []string{"192.168.1.1"}},
		{"ula-v6", []string{"fd00::1"}},
		{"private-dual-stack", []string{"fd00::1", "10.1.2.3"}},
		{"cgnat", []string{"100.64.0.1"}},
		{"multicast-v4", []string{"224.0.0.1"}},
		{"multicast-v6", []string{"ff02::1"}},
		{"unspecified-v4", []string{"0.0.0.0"}},
		{"unspecified-v6", []string{"::"}},
		{"nat64", []string{"64:ff9b::a00:1"}},
		{"doc-v4", []string{"192.0.2.1"}},
		{"doc-v6", []string{"2001:db8::1"}},
		{"6to4", []string{"2002:c000:201::"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parsed []netip.Addr
			for _, raw := range tc.addrs {
				parsed = append(parsed, netip.MustParseAddr(raw))
			}
			d := newPublicProfileDialer()
			d.Resolver = newProfileTestDNSResolver(t, map[string][]netip.Addr{
				"cdn.bsky.app": parsed,
			}, nil)
			_, err := d.DialContext(context.Background(), "tcp", "cdn.bsky.app:443")
			if err == nil {
				t.Fatal("non-public destination accepted")
			}
			if !errors.Is(err, errNonPublicProfileAddress) && !errors.Is(err, syscall.EAFNOSUPPORT) {
				t.Fatalf("unexpected dial error: %v", err)
			}
		})
	}
}

func TestProfileRedirectRejectsNonPublicDNSAnswer(t *testing.T) {
	const source = "https://cdn.bsky.app/avatar"
	const target = "https://pbs.twimg.com/profile_images/author.jpg"
	originServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer originServer.Close()

	avatar := testfixtures.PlaceholderJPEG(t, 16, 16)
	var targetHits atomic.Int32
	privateTarget := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(avatar)
	}))
	privateTarget.TLS = originServer.TLS
	privateTarget.StartTLS()
	defer privateTarget.Close()
	_, targetPort, err := net.SplitHostPort(privateTarget.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		addrs []string
	}{
		{"loopback-v4", []string{"127.0.0.1"}},
		{"loopback-v6", []string{"::1"}},
		{"loopback-dual-stack", []string{"::1", "127.0.0.1"}},
		{"private-10", []string{"10.1.2.3"}},
		{"private-192", []string{"192.168.1.1"}},
		{"private-cgnat", []string{"100.64.0.1"}},
		{"private-ula", []string{"fd00::1"}},
		{"link-local-v4", []string{"169.254.169.254"}},
		{"link-local-v6", []string{"fe80::1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parsed []netip.Addr
			for _, raw := range tc.addrs {
				parsed = append(parsed, netip.MustParseAddr(raw))
			}
			var mu sync.Mutex
			queried := make(map[string]bool)
			dialer := newPublicProfileDialer()
			dialer.Resolver = newProfileTestDNSResolver(t, map[string][]netip.Addr{
				"pbs.twimg.com": parsed,
			}, func(host string) {
				mu.Lock()
				queried[host] = true
				mu.Unlock()
			})

			transport := originServer.Client().Transport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
			transport.TLSClientConfig.ServerName = originServer.Certificate().DNSNames[0]
			var sawOrigin atomic.Bool
			transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				if host == "cdn.bsky.app" {
					sawOrigin.Store(true)
					return (&net.Dialer{}).DialContext(ctx, network, originServer.Listener.Addr().String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(host, targetPort))
			}

			fetcher := ProfilePictureFetcher{Transport: transport}
			if picture := fetcher.downloadProfilePicture(context.Background(), source); picture != nil {
				t.Fatal("profile picture request accepted non-public redirect")
			}
			if !sawOrigin.Load() {
				t.Fatal("origin server was not dialed")
			}
			mu.Lock()
			resolvedRedirect := queried["pbs.twimg.com"]
			mu.Unlock()
			if !resolvedRedirect {
				t.Fatal("redirect host was not resolved")
			}
			if hits := targetHits.Load(); hits != 0 {
				t.Fatalf("non-public redirect reached target server %d times", hits)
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
