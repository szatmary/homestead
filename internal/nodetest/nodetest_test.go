package nodetest

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/szatmary/homestead/internal/transport"
)

// whoCalled answers with the calling node's UUID.
var whoCalled = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	id, ok := transport.NodeFromContext(r.Context())
	if !ok {
		http.Error(w, "no calling node", http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, id)
})

// call has client ask the server at addr, which is node server, who called.
func call(t *testing.T, client *http.Client, server *Node, addr string) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(transport.WithPeer(t.Context(), server.ID), http.MethodGet, "https://"+addr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, body %q", resp.StatusCode, body)
	}
	return string(body), nil
}

func TestServeNamesTheCallingNode(t *testing.T) {
	c := New(t)
	server, caller := c.AddNode(t), c.AddNode(t)
	addr := server.Serve(t, whoCalled)
	got, err := call(t, caller.Client(), server, addr)
	if err != nil {
		t.Fatal(err)
	}
	if got != caller.ID.String() {
		t.Fatalf("the server saw caller %s, want %s", got, caller.ID)
	}
}

func TestMembershipChangesReachTheServer(t *testing.T) {
	c := New(t)
	server, caller := c.AddNode(t), c.AddNode(t)
	addr := server.Serve(t, whoCalled)
	client := caller.Client()

	c.Remove(caller)
	if _, err := call(t, client, server, addr); !errors.Is(err, transport.ErrRemoved) {
		t.Fatalf("after Remove: err = %v, want transport.ErrRemoved", err)
	}
	c.Forget(caller)
	if _, err := call(t, client, server, addr); !errors.Is(err, transport.ErrNotMember) {
		t.Fatalf("after Forget: err = %v, want transport.ErrNotMember", err)
	}
	c.Approve(caller)
	if _, err := call(t, client, server, addr); err != nil {
		t.Fatalf("after Approve: %v", err)
	}
}
