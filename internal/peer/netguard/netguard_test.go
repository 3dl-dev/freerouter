package netguard

// GROUND SOURCE for the peer-discovery SSRF guard (release-gate sweep finding): reject a
// peer-supplied base_url that targets loopback/link-local/private/unspecified address space,
// allow a genuinely public one through. Expected allow/reject is HAND-SPECIFIED per address
// below, not derived from the function under test.

import (
	"errors"
	"net"
	"testing"
)

// TestCheckBaseURL_IPLiteralAddresses is DONE-CONDITIONS (a)/(b)/(c): each disallowed address
// class from the sweep finding is rejected, and a genuinely public address is allowed through.
// No DNS involved — these are all IP literals in the URL, so real, deterministic, no network
// dependency.
func TestCheckBaseURL_IPLiteralAddresses(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		wantOK  bool
	}{
		// (a) the cloud-metadata address — the sweep finding's headline case.
		{"aws_gcp_azure_metadata", "http://169.254.169.254/latest/meta-data/", false},
		{"link_local_other", "http://169.254.1.1:8080/v1", false},
		{"link_local_v6", "http://[fe80::1]/v1", false},

		// (b) loopback, private ranges, IPv6 loopback.
		{"loopback_v4", "http://127.0.0.1:8080/v1", false},
		{"loopback_v4_high", "https://127.0.0.5/v1", false},
		{"loopback_v6", "http://[::1]:8080/v1", false},
		{"private_10", "http://10.1.2.3/v1", false},
		{"private_172_16", "http://172.16.0.5/v1", false},
		{"private_172_31", "https://172.31.255.254/v1", false},
		{"private_192_168", "http://192.168.1.5/v1", false},
		{"private_v6_ula", "http://[fc00::1]/v1", false},
		{"unspecified_v4", "http://0.0.0.0:8080/v1", false},
		{"unspecified_v6", "http://[::]:8080/v1", false},

		// Boundary: 172.32.x.x is OUTSIDE the 172.16/12 private range — must be allowed.
		{"just_outside_172_16_slash_12", "https://172.32.0.1/v1", true},
		// Boundary: 169.253.x.x is just below 169.254/16 — must be allowed.
		{"just_below_169_254", "https://169.253.255.255/v1", true},

		// (c) genuinely public addresses — allowed through. Real, well-known IPs so this is a
		// real check, not a stub; no DNS lookup needed for an IP literal so this stays
		// network-independent.
		{"public_dns_google", "https://8.8.8.8/v1/chat/completions", true},
		{"public_dns_cloudflare", "http://1.1.1.1:80/v1", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckBaseURL(c.baseURL)
			if c.wantOK && err != nil {
				t.Errorf("CheckBaseURL(%q) = %v, want allowed (nil)", c.baseURL, err)
			}
			if !c.wantOK && err == nil {
				t.Errorf("CheckBaseURL(%q) = nil, want rejected", c.baseURL)
			}
		})
	}
}

// TestCheckBaseURL_SchemeAndUserinfo covers the non-address rejection reasons: non-http(s)
// scheme and an inline userinfo credential (the same shape onboarding.validateBaseURL already
// refuses on the operator path — this guard refuses it independently on the peer path too).
func TestCheckBaseURL_SchemeAndUserinfo(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
	}{
		{"ftp_scheme", "ftp://8.8.8.8/v1"},
		{"file_scheme", "file:///etc/passwd"},
		{"no_scheme", "8.8.8.8/v1"},
		{"userinfo_credential", "http://user:pass@8.8.8.8/v1"},
		{"empty", ""},
		{"malformed", "http://%zz"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := CheckBaseURL(c.baseURL); err == nil {
				t.Errorf("CheckBaseURL(%q) = nil, want rejected", c.baseURL)
			}
		})
	}
}

// TestCheckBaseURL_HostnameResolution exercises the hostname (non-IP-literal) path: a real
// DNS.LookupIP call the production code makes. lookupIP is swapped for a deterministic fake so
// this is not flaky against live DNS/network reachability from the test sandbox, while still
// proving the resolve-then-check logic: a hostname resolving entirely to public IPs is
// allowed, and a hostname resolving to EVEN ONE disallowed IP (the DNS-rebind-style attack the
// package doc calls out) is rejected — proving the "ANY resolved IP disallowed -> reject"
// requirement, not just the first one.
func TestCheckBaseURL_HostnameResolution(t *testing.T) {
	orig := lookupIP
	defer func() { lookupIP = orig }()

	t.Run("public_hostname_allowed", func(t *testing.T) {
		lookupIP = func(host string) ([]net.IP, error) {
			if host != "api.example.com" {
				t.Fatalf("resolved unexpected host %q", host)
			}
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("2606:2800:220:1:248:1893:25c8:1946")}, nil
		}
		if err := CheckBaseURL("https://api.example.com/v1/chat/completions"); err != nil {
			t.Errorf("CheckBaseURL(public hostname) = %v, want allowed", err)
		}
	})

	t.Run("hostname_resolving_to_metadata_ip_rejected", func(t *testing.T) {
		// A DNS-rebind-style ad: the hostname is not itself an IP literal, but ONE of its
		// resolved addresses is the cloud-metadata IP. Every address must be checked, not just
		// the first.
		lookupIP = func(host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("169.254.169.254")}, nil
		}
		if err := CheckBaseURL("https://sneaky.example.com/v1"); err == nil {
			t.Error("CheckBaseURL(hostname resolving partly to metadata IP) = nil, want rejected")
		}
	})

	t.Run("hostname_resolving_to_loopback_rejected", func(t *testing.T) {
		lookupIP = func(host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}
		if err := CheckBaseURL("http://attacker-controlled.example/v1"); err == nil {
			t.Error("CheckBaseURL(hostname resolving to loopback) = nil, want rejected")
		}
	})

	t.Run("resolution_failure_rejected", func(t *testing.T) {
		wantErr := errors.New("no such host")
		lookupIP = func(host string) ([]net.IP, error) { return nil, wantErr }
		err := CheckBaseURL("https://does-not-resolve.example/v1")
		if err == nil {
			t.Fatal("CheckBaseURL(unresolvable hostname) = nil, want rejected")
		}
		if !errors.Is(err, wantErr) {
			t.Errorf("CheckBaseURL error = %v, want it to wrap %v", err, wantErr)
		}
	})
}
