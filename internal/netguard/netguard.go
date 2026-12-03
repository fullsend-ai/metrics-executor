// Package netguard restricts outbound HTTP requests to workflow-supplied URLs.
//
// Link-local (cloud metadata), unspecified, "this network" and multicast
// addresses are always refused. Loopback, RFC 1918, unique-local and CGNAT
// addresses are refused unless private endpoints are allowed. The check runs
// on the address actually dialed, so DNS rebinding and redirects cannot
// bypass it. Mirrors orgpulse's internal/netguard.
package netguard

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"
)

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func alwaysBlocked(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 0 {
		return true
	}
	return ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast()
}

func private(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || cgnat.Contains(ip)
}

// CheckIP reports whether ip may be contacted.
func CheckIP(ip net.IP, allowPrivate bool) error {
	if alwaysBlocked(ip) {
		return fmt.Errorf("endpoint must not point to a link-local, unspecified, or multicast address")
	}
	if !allowPrivate && private(ip) {
		return fmt.Errorf("endpoint must not point to a private or loopback address")
	}
	return nil
}

func proxyConfigured() bool {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// Transport returns a transport that enforces CheckIP on every dial. When an
// HTTP proxy is configured the private-address check cannot see the real
// target; the always-blocked check still applies to the proxy connection.
func Transport(allowPrivate bool, rootCAs *x509.CertPool) *http.Transport {
	dialAllowPrivate := allowPrivate || proxyConfigured()
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("unexpected dial address %q", address)
			}
			return CheckIP(ip, dialAllowPrivate)
		},
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = dialer.DialContext
	if rootCAs != nil {
		if t.TLSClientConfig == nil {
			t.TLSClientConfig = &tls.Config{RootCAs: rootCAs}
		} else {
			t.TLSClientConfig = t.TLSClientConfig.Clone()
			t.TLSClientConfig.RootCAs = rootCAs
		}
	}
	return t
}

// Client returns an HTTP client for workflow-supplied URLs.
func Client(timeout time.Duration, allowPrivate bool, rootCAs *x509.CertPool) *http.Client {
	return &http.Client{Timeout: timeout, Transport: Transport(allowPrivate, rootCAs)}
}
