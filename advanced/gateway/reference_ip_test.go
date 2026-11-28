package main

import (
	"net/netip"
	"testing"
)

func TestReferenceIPv6RejectsTransitionsAndZones(t *testing.T) {
	for _, raw := range []string{"2002:7f00:1::", "2002:a00:1::", "2001::1", "2001:2::1", "3fff::1", "64:ff9b::7f00:1", "2606:4700:4700::1111%eth0"} {
		if publicReferenceIP(netip.MustParseAddr(raw)) {
			t.Fatal("transition, documentation or zoned reference address accepted")
		}
	}
	for _, raw := range []string{"https://[2002:7f00:1::]/a", "https://[2606:4700:4700::1111%25eth0]/a", "https://example.com/a#"} {
		if _, err := validateReferenceURL(raw); err == nil {
			t.Fatal("unsafe reference URL accepted")
		}
	}
	if !publicReferenceIP(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Fatal("public IPv6 rejected")
	}
}
