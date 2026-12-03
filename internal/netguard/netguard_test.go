package netguard

import (
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCheckIP(t *testing.T) {
	for _, tc := range []struct {
		ip           string
		allowPrivate bool
		ok           bool
	}{
		{"8.8.8.8", false, true},
		{"169.254.169.254", true, false},
		{"0.0.0.0", true, false},
		{"224.0.0.1", true, false},
		{"fe80::1", true, false},
		{"127.0.0.1", false, false},
		{"127.0.0.1", true, true},
		{"10.1.2.3", false, false},
		{"100.64.0.1", false, false},
		{"fd00::1", false, false},
	} {
		err := CheckIP(net.ParseIP(tc.ip), tc.allowPrivate)
		if (err == nil) != tc.ok {
			t.Errorf("CheckIP(%s, %v) = %v, want ok=%v", tc.ip, tc.allowPrivate, err, tc.ok)
		}
	}
}

func TestClientRefusesLoopbackUnlessAllowed(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if resp, err := Client(5*time.Second, false, nil).Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatal("expected loopback to be refused")
	}
	resp, err := Client(5*time.Second, true, nil).Get(srv.URL)
	if err != nil {
		t.Fatalf("allowPrivate client: %v", err)
	}
	resp.Body.Close()
}

func TestClientRefusesLoopbackWhenProxyConfigured(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8080")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8080")
	t.Setenv("NO_PROXY", "127.0.0.1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if resp, err := Client(5*time.Second, false, nil).Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatal("expected loopback to be refused")
	}
}

func TestClientUsesCustomRootCAs(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	resp, err := Client(5*time.Second, true, roots).Get(srv.URL)
	if err != nil {
		t.Fatalf("custom-root client: %v", err)
	}
	resp.Body.Close()
}
