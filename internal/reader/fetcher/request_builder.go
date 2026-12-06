// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/proxyrotator"
	"miniflux.app/v2/internal/urllib"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const (
	defaultHTTPClientTimeout = 20 * time.Second
	defaultAcceptHeader      = "application/xml,application/atom+xml,application/rss+xml,application/rdf+xml,application/feed+json,text/html,*/*;q=0.9"
)

var (
	ErrHostnameResolution = errors.New("fetcher: unable to resolve request hostname")
	ErrPrivateNetworkHost = errors.New("fetcher: refusing to access private network host")
)

// lookupIPFunc resolves a host to its IP addresses. It is a field on the
// request builder so tests can install a deterministic dual-stack stub.
type lookupIPFunc func(ctx context.Context, host string) ([]net.IP, error)

func defaultLookupIP(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

type proxySource int

const (
	proxySourceNone proxySource = iota
	proxySourceFeed
	proxySourceApplication
	proxySourceRotator
)

type RequestBuilder struct {
	headers            http.Header
	cookie             string
	cookieSiteHost     string
	clientProxyURL     *url.URL
	clientTimeout      time.Duration
	useClientProxy     bool
	withoutRedirects   bool
	ignoreTLSErrors    bool
	disableHTTP2       bool
	disableCompression bool
	proxyRotator       *proxyrotator.ProxyRotator
	feedProxyURL       string
	ipAddressFamily    IPAddressFamily
	// lookupIP defaults to the system resolver and can be overridden in tests
	// with a deterministic dual-stack resolver stub.
	lookupIP lookupIPFunc
}

func NewRequestBuilder() *RequestBuilder {
	return &RequestBuilder{
		headers:       make(http.Header),
		clientTimeout: defaultHTTPClientTimeout,
	}
}

// Clone returns an independent copy of the builder. Mutating the copy (for
// example to disable redirects for a single request) leaves the original
// untouched.
func (r *RequestBuilder) Clone() *RequestBuilder {
	clone := *r
	clone.headers = r.headers.Clone()
	return &clone
}

func (r *RequestBuilder) WithHeader(key, value string) *RequestBuilder {
	r.headers.Set(key, value)
	return r
}

func (r *RequestBuilder) WithETag(etag string) *RequestBuilder {
	if etag != "" {
		r.headers.Set("If-None-Match", etag)
	}
	return r
}

func (r *RequestBuilder) WithLastModified(lastModified string) *RequestBuilder {
	if lastModified != "" {
		r.headers.Set("If-Modified-Since", lastModified)
	}
	return r
}

func (r *RequestBuilder) WithUserAgent(userAgent string, defaultUserAgent string) *RequestBuilder {
	if userAgent != "" {
		r.headers.Set("User-Agent", userAgent)
	} else {
		r.headers.Set("User-Agent", defaultUserAgent)
	}
	return r
}

// WithCookie sets the Cookie header for requests to the website of siteURL,
// that is its host or any host sharing its registrable domain. A cookie
// configured for a feed must not be sent to the other websites it links to.
func (r *RequestBuilder) WithCookie(cookie, siteURL string) *RequestBuilder {
	if cookie != "" {
		r.cookie = cookie
		r.cookieSiteHost = ""
		if parsedSiteURL, err := url.Parse(siteURL); err == nil {
			r.cookieSiteHost = parsedSiteURL.Hostname()
		}
	}
	return r
}

func (r *RequestBuilder) WithUsernameAndPassword(username, password string) *RequestBuilder {
	if username != "" && password != "" {
		r.headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+password)))
	}
	return r
}

func (r *RequestBuilder) WithProxyRotator(proxyRotator *proxyrotator.ProxyRotator) *RequestBuilder {
	r.proxyRotator = proxyRotator
	return r
}

func (r *RequestBuilder) WithCustomApplicationProxyURL(proxyURL *url.URL) *RequestBuilder {
	r.clientProxyURL = proxyURL
	return r
}

func (r *RequestBuilder) UseCustomApplicationProxyURL(value bool) *RequestBuilder {
	r.useClientProxy = value
	return r
}

func (r *RequestBuilder) WithCustomFeedProxyURL(proxyURL string) *RequestBuilder {
	r.feedProxyURL = proxyURL
	return r
}

// WithIPAddressFamily restricts direct destination dials of the requests built
// from this builder to one IP family, including every hop of a redirect chain.
// The connection to a configured proxy is left untouched because the proxy is
// infrastructure that may be single-stack; when a proxy is used the proxy
// performs the destination connection itself. The empty value restores the
// automatic dual-stack behavior. An invalid value is ignored so a misconfigured
// feed cannot break the whole request builder; the validator rejects it earlier.
func (r *RequestBuilder) WithIPAddressFamily(family IPAddressFamily) *RequestBuilder {
	family = normalizeIPAddressFamily(family)
	if ValidIPAddressFamily(string(family)) {
		r.ipAddressFamily = family
	}
	return r
}

// withLookupIP installs a custom resolver. It is intended for tests that need
// a deterministic dual-stack resolution result.
func (r *RequestBuilder) withLookupIP(lookup lookupIPFunc) *RequestBuilder {
	r.lookupIP = lookup
	return r
}

// effectiveIPAddressFamily resolves the address family actually enforced on
// the next request. The per-feed selection takes precedence over the global
// default so a single subscription can override the application-wide policy;
// automatic means "no restriction" and lets the operating system choose.
func (r *RequestBuilder) effectiveIPAddressFamily() IPAddressFamily {
	if r.ipAddressFamily != IPFamilyAuto {
		return r.ipAddressFamily
	}

	if config.Opts == nil {
		return IPFamilyAuto
	}

	family := IPAddressFamily(config.Opts.HTTPClientIPAddressFamily())
	if ValidIPAddressFamily(string(family)) {
		return family
	}
	return IPFamilyAuto
}

func (r *RequestBuilder) WithTimeout(timeout time.Duration) *RequestBuilder {
	r.clientTimeout = timeout
	return r
}

func (r *RequestBuilder) WithoutRedirects() *RequestBuilder {
	r.withoutRedirects = true
	return r
}

func (r *RequestBuilder) DisableHTTP2(value bool) *RequestBuilder {
	r.disableHTTP2 = value
	return r
}

func (r *RequestBuilder) IgnoreTLSErrors(value bool) *RequestBuilder {
	r.ignoreTLSErrors = value
	return r
}

func (r *RequestBuilder) WithoutCompression() *RequestBuilder {
	r.disableCompression = true
	return r
}

func (r *RequestBuilder) ExecuteRequest(requestURL string) (*http.Response, error) {
	var clientProxyURL *url.URL
	proxySource := proxySourceNone

	switch {
	case r.feedProxyURL != "":
		var err error
		clientProxyURL, err = url.Parse(r.feedProxyURL)
		if err != nil {
			return nil, fmt.Errorf(`fetcher: invalid feed proxy URL %q: %w`, r.feedProxyURL, err)
		}
		proxySource = proxySourceFeed
	case r.useClientProxy && r.clientProxyURL != nil:
		clientProxyURL = r.clientProxyURL
		proxySource = proxySourceApplication
	case r.proxyRotator != nil && r.proxyRotator.HasProxies():
		clientProxyURL = r.proxyRotator.GetNextProxy()
		proxySource = proxySourceRotator
	}

	directDialer := &net.Dialer{
		Timeout:   10 * time.Second, // Default is 30s.
		KeepAlive: 15 * time.Second, // Default is 30s.
	}

	// trustedProxyDialer connects to an explicitly trusted proxy. It never
	// carries the private-network Control check nor the address family choice.
	trustedProxyDialer := &net.Dialer{
		Timeout:   10 * time.Second, // Default is 30s.
		KeepAlive: 15 * time.Second, // Default is 30s.
	}

	// checkedProxyDialer connects to a proxy that is itself treated as an
	// untrusted destination (an untrusted feed proxy). It keeps the
	// private-network Control check, but like every proxy hop it is exempt from
	// the destination address family choice.
	checkedProxyDialer := &net.Dialer{
		Timeout:   10 * time.Second, // Default is 30s.
		KeepAlive: 15 * time.Second, // Default is 30s.
	}

	// The address family is a property of the destination, not of the proxy
	// infrastructure: a configured proxy may only be reachable over one family
	// even when the feed selects the other. The restriction is therefore
	// enforced on direct dials only. When a proxy is used, the proxy itself
	// establishes the connection to the destination, so the client cannot
	// choose that hop's family anyway. The per-feed choice wins over the global
	// default; automatic mode leaves dialing untouched and preserves the
	// operating system's Happy Eyeballs dual-stack behavior.
	ipFamily := r.effectiveIPAddressFamily()
	lookupIP := r.lookupIP
	if lookupIP == nil {
		lookupIP = defaultLookupIP
	}

	directDialContext := directDialer.DialContext
	if ipFamily != IPFamilyAuto {
		directDialContext = restrictedDialContext(directDialer, ipFamily, lookupIP)
	}
	// Proxy hops always use unrestricted dialers.
	trustedProxyDialContext := trustedProxyDialer.DialContext
	checkedProxyDialContext := checkedProxyDialer.DialContext

	// The environment proxy is resolved with httpproxy rather than
	// http.ProxyFromEnvironment, which caches the environment on first use.
	routingTransport := &proxyRoutingTransport{
		selectProxy: httpproxy.FromEnvironment().ProxyFunc(),
		trustProxy:  true,
	}

	if clientProxyURL != nil {
		allowPrivateFeedProxy := config.Opts != nil && config.Opts.FetcherAllowPrivateFeedProxy()
		routingTransport.selectProxy = func(*url.URL) (*url.URL, error) { return clientProxyURL, nil }
		routingTransport.trustProxy = proxySource != proxySourceFeed || allowPrivateFeedProxy
	}

	// Perform the private-network check inside the dialer's Control callback,
	// which fires after DNS resolution but before the TCP connection is made.
	// This eliminates TOCTOU / DNS-rebinding vulnerabilities: the resolved IP
	// that is checked is exactly the IP that will be connected to.
	allowPrivateNetworks := config.Opts == nil || config.Opts.FetcherAllowPrivateNetworks()
	privateNetworkControl := func(network, address string, c syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}

		ip := net.ParseIP(host)
		if urllib.IsNonPublicIP(ip) {
			return fmt.Errorf("%w %q", ErrPrivateNetworkHost, host)
		}

		return nil
	}

	if !allowPrivateNetworks {
		// Direct destination dials are always private-network guarded.
		directDialer.Control = privateNetworkControl
		// An untrusted feed proxy is itself checked as a destination.
		checkedProxyDialer.Control = privateNetworkControl
	}

	transport := &http.Transport{
		// A request without a route is sent directly, through the guarded dialer.
		Proxy: func(req *http.Request) (*url.URL, error) {
			route, _ := req.Context().Value(proxyRouteContextKey{}).(proxyRoute)
			return route.proxyURL, route.err
		},
		// Setting `DialContext` disables HTTP/2, this option forces the transport to try HTTP/2 regardless.
		ForceAttemptHTTP2: true,
		MaxIdleConns:      50,               // Default is 100.
		IdleConnTimeout:   10 * time.Second, // Default is 90s.
	}

	// The dialer is selected per request from its route.
	//
	//   - A trusted proxy hop uses the unrestricted trusted proxy dialer: no
	//     private network check (the proxy is an explicitly trusted hop) and no
	//     address family restriction (the proxy is infrastructure that may be
	//     single-stack).
	//   - An untrusted proxy hop, such as a feed proxy when
	//     FETCHER_ALLOW_PRIVATE_FEED_PROXY is disabled, uses the checked proxy
	//     dialer: private-network guarded but exempt from the address family
	//     choice.
	//   - Every other dial is a direct connection to the destination and goes
	//     through the family-restricted, private-network-guarded direct dialer.
	//     A redirect to the proxy's own address has no matching route and is
	//     therefore treated as a direct request and checked.
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		route, _ := ctx.Value(proxyRouteContextKey{}).(proxyRoute)
		normalizedAddr := normalizeDialAddress(addr)

		if route.trustedDialAddress != "" && route.trustedDialAddress == normalizedAddr {
			return trustedProxyDialContext(ctx, network, addr)
		}

		if route.proxyDialAddress != "" && route.proxyDialAddress == normalizedAddr {
			return checkedProxyDialContext(ctx, network, addr)
		}

		return directDialContext(ctx, network, addr)
	}

	if r.ignoreTLSErrors {
		//  Add insecure ciphers if we are ignoring TLS errors. This allows to connect to badly configured servers anyway
		ciphers := slices.Concat(tls.CipherSuites(), tls.InsecureCipherSuites())
		cipherSuites := make([]uint16, 0, len(ciphers))
		for _, cipher := range ciphers {
			cipherSuites = append(cipherSuites, cipher.ID)
		}
		transport.TLSClientConfig = &tls.Config{
			CipherSuites:       cipherSuites,
			InsecureSkipVerify: true,
		}
	}

	if r.disableHTTP2 {
		transport.ForceAttemptHTTP2 = false

		// https://pkg.go.dev/net/http#hdr-HTTP_2
		// Programs that must disable HTTP/2 can do so by setting [Transport.TLSNextProto] (for clients) or [Server.TLSNextProto] (for servers) to a non-nil, empty map.
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}

	var clientProxyURLRedacted string
	if clientProxyURL != nil {
		clientProxyURLRedacted = clientProxyURL.Redacted()
	}

	client := &http.Client{
		Timeout: r.clientTimeout,
	}

	if r.withoutRedirects {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}

	routingTransport.transport = transport
	client.Transport = routingTransport

	req, err := http.NewRequest("GET", requestURL, nil)
	if err != nil {
		return nil, err
	}

	req.Header = r.headers.Clone()
	if r.cookie != "" && isSameSite(req.URL.Hostname(), r.cookieSiteHost) {
		req.Header.Set("Cookie", r.cookie)
	}

	if r.disableCompression {
		req.Header.Set("Accept-Encoding", "identity")
	} else {
		req.Header.Set("Accept-Encoding", "br,gzip")
	}

	// Set default Accept header if not already set.
	// Note that for the media proxy requests, we need to forward the browser Accept header.
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", defaultAcceptHeader)
	}

	req.Header.Set("Connection", "close")

	slog.Debug("Making outgoing request", slog.Group("request",
		slog.String("method", req.Method),
		slog.String("url", urllib.RedactedURL(req.URL.String())),
		slog.Any("headers", redactedHeaders(req.Header)),
		slog.Bool("without_redirects", r.withoutRedirects),
		slog.Bool("use_app_client_proxy", r.useClientProxy),
		slog.String("client_proxy_url", clientProxyURLRedacted),
		slog.Bool("ignore_tls_errors", r.ignoreTLSErrors),
		slog.Bool("disable_http2", r.disableHTTP2),
		slog.String("ip_address_family", string(ipFamily)),
	))

	response, err := client.Do(req)
	return response, urllib.RedactURLInError(err)
}

// redactedHeaders returns a copy of headers with the credential values replaced, for logging.
func redactedHeaders(headers http.Header) http.Header {
	redacted := headers.Clone()
	for _, headerName := range []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Goog-Api-Key"} {
		if redacted.Get(headerName) != "" {
			redacted.Set(headerName, "<redacted>")
		}
	}
	return redacted
}

// isSameSite reports whether host and siteHost are the same host, or share the
// same registrable domain, like "www.example.org" and "feeds.example.org".
// Hosts under a public suffix, like "alice.github.io" and "bob.github.io", are
// different websites.
func isSameSite(host, siteHost string) bool {
	if host == "" || siteHost == "" {
		return false
	}

	if host == siteHost {
		return true
	}

	domain, err := registrableDomain(host)
	if err != nil {
		return false
	}

	siteDomain, err := registrableDomain(siteHost)
	if err != nil {
		return false
	}

	return domain == siteDomain
}

// registrableDomain returns the eTLD+1 of host. The public suffix list only
// matches lowercase ASCII names, so the host is converted to that form first.
// IP addresses and single-label hosts don't have one.
func registrableDomain(host string) (string, error) {
	asciiHost, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", err
	}

	return publicsuffix.EffectiveTLDPlusOne(asciiHost)
}

func normalizeDialAddress(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}

	return net.JoinHostPort(strings.ToLower(host), port)
}

func normalizeProxyDialAddress(proxyURL *url.URL) string {
	if proxyURL == nil {
		return ""
	}

	port := proxyURL.Port()
	if port == "" {
		switch strings.ToLower(proxyURL.Scheme) {
		case "", "http":
			port = "80"
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			return ""
		}
	}

	return net.JoinHostPort(strings.ToLower(proxyURL.Hostname()), port)
}

type proxyRouteContextKey struct{}

// proxyRoute is the proxy selected for a single request of a redirect chain.
type proxyRoute struct {
	proxyURL *url.URL
	// proxyDialAddress is set on every request routed through a proxy, whether
	// the proxy is trusted or not. It identifies the TCP connection to the proxy
	// itself, which is never subject to the destination address family choice.
	proxyDialAddress string
	// trustedDialAddress is set only when the proxy is a trusted hop for this
	// request. A dial matching it bypasses the private-network Control check.
	trustedDialAddress string
	err                error
}

// proxyRoutingTransport selects the proxy of each request and records it in the request context.
type proxyRoutingTransport struct {
	transport   *http.Transport
	selectProxy func(*url.URL) (*url.URL, error)
	trustProxy  bool
}

func (t *proxyRoutingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxyURL, err := t.selectProxy(req.URL)
	route := proxyRoute{proxyURL: proxyURL, err: err}
	if err == nil && proxyURL != nil {
		// Every connection to a proxy is a proxy hop that must not inherit the
		// destination's address family restriction.
		route.proxyDialAddress = normalizeProxyDialAddress(proxyURL)
		if t.trustProxy {
			route.trustedDialAddress = route.proxyDialAddress
		}
	}

	return t.transport.RoundTrip(req.WithContext(context.WithValue(req.Context(), proxyRouteContextKey{}, route)))
}
