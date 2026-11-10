package archivers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"arker/internal/thumbnail"
	"arker/internal/utils"
	_ "golang.org/x/image/webp"
	"golang.org/x/net/html"
)

// MaxProfilePictureSize bounds both acquisition and serving of the original.
const MaxProfilePictureSize = 5 << 20

type ProfilePicture struct {
	Data        []byte
	Extension   string
	ContentType string
}

type ProfilePictureFetcher struct {
	// Transport is a test override. Production uses direct egress or the
	// configured media proxy.
	Transport     http.RoundTripper
	UseGalleryDL  bool
	UseMediaProxy bool
}

// Capture uses the post author's fields from the unsanitized
// extractor record, since signed CDN URLs may need their original query.
// Fallback profile lookups use only an account identifier on a known service.
func (f ProfilePictureFetcher) Capture(ctx context.Context, platform, handle, id string, record map[string]any, logWriter io.Writer, additionalURLs ...string) *ProfilePicture {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if f.UseMediaProxy && f.Transport == nil {
		if rawProxy := utils.YtDlpProxyURL(); rawProxy != "" {
			proxy, err := url.Parse(rawProxy)
			if err != nil {
				fmt.Fprintln(logWriter, "Author profile picture skipped because the media proxy URL is invalid")
				return nil
			}
			// The configured proxy owns destination resolution and egress.
			// Requests still enforce the URL allowlist at every hop.
			transport := &http.Transport{Proxy: http.ProxyURL(proxy), ForceAttemptHTTP2: true}
			defer transport.CloseIdleConnections()
			f.Transport = transport
		}
	}
	candidates := append(profilePictureURLs(platform, record), additionalURLs...)
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if picture := f.downloadProfilePicture(ctx, candidate); picture != nil {
			return picture
		}
	}
	candidate := f.lookupProfilePictureURL(ctx, platform, handle, id, record)
	if picture := f.downloadProfilePicture(ctx, candidate); picture != nil {
		return picture
	}
	if len(candidates) > 0 || candidate != "" {
		fmt.Fprintln(logWriter, "Author profile picture could not be downloaded")
	}
	return nil
}

func profileField(record map[string]any, path string) string {
	for {
		key, rest, nested := strings.Cut(path, ".")
		if !nested {
			return galleryString(record, key)
		}
		record, _ = record[key].(map[string]any)
		path = rest
	}
}

func profilePictureURLs(platform string, record map[string]any) []string {
	var fields []string
	switch platform {
	case "instagram":
		fields = []string{"user.hd_profile_pic_url_info.url", "user.profile_pic_url_hd", "user.profile_pic_url", "owner.profile_pic_url"}
	case "tiktok":
		fields = []string{"author.avatarLarger", "author.avatarMedium", "author.avatarThumb", "authorMeta.originalAvatarUrl", "authorMeta.avatar"}
	case "twitter", "x":
		fields = []string{"author.profilePicture", "author.profile_image", "user.profile_image", "user.profile_image_url_https"}
	case "bluesky":
		fields = []string{"author.avatar"}
	case "facebook":
		return FacebookProfilePictureURLs(record)
	case "pinterest":
		fields = []string{"pinner.imageUrl", "pinner.image_large_url", "pinner.image_medium_url", "pinner.image_small_url"}
	case "reddit":
		fields = []string{"author_icon"}
	case "deviantart":
		fields = []string{"author.usericon"}
	case "pixiv":
		fields = []string{"user.profile_image_urls.medium"}
	case "artstation":
		fields = []string{"user.large_avatar_url", "user.small_avatar_url", "userinfo.large_avatar_url", "userinfo.small_avatar_url"}
	case "imgur":
		fields = []string{"album.account.avatar", "account.avatar"}
	}
	var urls []string
	seen := make(map[string]bool)
	for _, field := range fields {
		if value := profileField(record, field); value != "" && !seen[value] {
			urls = append(urls, value)
			seen[value] = true
		}
	}
	if platform == "flickr" {
		farm := profileField(record, "owner.iconfarm")
		server := profileField(record, "owner.iconserver")
		owner := profileField(record, "owner.nsid")
		if numericProfileID.MatchString(farm) && numericProfileID.MatchString(server) && server != "0" && flickrProfileID.MatchString(owner) {
			urls = append(urls, "https://farm"+farm+".staticflickr.com/"+server+"/buddyicons/"+owner+".jpg")
		}
	}
	return urls
}

// FacebookProfilePictureURLs returns the post owner images from both actor record shapes.
func FacebookProfilePictureURLs(record map[string]any) []string {
	var urls []string
	seen := make(map[string]bool)
	for _, field := range []string{
		"short_form_video_context.video_owner.displayPicture.uri",
		"user.profilePic",
		"owner.displayPicture.uri",
		"owner.profile_picture.uri",
		"owner.profilePic",
		"video.owner.displayPicture.uri",
	} {
		if picture := profileField(record, field); picture != "" {
			stripped := utils.FacebookStripCTP(picture)
			if !seen[stripped] {
				urls = append(urls, stripped)
				seen[stripped] = true
			}
		}
	}
	return urls
}

var (
	profileHandle    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)
	profileSubdomain = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,62}$`)
	numericProfileID = regexp.MustCompile(`^[0-9]{1,24}$`)
	flickrProfileID  = regexp.MustCompile(`^[0-9]+@N[0-9]+$`)
	youtubeChannelID = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)
)

func (f ProfilePictureFetcher) lookupProfilePictureURL(ctx context.Context, platform, handle, id string, record map[string]any) string {
	handle = strings.TrimPrefix(handle, "@")
	if !profileHandle.MatchString(handle) {
		handle = ""
	}
	switch platform {
	case "instagram":
		if numericProfileID.MatchString(id) {
			return f.galleryProfilePictureURL(ctx, "https://www.instagram.com/id:"+id+"/avatar/")
		}
		if handle != "" {
			return f.galleryProfilePictureURL(ctx, "https://www.instagram.com/"+handle+"/avatar/")
		}
	case "tiktok":
		if handle != "" {
			return f.galleryProfilePictureURL(ctx, "https://www.tiktok.com/@"+handle+"/avatar")
		}
	case "facebook":
		if numericProfileID.MatchString(id) {
			return f.galleryProfilePictureURL(ctx, "https://www.facebook.com/"+id+"/avatar")
		}
	case "deviantart":
		if handle = profileField(record, "author.username"); profileHandle.MatchString(handle) {
			return f.galleryProfilePictureURL(ctx, "https://www.deviantart.com/"+handle+"/avatar")
		}
	case "pixiv":
		if id = profileField(record, "user.id"); numericProfileID.MatchString(id) {
			return f.galleryProfilePictureURL(ctx, "https://www.pixiv.net/en/users/"+id+"/avatar")
		}
	case "vsco":
		if handle != "" {
			return f.galleryProfilePictureURL(ctx, "https://vsco.co/"+handle+"/avatar")
		}
	case "tumblr":
		blog := profileField(record, "blog_name")
		if profileSubdomain.MatchString(blog) {
			return "https://api.tumblr.com/v2/blog/" + blog + ".tumblr.com/avatar/512"
		}
	case "reddit":
		if handle != "" {
			data := f.getProfileResource(ctx, "https://www.reddit.com/user/"+handle+"/about.json", 1<<20, "www.reddit.com")
			var response struct {
				Data struct {
					Icon string `json:"icon_img"`
				} `json:"data"`
			}
			if json.Unmarshal(data, &response) == nil {
				return html.UnescapeString(response.Data.Icon)
			}
		}
	case "youtube":
		if youtubeChannelID.MatchString(id) {
			avatar := f.profileOpenGraphImage(ctx, "https://www.youtube.com/channel/"+id, "www.youtube.com")
			return matchingProfileImage(avatar, "", "yt3.ggpht.com", "yt3.googleusercontent.com")
		}
	case "vimeo":
		if profileHandle.MatchString(id) {
			avatar := f.profileOpenGraphImage(ctx, "https://vimeo.com/"+id, "vimeo.com")
			return matchingProfileImage(avatar, "/portrait/", "i.vimeocdn.com")
		}
	case "newgrounds":
		if profileSubdomain.MatchString(handle) {
			host := handle + ".newgrounds.com"
			data := f.getProfileResource(ctx, "https://"+host+"/", 2<<20, host)
			z := html.NewTokenizer(bytes.NewReader(data))
			for kind := z.Next(); kind != html.ErrorToken; kind = z.Next() {
				if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
					continue
				}
				token := z.Token()
				if token.Data != "image" {
					continue
				}
				for _, attr := range token.Attr {
					if attr.Key == "href" || attr.Key == "xlink:href" {
						if avatar := matchingProfileImage(attr.Val, "/profile/", "uimg.ngfiles.com"); avatar != "" {
							return avatar
						}
					}
				}
			}
		}
	}
	return ""
}

func matchingProfileImage(rawURL, pathPrefix string, domains ...string) string {
	u, err := url.Parse(rawURL)
	if err == nil && allowedProfileURL(u, domains) && strings.HasPrefix(u.Path, pathPrefix) {
		return rawURL
	}
	return ""
}

func (f ProfilePictureFetcher) galleryProfilePictureURL(ctx context.Context, profile string) string {
	if !f.UseGalleryDL {
		return ""
	}
	cookieArgs, cleanup, err := utils.MediaCookieArgsForRun()
	if err == nil {
		defer cleanup()
	}
	args := []string{"--config-ignore", "--get-urls", "--range", "1", "--retries", "0", "-o", "cookies-update=false"}
	args = append(args, cookieArgs...)
	args = append(args, utils.MediaProxyArgs()...)
	args = append(args, utils.GalleryDlUserAgentArgs()...)
	// The caller builds a fixed platform profile URL from a validated account
	// identifier. Use the same gallery-dl execution and proxy configuration
	// as media captures, and keep extractor output out of the archive log.
	cmd := exec.CommandContext(ctx, "gallery-dl", append(args, profile)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(output)), "\n")
	return first
}

func (f ProfilePictureFetcher) profileOpenGraphImage(ctx context.Context, profile string, hosts ...string) string {
	data := f.getProfileResource(ctx, profile, 2<<20, hosts...)
	z := html.NewTokenizer(bytes.NewReader(data))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken, html.SelfClosingTagToken:
			token := z.Token()
			if token.Data != "meta" {
				continue
			}
			var property, content string
			for _, attr := range token.Attr {
				switch attr.Key {
				case "property":
					property = attr.Val
				case "content":
					content = attr.Val
				}
			}
			if property == "og:image" && content != "" {
				return content
			}
		}
	}
}

var profileImageHosts = []string{
	"cdninstagram.com", "fbcdn.net", "tiktokcdn.com", "tiktokcdn-us.com",
	"tiktokcdn-eu.com", "tiktok.com", "tiktokv.com", "ibytedtos.com", "pbs.twimg.com", "cdn.bsky.app",
	"i.pinimg.com", "redd.it", "redditstatic.com", "redditmedia.com", "staticflickr.com",
	"tumblr.com", "deviantart.net", "wixmp.com", "pximg.net", "artstation.com",
	"vsco.co", "vsco.com", "vsco.net", "i.imgur.com", "yt3.ggpht.com",
	"yt3.googleusercontent.com", "vimeocdn.com", "ngfiles.com",
}

func (f ProfilePictureFetcher) downloadProfilePicture(ctx context.Context, candidate string) *ProfilePicture {
	data := f.getProfileResource(ctx, candidate, MaxProfilePictureSize, profileImageHosts...)
	width, height, extension, contentType, ok := thumbnail.EncodedImageInfo(data)
	if !ok || width <= 0 || height <= 0 || width > 4096 || height > 4096 {
		return nil
	}
	switch extension {
	case ".avif", ".heic", ".heif":
		// The shared still-image sniffer validates the BMFF brand and dimensions.
	default:
		if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
			return nil
		}
	}
	return &ProfilePicture{Data: data, Extension: extension, ContentType: contentType}
}

func allowedProfileURL(u *url.URL, domains []string) bool {
	if u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, domain := range domains {
		if domain == "tiktok.com" {
			if strings.HasSuffix(host, ".tiktok.com") && tiktokMediaSubdomain.MatchString(host) {
				return true
			}
			continue
		}
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func (f ProfilePictureFetcher) getProfileResource(ctx context.Context, rawURL string, limit int64, domains ...string) []byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil || !allowedProfileURL(req.URL, domains) {
		return nil
	}
	transport := f.Transport
	if transport == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil // A custom default transport cannot enforce the direct dial policy.
		}
		direct := base.Clone()
		defer direct.CloseIdleConnections()
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		direct.Proxy = nil
		direct.DialTLS, direct.DialTLSContext = nil, nil
		direct.DialContext = publicProfileDialContext(net.DefaultResolver.LookupIPAddr, dialer.DialContext)
		transport = direct
	}
	setProfileRequestHeaders(req)
	client := http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 4 || !allowedProfileURL(req.URL, domains) {
			return http.ErrUseLastResponse
		}
		setProfileRequestHeaders(req)
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil
	}
	return data
}

func publicProfileDialContext(
	resolve func(context.Context, string) ([]net.IPAddr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses, err := resolve(ctx, host)
		if err != nil {
			return nil, err
		}
		lastErr := errors.New("profile destination has no public address")
		for _, candidate := range addresses {
			if candidate.Zone != "" || !utils.IsPublicIP(candidate.IP) {
				continue
			}
			// Connect to the checked address. The HTTP transport keeps the
			// original hostname for TLS verification and the Host header.
			conn, err := dial(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func setProfileRequestHeaders(req *http.Request) {
	req.Header.Set("User-Agent", "Arker/1.0 (+https://archive.hackclub.com)")
	req.Header.Del("Referer")
	if allowedProfileURL(req.URL, []string{"pximg.net"}) {
		req.Header.Set("Referer", "https://www.pixiv.net/")
	}
}
