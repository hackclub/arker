package utils

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"
)

var validate *validator.Validate

func init() {
	validate = validator.New()
}

// ValidateURL validates and sanitizes a URL to prevent SSRF attacks
// Automatically adds protocol if missing, preferring HTTPS
func ValidateURL(rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return fmt.Errorf("URL cannot be empty")
	}

	// Add protocol if missing
	finalURL, err := addProtocolIfMissing(rawURL)
	if err != nil {
		return fmt.Errorf("failed to add protocol: %v", err)
	}

	// Parse the URL
	parsedURL, err := url.Parse(finalURL)
	if err != nil {
		return fmt.Errorf("invalid URL format: %v", err)
	}

	// Check for valid scheme
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return fmt.Errorf("only HTTP and HTTPS protocols are allowed")
	}

	// Check for hostname
	if parsedURL.Hostname() == "" {
		return fmt.Errorf("URL must have a valid hostname")
	}

	// SSRF protection: Check for private/internal IP addresses
	if err := checkSSRFProtection(parsedURL.Hostname()); err != nil {
		return err
	}

	// Additional checks for malicious patterns
	if err := checkMaliciousPatterns(finalURL); err != nil {
		return err
	}

	return nil
}

// addProtocolIfMissing adds protocol to URL if missing, preferring HTTPS
func addProtocolIfMissing(rawURL string) (string, error) {
	// If URL already has a protocol, return as-is
	if strings.Contains(rawURL, "://") {
		return rawURL, nil
	}

	// Try HTTPS first
	httpsURL := "https://" + rawURL
	if isURLAccessible(httpsURL) {
		return httpsURL, nil
	}

	// Fall back to HTTP
	httpURL := "http://" + rawURL
	return httpURL, nil
}

// isURLAccessible checks if a URL is accessible via HEAD request
func isURLAccessible(url string) bool {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}

	req, err := http.NewRequest("HEAD", url, nil)
	if err != nil {
		return false
	}

	// Set a generic User-Agent to avoid bot detection
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")

	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	// Consider 2xx and 3xx status codes as accessible
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

// checkSSRFProtection prevents requests to private/internal networks
func checkSSRFProtection(hostname string) error {
	// Check for localhost variations
	if isLocalhost(hostname) {
		return fmt.Errorf("requests to localhost are not allowed")
	}

	// Resolve hostname to IP addresses
	ips, err := net.LookupIP(hostname)
	if err != nil {
		// If we can't resolve, we might want to allow it and let the request fail naturally
		// But for security, we'll be strict and reject unresolvable hostnames
		return fmt.Errorf("unable to resolve hostname: %v", err)
	}

	// Check each resolved IP
	for _, ip := range ips {
		if isPrivateIP(ip) {
			return fmt.Errorf("requests to private/internal IP addresses are not allowed")
		}
	}

	return nil
}

// isLocalhost checks for localhost variations
func isLocalhost(hostname string) bool {
	localhost := []string{
		"localhost",
		"127.0.0.1",
		"::1",
		"0.0.0.0",
	}

	for _, local := range localhost {
		if strings.EqualFold(hostname, local) {
			return true
		}
	}

	return false
}

// IsPublicIP reports whether an address can be used for direct public egress.
func IsPublicIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() {
		return false
	}
	addr, ok := unmappedAddr(ip)
	if !ok || isPrivateAddr(addr) {
		return false
	}
	if addr.Is6() && !publicIPv6Prefix.Contains(addr) {
		return false
	}
	for _, prefix := range nonPublicEgressPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func unmappedAddr(ip net.IP) (netip.Addr, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

var publicIPv6Prefix = netip.MustParsePrefix("2000::/3")

var nonPublicEgressPrefixes = []netip.Prefix{
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

var privateIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // This network
	netip.MustParsePrefix("10.0.0.0/8"),     // RFC1918
	netip.MustParsePrefix("100.64.0.0/10"),  // Shared address space
	netip.MustParsePrefix("172.16.0.0/12"),  // RFC1918
	netip.MustParsePrefix("192.168.0.0/16"), // RFC1918
	netip.MustParsePrefix("127.0.0.0/8"),    // Loopback
	netip.MustParsePrefix("169.254.0.0/16"), // Link-local
	netip.MustParsePrefix("224.0.0.0/4"),    // Multicast
	netip.MustParsePrefix("240.0.0.0/4"),    // Reserved
	netip.MustParsePrefix("::/128"),         // Unspecified
	netip.MustParsePrefix("::1/128"),        // Loopback
	netip.MustParsePrefix("fe80::/10"),      // Link-local
	netip.MustParsePrefix("fc00::/7"),       // Unique local
	netip.MustParsePrefix("ff00::/8"),       // Multicast
}

// isPrivateIP checks if an IP address is in a private/internal range
func isPrivateIP(ip net.IP) bool {
	addr, ok := unmappedAddr(ip)
	return ok && isPrivateAddr(addr)
}

func isPrivateAddr(addr netip.Addr) bool {
	for _, prefix := range privateIPPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// checkMaliciousPatterns checks for suspicious URL patterns
func checkMaliciousPatterns(rawURL string) error {
	// Convert to lowercase for pattern matching
	lower := strings.ToLower(rawURL)

	// Check for suspicious patterns
	suspiciousPatterns := []string{
		"file://",
		"ftp://",
		"gopher://",
		"dict://",
		"ldap://",
		"ldaps://",
		"telnet://",
		"ssh://",
		"sftp://",
		"tftp://",
	}

	for _, pattern := range suspiciousPatterns {
		if strings.Contains(lower, pattern) {
			return fmt.Errorf("protocol %s is not allowed", pattern)
		}
	}

	// Check for URL encoding attempts to bypass filters
	if strings.Contains(lower, "%") {
		decoded, err := url.QueryUnescape(lower)
		if err == nil && decoded != lower {
			// Recursively check the decoded URL
			return checkMaliciousPatterns(decoded)
		}
	}

	return nil
}

// ValidateArchiveRequest validates the request structure for archiving
type ArchiveRequest struct {
	URL   string   `json:"url" validate:"required"`
	Types []string `json:"types,omitempty"`
	// Force skips capture aliasing: even when a fresh capture of the same URL
	// exists, a full re-archive is performed. Admin paths always force.
	Force bool `json:"force,omitempty"`
}

func (r *ArchiveRequest) Validate() error {
	// Validate struct tags
	if err := validate.Struct(r); err != nil {
		return fmt.Errorf("validation failed: %v", err)
	}

	// Validate URL for SSRF
	if err := ValidateURL(r.URL); err != nil {
		return fmt.Errorf("URL validation failed: %v", err)
	}

	// Validate archive types if provided. Legacy names (e.g. "youtube" for
	// "yt-dlp") stay accepted so existing API clients keep working.
	for _, archiveType := range r.Types {
		if !IsValidArchiveType(archiveType) {
			return fmt.Errorf("invalid archive type: %s", archiveType)
		}
	}

	return nil
}
