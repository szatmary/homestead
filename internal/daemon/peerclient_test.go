package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// Heartbeats go between every pair of nodes every 2 s: a reply asked for
// compressed costs each end more memory than the bytes it saves.
func TestHeartbeatClientAsksForNoCompression(t *testing.T) {
	encodings := make(chan string, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encodings <- r.Header.Get("Accept-Encoding")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	client := heartbeatClientOver(srv.Client(), srv.Listener.Addr().String())
	if _, err := client.Heartbeat(t.Context(), &pb.HeartbeatRequest{}); err == nil {
		t.Fatal("a 503 was no error")
	}
	if got := <-encodings; got != "" && got != "identity" {
		t.Errorf("Accept-Encoding = %q, want none", got)
	}
}
