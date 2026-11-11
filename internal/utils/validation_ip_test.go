package utils

import (
	"net"
	"testing"
)

func TestIsPublicIP(t *testing.T) {
	if IsPublicIP(nil) || IsPublicIP(net.IP{1, 2, 3}) {
		t.Fatal("invalid IP accepted as public")
	}
	for _, raw := range []string{
		"1.1.1.1",
		"8.8.8.8",
		"::ffff:1.1.1.1",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	} {
		if !IsPublicIP(net.ParseIP(raw)) {
			t.Errorf("IsPublicIP(%q) = false, want true", raw)
		}
	}
	for _, raw := range []string{
		"0.0.0.0",
		"10.0.0.1",
		"100.64.0.1",
		"127.0.0.1",
		"169.254.169.254",
		"172.16.0.1",
		"192.0.0.1",
		"192.0.2.1",
		"192.168.1.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"240.0.0.1",
		"::",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"64:ff9b::a00:1",
		"2001::1",
		"2001:db8::1",
		"2002:c000:201::",
		"fc00::1",
		"fd12:3456:789a::1",
		"fe80::1",
		"ff02::1",
	} {
		if IsPublicIP(net.ParseIP(raw)) {
			t.Errorf("IsPublicIP(%q) = true, want false", raw)
		}
	}
}
