package apiconnections

import (
	"net"
	"net/url"
	"strings"
)

// Only installation control endpoints are denied. A trusted API on a different
// port of the same private host remains usable.
func InstallationPolicy(endpoints ...string) DestinationPolicy {
	blocked := []string{}
	for _, endpoint := range endpoints {
		if endpoint == "" || strings.HasPrefix(endpoint, "unix:") {
			continue
		}
		parsed, err := url.Parse(endpoint)
		hosts := endpoint
		defaultPort := ""
		if err == nil && parsed.Host != "" {
			hosts = parsed.Host
			switch parsed.Scheme {
			case "https":
				defaultPort = "443"
			case "http":
				defaultPort = "80"
			case "mongodb", "mongodb+srv":
				defaultPort = "27017"
			}
		}
		for _, entry := range strings.Split(hosts, ",") {
			host, port, e := net.SplitHostPort(entry)
			if e != nil {
				host = entry
				port = defaultPort
			}
			if port == "" {
				continue
			}
			if host == "" || host == "0.0.0.0" || host == "::" {
				addresses, _ := net.InterfaceAddrs()
				for _, address := range addresses {
					ip, _, e := net.ParseCIDR(address.String())
					if e == nil {
						blocked = append(blocked, net.JoinHostPort(ip.String(), port))
					}
				}
			} else {
				blocked = append(blocked, net.JoinHostPort(host, port))
			}
		}
	}
	return DestinationPolicy{BlockedEndpoints: blocked}
}
