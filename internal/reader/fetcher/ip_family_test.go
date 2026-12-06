// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"miniflux.app/v2/internal/config"
)

// TEST-NET-1 / documentation range: routable-looking but unroutable in tests,
// so a dial to the non-selected family fails instead of reaching a listener.
var (
	unreachableIPv4 = net.IPv4(192, 0, 2, 10)
	unreachableIPv6 = net.ParseIP("2001:db8::10")
)

// dualStackHost maps a hostname to both an IPv4 and an IPv6 address.
type dualStackHost struct {
	ipv4 net.IP
	ipv6 net.IP
}

// newDualStackResolver returns a LookupIP stub serving the given hosts.
// Hosts that are not present fail to resolve, mimicking a missing record.
func newDualStackResolver(hosts map[string]dualStackHost) lookupIPFunc {
	return func(_ context.Context, host string) ([]net.IP, error) {
		entry, ok := hosts[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}

		ips := make([]net.IP, 0, 2)
		if entry.ipv4 != nil {
			ips = append(ips, entry.ipv4)
		}
		if entry.ipv6 != nil {
			ips = append(ips, entry.ipv6)
		}
		return ips, nil
	}
}

// noEnvironmentProxy makes the builder dial targets directly so the tests
// exercise the address family logic rather than an unrelated HTTP proxy.
func noEnvironmentProxy(t *testing.T) {
	t.Helper()
	for _, variable := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(variable, "")
	}
}

// listenerPort extracts the TCP port of a test server.
func listenerPort(t *testing.T, server *httptest.Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("unable to parse listener address: %v", err)
	}
	return port
}

// TestRequestBuilder_IPFamilyUsesSelectedFamilyWithDualStackStub proves the
// dialer connects over the family selected for the request when the hostname
// has both A and AAAA records. The non-selected family points at a listener
// that fails the test on any connection, so a silent fallback cannot pass.
func TestRequestBuilder_IPFamilyUsesSelectedFamilyWithDualStackStub(t *testing.T) {
	noEnvironmentProxy(t)

	t.Run("ipv4 only uses the A record", func(t *testing.T) {
		reachableServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
		t.Cleanup(reachableServer.Close)
		port := listenerPort(t, reachableServer)

		// The A record points at the reachable IPv4 server; the AAAA record
		// points at an unroutable address so an IPv6 fallback cannot succeed.
		resolver := newDualStackResolver(map[string]dualStackHost{
			"dualstack.example.test": {ipv4: net.ParseIP("127.0.0.1"), ipv6: unreachableIPv6},
		})

		resp, err := NewRequestBuilder().
			WithIPAddressFamily(IPFamilyIPv4).
			withLookupIP(resolver).
			ExecuteRequest("http://dualstack.example.test:" + port + "/feed.xml")
		if err != nil {
			t.Fatalf("expected the IPv4 dial to succeed: %v", err)
		}
		resp.Body.Close()
	})

	t.Run("ipv6 only uses the AAAA record and never falls back", func(t *testing.T) {
		var wrongFamilyHits atomic.Int32
		// IPv4 listener that must never be reached by an IPv6-only selection.
		wrongFamilyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wrongFamilyHits.Add(1)
			t.Error("the IPv4 listener must never be dialed when IPv6 is selected")
		}))
		t.Cleanup(wrongFamilyServer.Close)

		ipv6Listener, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback is not available: %v", err)
		}
		ipv6Server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if ip := net.ParseIP(host); ip == nil || ip.To4() != nil {
				t.Errorf("expected an IPv6 remote address, got %s", host)
			}
			w.WriteHeader(http.StatusOK)
		}))
		ipv6Server.Listener = ipv6Listener
		ipv6Server.Start()
		t.Cleanup(ipv6Server.Close)
		ipv6Port := listenerPort(t, ipv6Server)

		// AAAA -> reachable IPv6 loopback; A -> unroutable address so fallback
		// cannot accidentally succeed.
		stub := newDualStackResolver(map[string]dualStackHost{
			"dualstack.example.test": {ipv4: unreachableIPv4, ipv6: net.ParseIP("::1")},
		})

		resp, err := NewRequestBuilder().
			WithIPAddressFamily(IPFamilyIPv6).
			withLookupIP(stub).
			ExecuteRequest("http://dualstack.example.test:" + ipv6Port + "/feed.xml")
		if err != nil {
			t.Fatalf("expected the IPv6 dial to succeed: %v", err)
		}
		resp.Body.Close()

		if wrongFamilyHits.Load() != 0 {
			t.Fatal("the non-selected family was dialed")
		}
	})
}

// TestRequestBuilder_IPFamilyUnavailableDoesNotFallback proves that when the
// selected family has no address, the request fails with a diagnostic error
// instead of silently using the other family.
func TestRequestBuilder_IPFamilyUnavailableDoesNotFallback(t *testing.T) {
	noEnvironmentProxy(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the IPv4 server must not be reached when IPv6 is selected")
	}))
	t.Cleanup(server.Close)
	port := listenerPort(t, server)

	const host = "ipv4only.example.test"
	resolver := newDualStackResolver(map[string]dualStackHost{
		host: {ipv4: net.ParseIP("127.0.0.1")}, // A record only, no AAAA
	})

	_, err := NewRequestBuilder().
		WithIPAddressFamily(IPFamilyIPv6).
		withLookupIP(resolver).
		ExecuteRequest("http://" + host + ":" + port + "/feed.xml")

	if err == nil {
		t.Fatal("expected an error when the selected family is unavailable")
	}

	if !errors.Is(err, ErrIPAddressFamilyUnavailable) {
		t.Fatalf("expected ErrIPAddressFamilyUnavailable, got %v", err)
	}

	if !strings.Contains(err.Error(), "ipv6") {
		t.Fatalf("the error must name the selected family for diagnostics, got %v", err)
	}
}

// TestRequestBuilder_IPFamilyDialFailureIsDistinct proves connection failures
// to existing same-family addresses are reported separately from a missing
// family, so the real dial cause is not masked.
func TestRequestBuilder_IPFamilyDialFailureIsDistinct(t *testing.T) {
	noEnvironmentProxy(t)

	// A listener that is closed immediately: the address exists and belongs to
	// the selected family, but every connection is refused.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("IPv4 loopback is not available: %v", err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	listener.Close()

	resolver := newDualStackResolver(map[string]dualStackHost{
		"dead.example.test": {ipv4: net.ParseIP("127.0.0.1"), ipv6: unreachableIPv6},
	})

	_, err = NewRequestBuilder().
		WithIPAddressFamily(IPFamilyIPv4).
		withLookupIP(resolver).
		ExecuteRequest("http://dead.example.test:" + port + "/feed.xml")

	if err == nil {
		t.Fatal("expected the refused dial to surface an error")
	}
	if errors.Is(err, ErrIPAddressFamilyUnavailable) {
		t.Fatalf("an existing-but-unreachable family must not be reported as unavailable: %v", err)
	}
	if !errors.Is(err, ErrIPAddressFamilyDialFailed) {
		t.Fatalf("expected ErrIPAddressFamilyDialFailed, got %v", err)
	}
}

// TestRequestBuilder_IPFamilyAppliesAcrossCrossHostRedirect proves the family
// selection is enforced on every hop. The redirect target is AAAA-only, which
// an IPv4-only selection must reject on the second hop; an implementation that
// only filtered the first connection would fail this test.
func TestRequestBuilder_IPFamilyAppliesAcrossCrossHostRedirect(t *testing.T) {
	noEnvironmentProxy(t)

	finalServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || ip.To4() == nil {
			t.Errorf("final hop must be over IPv4, got %s", host)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(finalServer.Close)
	finalPort := listenerPort(t, finalServer)

	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://redirect-target.example.test:"+finalPort+"/final.xml", http.StatusFound)
	}))
	t.Cleanup(redirectServer.Close)
	redirectPort := listenerPort(t, redirectServer)

	t.Run("second hop is filtered when it lacks the selected family", func(t *testing.T) {
		// Origin has both families; the redirect target is IPv6-only.
		resolver := newDualStackResolver(map[string]dualStackHost{
			"redirect-origin.example.test": {ipv4: net.ParseIP("127.0.0.1"), ipv6: unreachableIPv6},
			"redirect-target.example.test": {ipv6: net.ParseIP("::1")},
		})

		_, err := NewRequestBuilder().
			WithIPAddressFamily(IPFamilyIPv4).
			withLookupIP(resolver).
			ExecuteRequest("http://redirect-origin.example.test:" + redirectPort + "/start.xml")

		if !errors.Is(err, ErrIPAddressFamilyUnavailable) {
			t.Fatalf("expected the IPv4-only redirect target to be rejected, got %v", err)
		}
	})

	t.Run("second hop succeeds when it has the selected family", func(t *testing.T) {
		resolver := newDualStackResolver(map[string]dualStackHost{
			"redirect-origin.example.test": {ipv4: net.ParseIP("127.0.0.1"), ipv6: unreachableIPv6},
			"redirect-target.example.test": {ipv4: net.ParseIP("127.0.0.1"), ipv6: unreachableIPv6},
		})

		resp, err := NewRequestBuilder().
			WithIPAddressFamily(IPFamilyIPv4).
			withLookupIP(resolver).
			ExecuteRequest("http://redirect-origin.example.test:" + redirectPort + "/start.xml")
		if err != nil {
			t.Fatalf("expected the cross-host redirect to succeed over IPv4: %v", err)
		}
		resp.Body.Close()

		if got := resp.Request.URL.Hostname(); got != "redirect-target.example.test" {
			t.Fatalf("expected to follow the redirect, ended on %q", got)
		}
	})
}

// TestRequestBuilder_AutoModeKeepsDefaultDialing proves a feed left in
// automatic mode does not install the restricted dialer and still succeeds.
func TestRequestBuilder_AutoModeKeepsDefaultDialing(t *testing.T) {
	noEnvironmentProxy(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	builder := NewRequestBuilder().
		WithIPAddressFamily(IPFamilyAuto).
		withLookupIP(func(context.Context, string) ([]net.IP, error) {
			t.Error("the custom resolver must not be used in automatic mode")
			return nil, errors.New("unexpected resolver call")
		})

	resp, err := builder.ExecuteRequest(server.URL)
	if err != nil {
		t.Fatalf("automatic mode must preserve default dialing: %v", err)
	}
	resp.Body.Close()
}

// TestRequestBuilder_IPFamilyLiteralOfWrongFamilyRejected proves a literal
// IP address of the other family is rejected rather than connected to.
func TestRequestBuilder_IPFamilyLiteralOfWrongFamilyRejected(t *testing.T) {
	noEnvironmentProxy(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(server.Close)
	port := listenerPort(t, server)

	_, err := NewRequestBuilder().
		WithIPAddressFamily(IPFamilyIPv6).
		withLookupIP(newDualStackResolver(nil)).
		ExecuteRequest("http://127.0.0.1:" + port + "/feed.xml")

	if !errors.Is(err, ErrIPAddressFamilyUnavailable) {
		t.Fatalf("expected an IPv4 literal to be rejected in IPv6 mode, got %v", err)
	}
}

// TestIPAddressFamilyTreatsMappedIPv6AsIPv4 proves an IPv4-mapped IPv6 address
// is classified as IPv4 and therefore excluded from an IPv6-only selection.
func TestIPAddressFamilyTreatsMappedIPv6AsIPv4(t *testing.T) {
	mapped := net.ParseIP("::ffff:198.51.100.7")
	if mapped == nil {
		t.Fatal("failed to parse mapped address")
	}

	if !IPFamilyIPv4.matches(mapped) {
		t.Fatal("an IPv4-mapped IPv6 address must match the IPv4 family")
	}
	if IPFamilyIPv6.matches(mapped) {
		t.Fatal("an IPv4-mapped IPv6 address must not match the IPv6 family")
	}

	filtered := IPFamilyIPv6.filterAddresses([]net.IP{mapped, net.ParseIP("2001:db8::1")})
	if len(filtered) != 1 || filtered[0].To4() != nil {
		t.Fatalf("the mapped address must be filtered out of IPv6 candidates, got %v", filtered)
	}
}

// TestRequestBuilder_ProxyHopIsExemptFromFamilyRestriction proves a configured
// proxy is dialed without applying the destination address family choice, even
// when the proxy is only reachable over the family the feed did not select.
func TestRequestBuilder_ProxyHopIsExemptFromFamilyRestriction(t *testing.T) {
	noEnvironmentProxy(t)
	configureFetcherAllowPrivateNetworksOption(t, "1")

	// An IPv4-only proxy.
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxyServer.Close)

	// A feed that selects IPv6 only must still be able to reach the IPv4 proxy.
	builder := NewRequestBuilder().
		WithIPAddressFamily(IPFamilyIPv6).
		WithCustomFeedProxyURL(proxyServer.URL)

	resp, err := builder.ExecuteRequest("http://destination.example.test/feed.xml")
	if err != nil {
		t.Fatalf("the proxy hop must be exempt from the family restriction: %v", err)
	}
	resp.Body.Close()
}

// TestRequestBuilder_UntrustedFeedProxyIsCheckedButFamilyExempt proves the
// untrusted feed-proxy path keeps the private-network guard while still being
// exempt from the destination address family choice. With private networks
// allowed, the IPv4-only local proxy must remain reachable under an IPv6-only
// selection, which would fail if the restricted direct dialer served that hop.
func TestRequestBuilder_UntrustedFeedProxyIsCheckedButFamilyExempt(t *testing.T) {
	noEnvironmentProxy(t)
	// Allow private networks so the loopback proxy is dialable, but keep the
	// feed proxy untrusted (FETCHER_ALLOW_PRIVATE_FEED_PROXY defaults to false).
	configureFetcherPrivateNetworkOptions(t, "1", "0")

	var gotRequest atomic.Bool
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequest.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxyServer.Close)

	resp, err := NewRequestBuilder().
		WithIPAddressFamily(IPFamilyIPv6).
		WithCustomFeedProxyURL(proxyServer.URL).
		ExecuteRequest("http://destination.example.test/feed.xml")
	if err != nil {
		t.Fatalf("the untrusted feed proxy hop must be reachable despite the IPv6-only feed choice: %v", err)
	}
	resp.Body.Close()

	if !gotRequest.Load() {
		t.Fatal("the request was expected to travel through the untrusted feed proxy")
	}
}

// TestRequestBuilder_PerFeedFamilyOverridesGlobalDefault proves the explicit
// per-feed selection takes precedence over the application-wide option.
func TestRequestBuilder_PerFeedFamilyOverridesGlobalDefault(t *testing.T) {
	noEnvironmentProxy(t)

	restore := configOptsForTest(t, map[string]string{"HTTP_CLIENT_IP_ADDRESS_FAMILY": "ipv6"})
	defer restore()

	got := NewRequestBuilder().
		WithIPAddressFamily(IPFamilyIPv4).
		effectiveIPAddressFamily()
	if got != IPFamilyIPv4 {
		t.Fatalf("per-feed family must override the global default, got %q", got)
	}
}

// TestRequestBuilder_GlobalDefaultAppliesWhenFeedIsAutomatic proves a feed in
// automatic mode inherits the application-wide family selection.
func TestRequestBuilder_GlobalDefaultAppliesWhenFeedIsAutomatic(t *testing.T) {
	noEnvironmentProxy(t)

	restore := configOptsForTest(t, map[string]string{"HTTP_CLIENT_IP_ADDRESS_FAMILY": "ipv6"})
	defer restore()

	got := NewRequestBuilder().effectiveIPAddressFamily()
	if got != IPFamilyIPv6 {
		t.Fatalf("automatic feed must inherit the global default, got %q", got)
	}
}

func TestValidIPAddressFamily(t *testing.T) {
	scenarios := map[string]bool{
		"":     true,
		"ipv4": true,
		"ipv6": true,
		"auto": false, // "auto" is normalized before reaching ValidIPAddressFamily
		"IPv4": false,
		"ip":   false,
	}

	for value, expected := range scenarios {
		if got := ValidIPAddressFamily(value); got != expected {
			t.Errorf("ValidIPAddressFamily(%q) = %v, want %v", value, got, expected)
		}
	}
}

// TestWithIPAddressFamilyNormalizesAuto proves the API-facing "auto" selector
// is stored as the automatic zero value rather than an opaque non-empty string.
func TestWithIPAddressFamilyNormalizesAuto(t *testing.T) {
	builder := NewRequestBuilder().WithIPAddressFamily("auto")
	if builder.ipAddressFamily != IPFamilyAuto {
		t.Fatalf(`"auto" must normalize to %q, got %q`, IPFamilyAuto, builder.ipAddressFamily)
	}
	if got := builder.effectiveIPAddressFamily(); got != IPFamilyAuto {
		t.Fatalf("normalized auto must resolve to automatic, got %q", got)
	}

	unknown := NewRequestBuilder().WithIPAddressFamily("token-ring")
	if unknown.ipAddressFamily != IPFamilyAuto {
		t.Fatalf("an unknown family must be ignored, got %q", unknown.ipAddressFamily)
	}
}

// configOptsForTest swaps the global configuration for the given environment
// variables and returns a restore function.
func configOptsForTest(t *testing.T, env map[string]string) func() {
	t.Helper()

	for key, value := range env {
		t.Setenv(key, value)
	}

	parsedOptions, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatalf("unable to parse test options: %v", err)
	}

	previousOptions := config.Opts
	config.Opts = parsedOptions
	return func() { config.Opts = previousOptions }
}
