package cli

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/printable"
	"github.com/szatmary/homestead/internal/transport"
)

// The remote commands (spec §5) call the public API of the node that the
// saved login names, with its token, over transport.PublicClient, which
// trusts the saved cluster CA alone: a server that shows no node certificate
// from it fails the TLS handshake, before the token is sent. Each branches
// on the Connect codes that public.proto gives its call, never on a
// message's text.

// remoteCluster is the cluster of the saved login, as the remote commands
// call it.
type remoteCluster struct {
	url       string
	hasToken  bool // false for a login to an open cluster
	client    *http.Client
	conn      *connect.Client // what the services below call over
	nodes     pbconnect.NodesServiceClient
	secrets   pbconnect.SecretsServiceClient
	workloads pbconnect.WorkloadsServiceClient
	folders   pbconnect.NetworkFoldersServiceClient
	images    pbconnect.ImagesServiceClient
	recipes   pbconnect.RecipesServiceClient
	tokens    pbconnect.TokenServiceClient
	sshKeys   pbconnect.SSHKeyServiceClient
	settings  pbconnect.SettingsServiceClient
	jobs      pbconnect.JobsServiceClient
	updates   pbconnect.UpdatesServiceClient
}

// connect returns the cluster of the saved login.
func (c *invocation) connect() (*remoteCluster, error) {
	cfg, err := loadConfig(c.env.ConfigDir)
	if err != nil {
		return nil, err
	}
	client, err := transport.PublicClient(c.env.Dialer, []byte(cfg.CACertPEM), time.Now)
	if err != nil {
		return nil, fmt.Errorf("the saved login's cluster CA: %w", err)
	}
	conn := connect.NewClient(connecthttp.NewTransport(client, cfg.URL), cfg.auth()...)
	return &remoteCluster{
		url:       cfg.URL,
		hasToken:  cfg.Token != "",
		client:    client,
		conn:      conn,
		nodes:     pbconnect.NewNodesServiceClient(conn),
		secrets:   pbconnect.NewSecretsServiceClient(conn),
		workloads: pbconnect.NewWorkloadsServiceClient(conn),
		folders:   pbconnect.NewNetworkFoldersServiceClient(conn),
		images:    pbconnect.NewImagesServiceClient(conn),
		recipes:   pbconnect.NewRecipesServiceClient(conn),
		tokens:    pbconnect.NewTokenServiceClient(conn),
		sshKeys:   pbconnect.NewSSHKeyServiceClient(conn),
		settings:  pbconnect.NewSettingsServiceClient(conn),
		jobs:      pbconnect.NewJobsServiceClient(conn),
		updates:   pbconnect.NewUpdatesServiceClient(conn),
	}, nil
}

// auth authenticates the calls of the login cfg: with its token, or with
// nothing, for a cluster that had no password.
func (cfg clientConfig) auth() []connect.ClientInterceptor {
	if cfg.Token == "" {
		return nil
	}
	return []connect.ClientInterceptor{bearer(cfg.Token)}
}

// bearer sends token with every call, as "Authorization: Bearer <token>".
func bearer(token string) connect.ClientInterceptor {
	return func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			info, ok := connect.CallInfoForClientContext(ctx)
			if !ok {
				return nil, fmt.Errorf("cli: the call to %s has no call information to send the token in", spec.Procedure)
			}
			info.RequestHeader().Set("Authorization", "Bearer "+token)
			return next(ctx, spec)
		}
	}
}

// close closes the connections to the cluster.
func (r *remoteCluster) close() { r.client.CloseIdleConnections() }

// fail returns err, from a call to the cluster, as the user is told it, when
// the call's own codes did not explain it: a token the cluster no longer
// accepts, Unauthenticated, is the one code that asks the user to log in
// again; any other is callError's.
func (r *remoteCluster) fail(err error) error {
	if a, ok := answer(err); ok && a.Code() == connect.CodeUnauthenticated {
		if !r.hasToken {
			return fmt.Errorf("the cluster has an admin password now. Run homestead login %s again", r.url)
		}
		return fmt.Errorf("the cluster no longer accepts the token that homestead login saved: it was revoked, or the cluster was made anew. Run homestead login %s again", r.url)
	}
	return callError(r.url, err)
}

// callError returns err, from a call to the node at base, as the user is told
// it, by the codes that hold for every call of public.proto: for
// Unavailable, that the cluster can't do it now, with the server's message,
// which says why, as that no leader is known; and the server's own message
// for any other code. The server's message goes through printable.Line: it
// may carry a registry's or a node's own words, with control characters or
// line breaks, which belong on one safe line in a terminal. A call that got
// no answer either reached no server, or reached one that is not a node of
// the cluster whose CA the client trusts.
func callError(base string, err error) error {
	a, ok := answer(err)
	if !ok {
		if errors.As(err, new(x509.UnknownAuthorityError)) {
			return fmt.Errorf("the server at %s is not a node of the cluster you logged in to: its certificate is not from that cluster's CA, so nothing was sent to it. If the cluster was made anew, run homestead login %s again, and compare the fingerprint it shows with the one homestead status shows on a member: %w", base, base, err)
		}
		return fmt.Errorf("no answer from the cluster at %s: %w", base, err)
	}
	if a.Code() == connect.CodeUnavailable {
		return fmt.Errorf("the cluster can't do this now: %s", printable.Line(a.Message()))
	}
	return errors.New(printable.Line(a.Message()))
}
