package accesslog

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

type captured struct {
	buf bytes.Buffer
}

func (c *captured) records(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(c.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not one JSON record: %q", line)
		}
		out = append(out, m)
	}
	return out
}

func newRouter(t *testing.T, trusted []string) (*gin.Engine, *captured) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cap := &captured{}
	logger := slog.New(slog.NewJSONHandler(&cap.buf, nil))
	r := gin.New()
	if err := r.SetTrustedProxies(trusted); err != nil {
		t.Fatal(err)
	}
	r.Use(Middleware(logger), gin.Recovery())
	r.GET("/git/*path", func(c *gin.Context) { c.String(http.StatusFound, "redirect") })
	r.GET("/ok", func(c *gin.Context) { c.String(http.StatusOK, "hello") })
	r.GET("/panic", func(c *gin.Context) { panic("boom") })
	return r, cap
}

func serve(r *gin.Engine, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestLogsClientIdentityForCloudflareTunneledRequest(t *testing.T) {
	// The tunnel connects from a private address that TRUSTED_PROXIES trusts.
	r, cap := newRouter(t, []string{"172.16.0.0/12"})
	req := httptest.NewRequest(http.MethodGet, "/git/abc12/info/refs?service=git-upload-pack", nil)
	req.RemoteAddr = "172.18.0.5:41234"
	req.Header.Set("CF-Connecting-IP", "203.0.113.7")
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 172.18.0.1")
	req.Header.Set("CF-Ray", "8f00000000000000-EWR")
	req.Header.Set("CF-IPCountry", "US")
	req.Header.Set("User-Agent", "ExampleBot/2.1 (+https://example.com/bot)")
	req.Header.Set("Referer", "https://archive.hackclub.com/abc12")
	serve(r, req)

	recs := cap.records(t)
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	rec := recs[0]
	want := map[string]any{
		"msg":              "HTTP request",
		"level":            "INFO",
		"method":           "GET",
		"path":             "/git/abc12/info/refs",
		"query":            "service=git-upload-pack",
		"status":           float64(302),
		"remote_addr":      "172.18.0.5:41234",
		"cf_connecting_ip": "203.0.113.7",
		"x_forwarded_for":  "203.0.113.7, 172.18.0.1",
		"cf_ray":           "8f00000000000000-EWR",
		"cf_ipcountry":     "US",
		"user_agent":       "ExampleBot/2.1 (+https://example.com/bot)",
		"referer":          "https://archive.hackclub.com/abc12",
		// The rightmost untrusted X-Forwarded-For hop.
		"client_ip": "203.0.113.7",
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %#v, want %#v", k, rec[k], v)
		}
	}
	for _, k := range []string{"duration_ms", "bytes"} {
		if _, ok := rec[k]; !ok {
			t.Errorf("missing %s", k)
		}
	}
}

func TestUntrustedPeerCannotSpoofClientIP(t *testing.T) {
	r, cap := newRouter(t, []string{"10.0.0.0/8"})
	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.RemoteAddr = "198.51.100.9:5555"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("CF-Connecting-IP", "1.2.3.4")
	serve(r, req)
	rec := cap.records(t)[0]
	if rec["client_ip"] != "198.51.100.9" {
		t.Fatalf("client_ip = %v, want the TCP peer", rec["client_ip"])
	}
	// The claimed headers are still kept as evidence.
	if rec["cf_connecting_ip"] != "1.2.3.4" || rec["x_forwarded_for"] != "1.2.3.4" {
		t.Fatalf("raw headers not logged: %v", rec)
	}
}

func TestDirectRequestWithoutProxyHeaders(t *testing.T) {
	r, cap := newRouter(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	serve(r, req)
	rec := cap.records(t)[0]
	if rec["client_ip"] != "192.0.2.1" || rec["status"] != float64(200) || rec["bytes"] != float64(5) {
		t.Fatalf("record = %v", rec)
	}
	for _, k := range []string{"cf_connecting_ip", "x_forwarded_for", "query"} {
		if _, ok := rec[k]; ok {
			t.Errorf("unexpected %s for a request without it", k)
		}
	}
	if rec["user_agent"] != "" {
		t.Errorf("user_agent = %v, want empty string", rec["user_agent"])
	}
}

func TestCredentialsNeverLogged(t *testing.T) {
	r, cap := newRouter(t, nil)
	req := httptest.NewRequest(http.MethodGet,
		"/ok?api_key=sk-live-SECRET1&token=SECRET2&page=2&X-Amz-Signature=SECRET3&password=SECRET4&q=cats", nil)
	req.Header.Set("Authorization", "Bearer SECRET5")
	req.Header.Set("Cookie", "session=SECRET6")
	req.Header.Set("X-API-Key", "SECRET7")
	req.Header.Set("Referer", "https://user:SECRET8@example.com/p?access_token=SECRET9&x=1#frag")
	serve(r, req)
	line := cap.buf.String()
	for i := 1; i <= 9; i++ {
		if strings.Contains(line, "SECRET"+string(rune('0'+i))) {
			t.Fatalf("secret %d leaked into log: %s", i, line)
		}
	}
	rec := cap.records(t)[0]
	if rec["query"] != "api_key=REDACTED&token=REDACTED&page=2&X-Amz-Signature=REDACTED&password=REDACTED&q=cats" {
		t.Fatalf("query = %v", rec["query"])
	}
	if rec["referer"] != "https://REDACTED@example.com/p?access_token=REDACTED&x=1" {
		t.Fatalf("referer = %v", rec["referer"])
	}
}

func TestHostileHeadersStayOnOneBoundedLine(t *testing.T) {
	// Use a text handler, the production format, to check line integrity.
	var buf bytes.Buffer
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Middleware(slog.New(slog.NewTextHandler(&buf, nil))))
	r.GET("/ok", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.Header["User-Agent"] = []string{"evil\nlevel=ERROR msg=forged " + strings.Repeat("A", 5000)}
	serve(r, req)
	out := strings.TrimRight(buf.String(), "\n")
	if strings.Count(out, "\n") != 0 {
		t.Fatalf("log spans multiple lines: %q", out)
	}
	if len(out) > 2000 {
		t.Fatalf("log line is %d bytes; header was not truncated", len(out))
	}
	if !strings.Contains(out, "user_agent=") {
		t.Fatalf("user_agent missing: %s", out)
	}
}

func TestServerErrorsLogAtErrorLevel(t *testing.T) {
	r, cap := newRouter(t, nil)
	serve(r, httptest.NewRequest(http.MethodGet, "/panic", nil))
	recs := cap.records(t)
	if len(recs) != 1 || recs[0]["status"] != float64(500) || recs[0]["level"] != "ERROR" {
		t.Fatalf("records = %v", recs)
	}
}

func TestSanitizeQuery(t *testing.T) {
	cases := map[string]string{
		"":                             "",
		"a=1&b=2":                      "a=1&b=2",
		"service=git-upload-pack":      "service=git-upload-pack",
		"API_KEY=x":                    "API_KEY=REDACTED",
		"session_id=abc&x=":            "session_id=REDACTED&x=",
		"flag&token=t":                 "flag&token=REDACTED",
		"%74oken=t":                    "%74oken=REDACTED",
		"short_id=abc12&code=oauth123": "short_id=abc12&code=REDACTED",
		"%zz=1":                        "[unparseable]",
	}
	for in, want := range cases {
		if got := SanitizeQuery(in); got != want {
			t.Errorf("SanitizeQuery(%q) = %q, want %q", in, got, want)
		}
	}
}
