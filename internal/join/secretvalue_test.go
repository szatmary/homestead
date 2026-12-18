package join_test

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/transport"
)

// secretValueOf asks l's leader, as l's worker, for the value of the
// secret name (SecretValue), and returns the value and its value ID, or the
// error.
func (l *listing) secretValueOf(t *testing.T, name string) (string, string, error) {
	t.Helper()
	resp, err := peerClient(t, l.worker, l.serverAddr).SecretValue(transport.WithPeer(t.Context(), l.server.ID), &pb.SecretValueRequest{Name: name})
	if err != nil {
		return "", "", err
	}
	return string(resp.GetValue()), resp.GetValueId(), nil
}

// wantRefused fails the test unless err is code, with the message msg, and
// holds none of values.
func wantRefused(t *testing.T, err error, code connect.Code, msg string, values ...string) {
	t.Helper()
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || cerr.Code() != code || cerr.Message() != msg {
		t.Errorf("SecretValue = %v, want %v saying %q", err, code, msg)
		return
	}
	for _, v := range values {
		if strings.Contains(cerr.Error(), v) {
			t.Errorf("SecretValue's refusal %q holds the value %q", cerr, v)
		}
	}
}

// A node that holds the store gives the value of a secret, and its value ID,
// to the caller only if a container assigned to the caller names it. It
// refuses any other: one another node's container names, and one no
// container names, whether or not a record has it. A secret the caller's
// container names that no record has is NotFound; one whose value the KV
// lost says so, in so many words; and while the KV can't be reached, it is
// Unavailable. No refusal holds a value.
func TestSecretValueAnswersOnlyForTheCallersContainers(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	kv := l.serveKV(t)
	l.writeSecret(t, kv, "app1/DB_PASSWORD", "db-9902")
	l.writeSecret(t, kv, "app2/DB_PASSWORD", "db-2718")
	l.writeSecret(t, kv, "unused", "nobody-1234")
	writeWorkloadFile(t, l.core, "app1", usingSecrets("app1/DB_PASSWORD", "app1/API_KEY"))
	writeWorkloadFile(t, l.core, "app2", usingSecrets("app2/DB_PASSWORD"))
	writeAssignment(t, l.core, "app1", l.worker.ID)
	writeAssignment(t, l.core, "app2", l.server.ID)
	values := []string{"db-9902", "db-2718", "nobody-1234"}

	value, valueID, err := l.secretValueOf(t, "app1/DB_PASSWORD")
	if want := secretValueID(t, l.core, "app1/DB_PASSWORD"); err != nil || value != "db-9902" || valueID != want {
		t.Fatalf("SecretValue of the caller's container's secret = %q under %q, %v; want %q under %q", value, valueID, err, "db-9902", want)
	}
	for _, name := range []string{"app2/DB_PASSWORD", "unused", "app3/TOKEN"} {
		_, _, err := l.secretValueOf(t, name)
		wantRefused(t, err, connect.CodePermissionDenied, "join: no container assigned to node "+l.worker.ID.String()+" names the secret "+name, values...)
	}
	_, _, err = l.secretValueOf(t, "app1/API_KEY")
	wantRefused(t, err, connect.CodeNotFound, "no secret is named app1/API_KEY", values...)

	kv.Remove(secretValueID(t, l.core, "app1/DB_PASSWORD"))
	_, _, err = l.secretValueOf(t, "app1/DB_PASSWORD")
	wantRefused(t, err, connect.CodeFailedPrecondition, "the value of app1/DB_PASSWORD is lost: set it again", values...)

	l.writeSecret(t, kv, "app1/DB_PASSWORD", "db-5517")
	kv.SetRefusal(connect.CodeUnavailable)
	_, _, err = l.secretValueOf(t, "app1/DB_PASSWORD")
	wantRefused(t, err, connect.CodeUnavailable, "the secret store can't be reached now", append(values, "db-5517")...)
}
