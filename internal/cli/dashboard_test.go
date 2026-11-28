package cli

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsEyrieDashboardRunningIPv6Address(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()

	port := listener.Addr().(*net.TCPAddr).Port
	if !isEyrieDashboardRunning("::1", port) {
		t.Fatal("dashboard probe did not reach the IPv6 server")
	}
}
