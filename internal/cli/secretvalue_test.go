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

// An error goes to stderr, exit status 1, naming the secret: one the daemon
// refuses, and one asked of a daemon that does not answer. Nothing goes to
// stdout, which Podman would take as the value.
func TestSecretValueErrorNamesTheSecret(t *testing.T) {
	dir := stubDaemon(t, stubLocal{secretValue: func(name string) ([]byte, error) {
		return nil, connect.NewError(connect.CodeUnavailable, "no list of containers yet")
	}})
	for what, dir := range map[string]string{"a refusal": dir, "no daemon": shortDir(t)} {
		r := userOn(t, shortDir(t)).run("", "secret-value", "--data-dir", dir, "mediaserver/CLAIM_TOKEN")
		if r.code != 1 || r.stdout != "" || !strings.HasPrefix(r.stderr, "homestead: ") || !strings.Contains(r.stderr, "mediaserver/CLAIM_TOKEN") {
			t.Errorf("with %s, homestead secret-value = %v, want exit 1, an error on stderr naming the secret, and no stdout", what, r)
		}
	}
	r := userOn(t, shortDir(t)).run("", "secret-value", "--data-dir", dir, "mediaserver/CLAIM_TOKEN")
	if !strings.Contains(r.stderr, "no list of containers yet") {
		t.Errorf("homestead secret-value = %v, want the daemon's answer on stderr", r)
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
