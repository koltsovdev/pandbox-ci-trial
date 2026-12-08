package apiconnections

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

type fixedResolver struct {
	ips     []netip.Addr
	blocked []netip.Addr
	calls   int
}

func (r *fixedResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	r.calls++
	if host == "manager.internal" {
		return r.blocked, nil
	}
	return r.ips, nil
}
func TestBaseAndRelativePathBoundaries(t *testing.T) {
	for _, raw := range []string{"http://api.example/", "https://user:pass@api.example/", "https://api.example/?query=1", "https://api.example/#", "https://api.example:2376/", "https://api.example/api/../", "https://api.example/api/%2e%2e/", "https://api.example/{{TOKEN}}", "https://api.example/\\other"} {
		if _, err := ParseBaseURL(raw); err == nil {
			t.Errorf("accepted unsafe base %q", raw)
		}
	}
	base, err := ParseBaseURL("https://api.example/api/v1/")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"https://evil.example/a", "//evil.example/a", "/../admin", "/%2e%2e/admin", "/%252e%252e/admin", "/hello/../../admin", "/hello%2f..%2f..%2fadmin", "/hello\\..\\admin", "/projects/group%2F..%2Fadmin", "/projects/group%0Aproject", "/a?token=%zz"} {
		if _, err := requestURL(base, target); err == nil {
			t.Errorf("accepted unsafe path %q", target)
		}
	}
	result, err := requestURL(base, "/search?query=a%2Fb&page=2")
	if err != nil || result.String() != "https://api.example/api/v1/search?query=a%2Fb&page=2" {
		t.Fatal(result, err)
	}
}
func TestDestinationRejectsAliasesMixedAnswersAndIPv6(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "169.254.169.254", "fe80::1", "0.0.0.0", "100.100.100.200", "ff02::1", "fd00:ec2::254", "64:ff9b::7f00:1", "2002:7f00:1::"} {
		resolver := &fixedResolver{ips: []netip.Addr{netip.MustParseAddr(raw)}}
		p := DestinationPolicy{Resolver: resolver}
		if conn, err := p.DialContext(t.Context(), "tcp", "alias.example:443"); err == nil {
			conn.Close()
			t.Errorf("accepted %s", raw)
		}
	}
	private := netip.MustParseAddr("10.42.0.5")
	if forbiddenIP(private) || forbiddenIP(netip.MustParseAddr("fd00::5")) {
		t.Fatal("trusted private API denied")
	}
	resolver := &fixedResolver{ips: []netip.Addr{private}, blocked: []netip.Addr{private}}
	p := DestinationPolicy{Resolver: resolver, BlockedEndpoints: []string{"manager.internal:443"}}
	if _, err := p.DialContext(t.Context(), "tcp", "alias.example:443"); err == nil {
		t.Fatal("control-plane DNS alias accepted")
	}
	resolver.ips = append(resolver.ips, netip.MustParseAddr("127.0.0.1"))
	p.BlockedEndpoints = nil
	if _, err := p.DialContext(t.Context(), "tcp", "api.example:443"); err == nil {
		t.Fatal("mixed forbidden address accepted")
	}
}

func TestRequestURLPreservesEncodedPathSegments(t *testing.T) {
	for _, baseURL := range []string{"https://api.example/api/v4", "https://api.example/api/v4/", "https://api.example/tenant%2Fname/api/v4/"} {
		t.Run(baseURL, func(t *testing.T) {
			base, err := ParseBaseURL(baseURL)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range []string{"/projects/group%2Fproject", "/projects/group%2fproject/issues/?page=2&filter=a%2Fb", "/files/a%3Fb"} {
				result, err := requestURL(base, target)
				if err != nil || result.String() != strings.TrimSuffix(baseURL, "/")+target {
					t.Fatalf("encoded path changed: %s, %v", result, err)
				}
			}
		})
	}
}
