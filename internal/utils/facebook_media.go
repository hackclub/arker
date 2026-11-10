package utils

import (
	"net/url"
	"strings"
)

// FacebookStripCTP removes the CDN crop parameter to request the full image.
func FacebookStripCTP(rawURL string) string {
	if !strings.Contains(rawURL, "ctp=") {
		return rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := parsed.Query()
	q.Del("ctp")
	parsed.RawQuery = q.Encode()
	return parsed.String()
}
