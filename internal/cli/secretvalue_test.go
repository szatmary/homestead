package cli

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
)

// secretValueDaemon is a daemon whose SecretValue gives value for the secret
// name, and refuses any other as no container uses it.
func secretValueDaemon(t *testing.T, name string, value []byte) string {
	t.Helper()
	return stubDaemon(t, stubLocal{secretValue: func(asked string) ([]byte, error) {
		if asked != name {
			return nil, connect.NewError(connect.CodeNotFound, "no container on this node uses "+asked)
		}
		return value, nil
	}})
}

// homestead secret-value, which Podman runs as a container starts, writes
// the value its daemon gives, exactly, to stdout, and nothing else: no
// newline is added, and none taken away.
func TestSecretValueWritesTheValueExactly(t *testing.T) {
	value := []byte("claim-4471\n \x00\xff")
	dir := secretValueDaemon(t, "mediaserver/CLAIM_TOKEN", value)
	r := userOn(t, shortDir(t)).run("", "secret-value", "--data-dir", dir, "mediaserver/CLAIM_TOKEN")
	if r.code != 0 || r.stdout != string(value) || r.stderr != "" {
		t.Errorf("homestead secret-value = %v, want exit 0, stdout %q alone", r, value)
	}
}

// The daemon's refusal goes to stderr in its words as they come, after the
// tool's "homestead: ", with no other words and no code before them, and
// exit status 1. Nothing goes to stdout, which Podman would take as the
// value.
func TestSecretValuePrintsTheDaemonsWords(t *testing.T) {
	for _, refusal := range []*connect.Error{
		connect.NewError(connect.CodeFailedPrecondition, "the value of mediaserver/CLAIM_TOKEN is lost: set it again"),
		connect.NewError(connect.CodeUnavailable, "the secret store can't be reached now"),
		connect.NewError(connect.CodeUnavailable, "no list of containers yet"),
	} {
		dir := stubDaemon(t, stubLocal{secretValue: func(string) ([]byte, error) { return nil, refusal }})
		r := userOn(t, shortDir(t)).run("", "secret-value", "--data-dir", dir, "mediaserver/CLAIM_TOKEN")
		if want := "homestead: " + refusal.Message() + "\n"; r.code != 1 || r.stdout != "" || r.stderr != want {
			t.Errorf("with the refusal %v, homestead secret-value = %v, want exit 1, stderr %q alone", refusal, r, want)
		}
	}
}

// A daemon that does not answer is an error on stderr, and exit status 1,
// with nothing on stdout.
func TestSecretValueWithNoDaemon(t *testing.T) {
	r := userOn(t, shortDir(t)).run("", "secret-value", "--data-dir", shortDir(t), "mediaserver/CLAIM_TOKEN")
	if r.code != 1 || r.stdout != "" || !strings.HasPrefix(r.stderr, "homestead: no answer from this machine's daemon") {
		t.Errorf("with no daemon, homestead secret-value = %v, want exit 1, an error on stderr, and no stdout", r)
	}
}

// secret-value is for Podman, not for people: the usage does not list it.
func TestUsageDoesNotListSecretValue(t *testing.T) {
	if strings.Contains(Usage, "secret-value") {
		t.Errorf("the usage lists secret-value:\n%s", Usage)
	}
	if err := Command([]string{"secret-value", "--data-dir", shortDir(t)}, strings.NewReader(""), &strings.Builder{}, Env{}); !errors.As(err, new(usageError)) {
		t.Errorf("secret-value with no name = %v, want a usage error", err)
	}
}
