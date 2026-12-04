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
	"miniflux.app/v2/internal/model"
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
	customHeaders      http.Header
	customHeaderAnchor *url.URL
	clientProxyURL     *url.URL
	clientTimeout      time.Duration
	useClientProxy     bool
	withoutRedirects   bool
	ignoreTLSErrors    bool
	disableHTTP2       bool
	disableCompression bool
	proxyRotator       *proxyrotator.ProxyRotator
	feedProxyURL       string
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
	clone.customHeaders = r.customHeaders.Clone()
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

// WithCustomHeaders registers the per-feed custom request headers. Like the
// configured Cookie, these headers are scoped to the website of siteURL (its
// host or any host sharing its registrable domain) and are stripped when a
// redirect leaves that site. Header values are treated as secrets: they are
// redacted in the outgoing-request debug log.
func (r *RequestBuilder) WithCustomHeaders(headers model.CustomHeaders, siteURL string) *RequestBuilder {
	if len(headers) == 0 {
		return r
	}

	r.customHeaders = make(http.Header, len(headers))
	for _, header := range headers {
		if header.Name == "" {
			continue
		}
		r.customHeaders.Set(header.Name, header.Value)
	}

	if parsedSiteURL, err := url.Parse(siteURL); err == nil {
		r.customHeaderAnchor = parsedSiteURL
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

	proxyDialer := &net.Dialer{
		Timeout:   10 * time.Second, // Default is 30s.
		KeepAlive: 15 * time.Second, // Default is 30s.
	}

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
	if !allowPrivateNetworks {
		directDialer.Control = func(network, address string, c syscall.RawConn) error {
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

	transport.DialContext = directDialer.DialContext
	if !allowPrivateNetworks {
		// The proxy selected for a request is a trusted hop for that request only.
		// A direct request, including a redirect to the proxy's own address, is
		// always checked.
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			route, _ := ctx.Value(proxyRouteContextKey{}).(proxyRoute)
			if route.trustedDialAddress != "" && route.trustedDialAddress == normalizeDialAddress(addr) {
				return proxyDialer.DialContext(ctx, network, addr)
			}

			return directDialer.DialContext(ctx, network, addr)
		}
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

	// Custom feed headers are credentials scoped to the feed's site. Do not
	// attach them to an initial request aimed at another site (for example an
	// entry page hosted elsewhere), and strip them when a redirect leaves
	// that site.
	customHeaderAnchor := r.customHeaderAnchor
	if customHeaderAnchor == nil {
		customHeaderAnchor = req.URL
	}
	if len(r.customHeaders) > 0 && credentialScopeAllows(customHeaderAnchor, req.URL) {
		for headerName, values := range r.customHeaders {
			req.Header[headerName] = slices.Clone(values)
		}
	}

	switch {
	case r.withoutRedirects:
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	case len(r.customHeaders) > 0:
		client.CheckRedirect = func(redirectReq *http.Request, via []*http.Request) error {
			if !credentialScopeAllows(customHeaderAnchor, redirectReq.URL) {
				for headerName := range r.customHeaders {
					redirectReq.Header.Del(headerName)
				}
			}
			return nil
		}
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
		slog.String("url", req.URL.String()),
		slog.Any("headers", r.redactedRequestHeaders(req.Header)),
		slog.Bool("without_redirects", r.withoutRedirects),
		slog.Bool("use_app_client_proxy", r.useClientProxy),
		slog.String("client_proxy_url", clientProxyURLRedacted),
		slog.Bool("ignore_tls_errors", r.ignoreTLSErrors),
		slog.Bool("disable_http2", r.disableHTTP2),
	))

	return client.Do(req)
}

// redactedRequestHeaders returns a copy of the request headers with credential
// values replaced, for logging. Besides the well-known credential headers,
// every per-feed custom header value is redacted because it may be a secret
// (for example an X-Service-Token).
func (r *RequestBuilder) redactedRequestHeaders(headers http.Header) http.Header {
	redacted := redactedHeaders(headers)
	for headerName := range r.customHeaders {
		if redacted.Get(headerName) != "" {
			redacted.Set(headerName, model.RedactedHeaderValue)
		}
	}
	return redacted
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

// credentialScopeAllows reports whether feed-scoped credentials (the custom
// request headers) may be sent to dest. The rule mirrors the registrable
// domain same-site check used for cookies: hosts sharing an eTLD+1 (for
// example feeds.example.org and www.example.org) are the same site. IP
// literals and single-label host names (such as 127.0.0.1 or localhost) are
// treated as distinct services when the port differs, so credentials cannot
// leak between two local HTTP servers listening on different ports.
func credentialScopeAllows(anchor, dest *url.URL) bool {
	if anchor == nil || dest == nil {
		return false
	}

	anchorHost := strings.ToLower(anchor.Hostname())
	destHost := strings.ToLower(dest.Hostname())
	if anchorHost == "" || destHost == "" {
		return false
	}

	anchorPort := normalizedCredentialPort(anchor)
	destPort := normalizedCredentialPort(dest)

	// Same authority (host and normalized port): always in scope.
	if anchorHost == destHost && anchorPort == destPort {
		return true
	}

	// Named domains may move between subdomains of the same registrable domain.
	if net.ParseIP(anchorHost) == nil && net.ParseIP(destHost) == nil &&
		strings.Contains(anchorHost, ".") && strings.Contains(destHost, ".") &&
		isSameSite(destHost, anchorHost) {
		return true
	}

	return false
}

// normalizedCredentialPort returns the explicit port, or the default port for
// the URL scheme, so that http://host and http://host:80 compare equal.
func normalizedCredentialPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return "443"
	case "http", "ws":
		return "80"
	default:
		return ""
	}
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
	proxyURL           *url.URL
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
	if err == nil && t.trustProxy {
		route.trustedDialAddress = normalizeProxyDialAddress(proxyURL)
	}

	return t.transport.RoundTrip(req.WithContext(context.WithValue(req.Context(), proxyRouteContextKey{}, route)))
}
