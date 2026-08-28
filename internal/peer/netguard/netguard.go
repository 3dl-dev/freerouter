// Package netguard is the SSRF egress guard for internal/peer's discovery admission path
// (worker.go Admit): before an UNTRUSTED nostr peer ad's base_url is handed to
// onboarding.Gate — which LIVE-PROBES it over HTTP and later egresses real inference traffic
// to it — CheckBaseURL rejects a base_url that targets loopback, link-local (including the
// 169.254.169.254 cloud-metadata address), private, or unspecified address space.
//
// A peer ad's signature only proves its author holds SOME ed25519 key; it is NOT
// authorization to steer freerouter's outbound HTTP at internal infrastructure. Without this
// check, a malicious peer could publish an ad whose base_url is a cloud-metadata endpoint or
// an operator's internal network, and the gate's live probe (and any subsequently routed
// traffic) would dial it.
//
// SCOPE: this package is wired ONLY into the peer-discovery admission path
// (internal/peer/worker.go). It is deliberately NOT applied to
// internal/onboarding.validateBaseURL, the operator/static-config descriptor path — an
// operator legitimately may run a local model server (ollama, lmstudio, a self-hosted vendor)
// on a private/loopback address, and that path is trusted input, not attacker-supplied.
// Global-tightening validateBaseURL would break that legitimate use; this guard exists
// precisely so the peer path can be stricter without touching the shared validator.
package netguard

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// lookupIP resolves a hostname to its IP addresses. Overridable in tests so hostname-based
// resolution can be exercised deterministically, without depending on live DNS/network
// reachability from the test sandbox.
var lookupIP = net.LookupIP

// CheckBaseURL rejects base unless it is a well-formed http(s) URL, with no inline userinfo
// credential, whose host — or, for a hostname, EVERY address it resolves to — is a routable,
// non-private, non-loopback, non-link-local, non-unspecified address. Returns a nil error only
// when base_url is safe to hand to the live probe.
//
// For a hostname (not an IP literal) this performs a real DNS resolution (net.LookupIP) and
// rejects if ANY resolved address is disallowed — a best-effort defense against an ad that
// advertises a hostname resolving to an internal address ("DNS rebinding" style).
//
// RESIDUAL RISK (TOCTOU / DNS rebind): this check resolves the hostname once, here, before the
// live probe dials it. Nothing pins the probe's actual TCP connection to the IP(s) checked
// here — a DNS answer that changes between this check and the probe's dial (attacker-controlled
// TTL=0 records flipping the answer) can still land the probe on a disallowed address. Closing
// that gap needs connection-time IP pinning (resolve once, dial the pinned IP directly, never
// let the HTTP client re-resolve) through the whole probe/egress path — tracked as a follow-up,
// not implemented here.
func CheckBaseURL(base string) error {
	trimmed := strings.TrimSpace(base)
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("netguard: base_url %q is not a valid URL: %w", base, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("netguard: base_url %q must be http(s), got scheme %q", base, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("netguard: base_url %q embeds an inline credential — refused", base)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("netguard: base_url %q has no host", base)
	}

	// IP literal (v4 or bracketed v6): check directly, no DNS involved.
	if ip := net.ParseIP(host); ip != nil {
		if disallowed(ip) {
			return fmt.Errorf("netguard: base_url %q targets disallowed address %s", base, ip)
		}
		return nil
	}

	// Hostname: resolve and reject if ANY answer lands in disallowed space.
	ips, err := lookupIP(host)
	if err != nil {
		return fmt.Errorf("netguard: base_url %q: resolve host %q: %w", base, host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("netguard: base_url %q: host %q resolved to no addresses", base, host)
	}
	for _, ip := range ips {
		if disallowed(ip) {
			return fmt.Errorf("netguard: base_url %q: host %q resolves to disallowed address %s", base, host, ip)
		}
	}
	return nil
}

// disallowed reports whether ip falls in loopback (127.0.0.0/8, ::1), link-local unicast/
// multicast (169.254.0.0/16 incl. the 169.254.169.254 cloud-metadata IP, fe80::/10), private
// (10/8, 172.16/12, 192.168/16, fc00::/7), or unspecified (0.0.0.0, ::) space.
func disallowed(ip net.IP) bool {
	return ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsPrivate() ||
		ip.IsUnspecified()
}
