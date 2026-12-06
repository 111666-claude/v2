// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fetcher // import "miniflux.app/v2/internal/reader/fetcher"

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// IPAddressFamily selects which IP address family the fetcher is allowed
// to dial. The zero value is IPFamilyAuto, which keeps the operating
// system's default dual-stack behavior.
type IPAddressFamily string

const (
	// IPFamilyAuto lets the operating system choose between IPv4 and IPv6.
	IPFamilyAuto IPAddressFamily = ""
	// IPFamilyIPv4 only allows connections to IPv4 addresses.
	IPFamilyIPv4 IPAddressFamily = "ipv4"
	// IPFamilyIPv6 only allows connections to IPv6 addresses.
	IPFamilyIPv6 IPAddressFamily = "ipv6"
)

var (
	// ErrIPAddressFamilyUnavailable is returned when DNS does not return any
	// address of the family selected for the request. The other family is
	// never tried silently: the caller gets a diagnostic error instead.
	ErrIPAddressFamilyUnavailable = errors.New("fetcher: no address of the selected IP address family is available")

	// ErrIPAddressFamilyDialFailed is returned when the selected family had
	// usable addresses but every connection attempt failed. It wraps the
	// concrete dial errors, which may include a private-network rejection, so
	// those causes remain discoverable with errors.Is.
	ErrIPAddressFamilyDialFailed = errors.New("fetcher: unable to dial any address of the selected IP address family")
)

// ValidIPAddressFamily reports whether value is a supported address family
// selector. The empty string is accepted as the automatic default.
func ValidIPAddressFamily(value string) bool {
	switch IPAddressFamily(value) {
	case IPFamilyAuto, IPFamilyIPv4, IPFamilyIPv6:
		return true
	default:
		return false
	}
}

// normalizeIPAddressFamily maps the explicit "auto" selector to the empty
// automatic value and leaves the other selectors untouched.
func normalizeIPAddressFamily(family IPAddressFamily) IPAddressFamily {
	if family == "auto" {
		return IPFamilyAuto
	}
	return family
}

// matches reports whether ip belongs to the selected family.
func (family IPAddressFamily) matches(ip net.IP) bool {
	switch family {
	case IPFamilyIPv4:
		return ip.To4() != nil
	case IPFamilyIPv6:
		// IPv4-mapped IPv6 addresses are still IPv4 destinations.
		return ip.To4() == nil && ip.To16() != nil
	default:
		return true
	}
}

// filterAddresses keeps only the IPs belonging to the selected family. In
// automatic mode every resolved address is returned unchanged.
func (family IPAddressFamily) filterAddresses(ips []net.IP) []net.IP {
	if family == IPFamilyAuto {
		return ips
	}

	filtered := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if family.matches(ip) {
			filtered = append(filtered, ip)
		}
	}
	return filtered
}

// network returns the dial network constrained to the selected family. The
// transport only dials TCP; keeping the original network in automatic mode
// preserves the default dual-stack behavior.
func (family IPAddressFamily) network(network string) string {
	if family == IPFamilyAuto {
		return network
	}

	switch family {
	case IPFamilyIPv4:
		return "tcp4"
	case IPFamilyIPv6:
		return "tcp6"
	default:
		return network
	}
}

// restrictedDialContext returns a dial function that resolves the host, keeps
// only the addresses of the selected family, and dials those addresses in
// order. When the resolver returns no address of the family, or the host is a
// literal of the other family, ErrIPAddressFamilyUnavailable is returned and
// the other family is never tried. Each dial still goes through dialer, so the
// private-network Control check runs on the exact address that is connected.
func restrictedDialContext(dialer *net.Dialer, family IPAddressFamily, lookupIP lookupIPFunc) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("fetcher: unable to parse address %q: %w", addr, err)
		}

		var candidates []net.IP
		if literalIP := net.ParseIP(host); literalIP != nil {
			candidates = []net.IP{literalIP}
		} else {
			ips, err := lookupIP(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("%w: unable to resolve host %q: %w", ErrHostnameResolution, host, err)
			}
			candidates = ips
		}

		candidates = family.filterAddresses(candidates)
		if len(candidates) == 0 {
			return nil, fmt.Errorf("%w: host %q has no %s address", ErrIPAddressFamilyUnavailable, host, family)
		}

		dialNetwork := family.network(network)
		var dialErrors []error
		for _, ip := range candidates {
			conn, err := dialer.DialContext(ctx, dialNetwork, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			dialErrors = append(dialErrors, err)
		}

		// Addresses of the selected family existed, but none could be reached.
		// This is a connection failure rather than a missing family, so it must
		// not masquerade as ErrIPAddressFamilyUnavailable.
		return nil, fmt.Errorf("%w: host %q: %w", ErrIPAddressFamilyDialFailed, host, errors.Join(dialErrors...))
	}
}
