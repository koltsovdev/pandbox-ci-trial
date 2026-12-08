package apiconnections

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// Docker daemon API ports are never a destination, whatever the host.
func dockerDaemonPort(port string) bool { return port == "2375" || port == "2376" }

func ParseBaseURL(raw string) (*url.URL, error) {
	if len(raw) > MaxBaseURLBytes || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(raw, "{}\\#") {
		return nil, ErrInvalid
	}
	u, err := url.Parse(raw)
	if err != nil || !plainHTTPSOrigin(u) || !allowedHost(u) {
		return nil, ErrInvalid
	}
	if err := safePath(u.EscapedPath()); err != nil {
		return nil, err
	}
	return u, nil
}

// A base URL names an HTTPS host and path only: no credentials, query or fragment.
func plainHTTPSOrigin(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == ""
}
func allowedHost(u *url.URL) bool {
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && forbiddenIP(ip) {
		return false
	}
	port := u.Port()
	if port == "" {
		return true
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && !dockerDaemonPort(strconv.Itoa(n))
}
func safePath(raw string) error {
	decoded, err := url.PathUnescape(raw)
	if err != nil || strings.ContainsAny(decoded, "\\%{}") || strings.IndexFunc(decoded, unicode.IsControl) >= 0 || strings.Contains(decoded, "//") {
		return ErrInvalid
	}
	for _, segment := range strings.Split(decoded, "/") {
		if segment == "." || segment == ".." {
			return ErrInvalid
		}
	}
	return nil
}
func requestURL(base *url.URL, target string) (*url.URL, error) {
	u, err := url.ParseRequestURI(target)
	if err != nil || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || u.IsAbs() || u.Host != "" || u.Fragment != "" || safePath(u.EscapedPath()) != nil {
		return nil, ErrInvalid
	}
	if _, e := url.QueryUnescape(u.RawQuery); e != nil {
		return nil, ErrInvalid
	}
	result := *base
	result.RawPath = strings.TrimSuffix(base.EscapedPath(), "/") + u.EscapedPath()
	result.Path, err = url.PathUnescape(result.RawPath)
	if err != nil {
		return nil, ErrInvalid
	}
	result.RawQuery = u.RawQuery
	result.ForceQuery = u.ForceQuery
	return &result, nil
}

// DestinationPolicy resolves once and dials the verified address directly.
// Private HTTPS APIs are allowed. Installation endpoints and metadata are not.
type DestinationPolicy struct {
	Resolver interface {
		LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
	}
	BlockedEndpoints []string
}

func forbiddenIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip == netip.MustParseAddr("fd00:ec2::254") {
		return true
	}
	return !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) || netip.MustParsePrefix("0.0.0.0/8").Contains(ip) || netip.MustParsePrefix("2001::/32").Contains(ip) || netip.MustParsePrefix("2002::/16").Contains(ip) || netip.MustParsePrefix("64:ff9b::/96").Contains(ip)
}
func (p DestinationPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || dockerDaemonPort(port) {
		return nil, ErrDestinationDenied
	}
	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, errors.New("destination_dns_failed")
	}
	blocked := map[netip.Addr]bool{}
	for _, endpoint := range p.BlockedEndpoints {
		name, blockedPort, e := net.SplitHostPort(endpoint)
		if e != nil {
			return nil, errors.New("destination_policy_unavailable")
		}
		if blockedPort != port {
			continue
		}
		if strings.EqualFold(strings.TrimSuffix(host, "."), strings.TrimSuffix(name, ".")) {
			return nil, ErrDestinationDenied
		}
		addresses, e := resolver.LookupNetIP(ctx, "ip", name)
		if e != nil {
			return nil, errors.New("destination_policy_unavailable")
		}
		for _, ip := range addresses {
			blocked[ip.Unmap()] = true
		}
	}
	for _, ip := range ips {
		if forbiddenIP(ip) || blocked[ip.Unmap()] {
			return nil, ErrDestinationDenied
		}
	}
	var dialer net.Dialer
	for _, ip := range ips {
		conn, e := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if e == nil {
			return conn, nil
		}
	}
	return nil, errors.New("destination_connect_failed")
}
