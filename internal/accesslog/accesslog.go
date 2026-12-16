// Package accesslog records who made each HTTP request.
//
// archive.hackclub.com sits behind a Cloudflare tunnel, so the TCP peer
// (RemoteAddr) is the tunnel, not the client. Without this middleware Arker
// logged neither client addresses nor User-Agents, so a misbehaving crawler
// could not be identified. This middleware logs, for every
// request, the raw forwarding headers beside gin's resolved client IP, plus
// the User-Agent and Referer.
//
// The raw headers are logged as evidence only: CF-Connecting-IP and
// X-Forwarded-For are client-controlled unless the request really came
// through Cloudflare, so nothing here trusts them for access decisions.
// client_ip is gin's ClientIP(), which honors only TRUSTED_PROXIES.
//
// Credentials never reach the log: Authorization, Cookie and API-key headers
// are not logged, and query parameters whose names look secret are redacted.
package accesslog

import (
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// maxHeaderLen bounds each logged header value so a hostile client cannot
// flood the log with one request.
const maxHeaderLen = 512

// sensitiveQueryKeys are substrings of query parameter names whose values are
// replaced with "REDACTED".
var sensitiveQueryKeys = []string{
	"key", "token", "secret", "password", "passwd", "auth", "session",
	"signature", "sig", "credential", "code",
}

// Middleware logs one line per request after it completes. A nil logger uses
// slog.Default() at request time.
func Middleware(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		l := logger
		if l == nil {
			l = slog.Default()
		}
		r := c.Request
		status := c.Writer.Status()
		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("path", clean(r.URL.Path)),
			slog.Int("status", status),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			slog.Int("bytes", c.Writer.Size()),
			slog.String("client_ip", c.ClientIP()),
			slog.String("remote_addr", clean(r.RemoteAddr)),
		}
		if q := SanitizeQuery(r.URL.RawQuery); q != "" {
			attrs = append(attrs, slog.String("query", q))
		}
		for _, h := range []struct{ key, header string }{
			{"cf_connecting_ip", "CF-Connecting-IP"},
			{"x_forwarded_for", "X-Forwarded-For"},
			{"x_real_ip", "X-Real-IP"},
			{"cf_ray", "CF-Ray"},
			{"cf_ipcountry", "CF-IPCountry"},
		} {
			if v := r.Header.Get(h.header); v != "" {
				attrs = append(attrs, slog.String(h.key, clean(v)))
			}
		}
		attrs = append(attrs,
			slog.String("user_agent", clean(r.UserAgent())),
			slog.String("referer", clean(SanitizeURL(r.Referer()))),
		)
		if len(c.Errors) > 0 {
			attrs = append(attrs, slog.String("errors", clean(c.Errors.String())))
		}

		level := slog.LevelInfo
		if status >= 500 {
			level = slog.LevelError
		}
		l.LogAttrs(r.Context(), level, "HTTP request", attrs...)
	}
}

// clean truncates a value and replaces control characters so one request is
// always one log line.
func clean(s string) string {
	if len(s) > maxHeaderLen {
		s = s[:maxHeaderLen] + "…"
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

func sensitiveKey(name string) bool {
	name = strings.ToLower(name)
	for _, k := range sensitiveQueryKeys {
		if strings.Contains(name, k) {
			return true
		}
	}
	return false
}

// SanitizeQuery returns rawQuery with the values of secret-looking parameters
// replaced. Parameter order is preserved. An unparseable query is dropped
// rather than logged verbatim.
func SanitizeQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	parts := strings.Split(rawQuery, "&")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		name, _, hasValue := strings.Cut(p, "=")
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			return "[unparseable]"
		}
		if hasValue && sensitiveKey(decoded) {
			out = append(out, name+"=REDACTED")
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, "&")
}

// SanitizeURL strips credentials and redacts secret query values from a URL
// such as a Referer.
func SanitizeURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "[unparseable]"
	}
	if u.User != nil {
		u.User = url.User("REDACTED")
	}
	u.RawQuery = SanitizeQuery(u.RawQuery)
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}
