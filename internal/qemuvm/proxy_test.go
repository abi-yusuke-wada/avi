package qemuvm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestHTTPSProxyRejectsPrivateAndNonHTTPSDestinations(t *testing.T) {
	for _, address := range []string{
		"127.0.0.1:443",
		"10.0.2.2:443",
		"169.254.169.254:443",
		"100.100.100.200:443",
		"172.16.0.1:443",
		"192.168.1.1:443",
		"[::1]:443",
		"[::ffff:127.0.0.1]:443",
	} {
		request := httptest.NewRequest(http.MethodConnect, address, nil)
		response := httptest.NewRecorder()
		connectHTTPS(context.Background(), nil, response, request)
		if response.Code != http.StatusBadGateway {
			t.Errorf("CONNECT %s returned %d, want %d", address, response.Code, http.StatusBadGateway)
		}
	}
	for _, method := range []string{http.MethodConnect, http.MethodGet} {
		request := httptest.NewRequest(method, "http://example.com:80", nil)
		response := httptest.NewRecorder()
		connectHTTPS(context.Background(), nil, response, request)
		if response.Code != http.StatusForbidden {
			t.Errorf("%s to port 80 returned %d, want %d", method, response.Code, http.StatusForbidden)
		}
	}
	if !isPublicIPv4(netip.MustParseAddr("1.1.1.1")) {
		t.Error("public IPv4 address rejected")
	}
}
