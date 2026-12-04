package cli

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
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
	url     string
	client  *http.Client
	nodes   pbconnect.NodesServiceClient
	secrets pbconnect.SecretsServiceClient
	tokens  pbconnect.TokenServiceClient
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
	conn := connect.NewClient(connecthttp.NewTransport(client, cfg.URL), bearer(cfg.Token))
	return &remoteCluster{
		url:     cfg.URL,
		client:  client,
		nodes:   pbconnect.NewNodesServiceClient(conn),
		secrets: pbconnect.NewSecretsServiceClient(conn),
		tokens:  pbconnect.NewTokenServiceClient(conn),
	}, nil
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
	if answered(err) && connect.CodeOf(err) == connect.CodeUnauthenticated {
		return fmt.Errorf("the cluster no longer accepts the token that homestead login saved: it was revoked, or the cluster was made anew. Run homestead login %s again", r.url)
	}
	return callError(r.url, err)
}

// callError returns err, from a call to the node at base, as the user is told
// it, by the codes that hold for every call of public.proto: no leader known
// for Unavailable, and the server's own message for any other code. A call
// that got no answer either reached no server, or reached one that is not a
// node of the cluster whose CA the client trusts.
func callError(base string, err error) error {
	if !answered(err) {
		if errors.As(err, new(x509.UnknownAuthorityError)) {
			return fmt.Errorf("the server at %s is not a node of the cluster you logged in to: its certificate is not from that cluster's CA, so nothing was sent to it. If the cluster was made anew, run homestead login %s again, and compare the fingerprint it shows with the one homestead status shows on a member: %w", base, base, err)
		}
		return fmt.Errorf("no answer from the cluster at %s: %w", base, err)
	}
	if connect.CodeOf(err) == connect.CodeUnavailable {
		return fmt.Errorf("the cluster knows no leader now, and this needs one: %s", message(err))
	}
	return errors.New(message(err))
}

// nodes is `homestead nodes`: it lists the cluster's nodes, as the first
// message of NodesService.Watch, the snapshot, shows them (nodes.go): with
// the leader, and every skewed pair, which no other call reports.
func (c *invocation) nodes(args []string) (err error) {
	if _, err := c.parse("nodes", args, noOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	stream, err := r.nodes.Watch(context.Background(), &pb.NodesServiceWatchRequest{})
	if err != nil {
		return r.fail(err)
	}
	defer func() { err = errors.Join(err, stream.Close()) }()
	first, err := stream.Receive()
	if err != nil {
		return r.fail(err)
	}
	snapshot := first.GetSnapshot()
	if snapshot == nil {
		return fmt.Errorf("the cluster's first Watch message is not its snapshot: %v", first)
	}
	return printNodes(c.out, snapshot)
}

// nodeOperand is the operand of the node commands.
var nodeOperand = operand{name: "ID"}

// approveNode is `homestead node approve ID [--priority PRIORITY]`: it admits
// a pending node, with the priority given, or else the one its machine
// suggests (default_priority).
func (c *invocation) approveNode(args []string) error {
	var priority priorityFlag
	id, err := c.parse("node approve", args, nodeOperand, func(flags *flag.FlagSet) {
		flags.Var(&priority, "priority", "the node's priority: prefer, normal, avoid or never")
	})
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	ctx := context.Background()
	got, err := r.nodes.Get(ctx, &pb.NodesServiceGetRequest{Id: id})
	if err != nil {
		return r.fail(err)
	}
	node := got.GetNode()
	if node.GetState() != pb.NodeState_NODE_STATE_PENDING {
		return fmt.Errorf("node %s, %q, is %s, not pending: only a pending node is approved", id, node.GetName(), stateName(node.GetState()))
	}
	if !priority.set {
		priority.value = node.GetDefaultPriority()
	}
	if _, err := r.nodes.Approve(ctx, &pb.NodesServiceApproveRequest{Id: id, Priority: priority.value}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Approved node %s, %q, at priority %s.\n", id, node.GetName(), priorityName(priority.value))
	return nil
}

// rejectNode is `homestead node reject ID`: it refuses a pending node.
func (c *invocation) rejectNode(args []string) error {
	id, err := c.parse("node reject", args, nodeOperand, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.nodes.Reject(context.Background(), &pb.NodesServiceRejectRequest{Id: id}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Rejected node %s: its machine is told, and that node can never join.\n", id)
	return nil
}

// removeNode is `homestead node remove ID`: it takes a node out of the
// cluster for good.
func (c *invocation) removeNode(args []string) error {
	id, err := c.parse("node remove", args, nodeOperand, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.nodes.Remove(context.Background(), &pb.NodesServiceRemoveRequest{Id: id})
	if err != nil {
		return r.handoffError(err)
	}
	if !resp.GetConfirmed() {
		fmt.Fprintf(c.out, "Node %s led the cluster. %s\n", id, unconfirmedHandoff)
		return nil
	}
	fmt.Fprintf(c.out, "Removed node %s.\n", id)
	return nil
}

// setNode is `homestead node set ID [--name NAME] [--priority PRIORITY]`: it
// renames a node, or changes its priority, or both, in one write.
func (c *invocation) setNode(args []string) error {
	var name string
	var named bool
	var priority priorityFlag
	id, err := c.parse("node set", args, nodeOperand, func(flags *flag.FlagSet) {
		flags.Func("name", "the node's new display name", func(s string) error {
			name, named = s, true
			return nil
		})
		flags.Var(&priority, "priority", "the node's new priority: prefer, normal, avoid or never")
	})
	if err != nil {
		return err
	}
	if !named && !priority.set {
		return usageError{errors.New("node set needs --name, --priority, or both")}
	}
	req := &pb.NodesServiceUpdateRequest{Id: id}
	if named {
		req.Name = &name
	}
	if priority.set {
		req.Priority = &priority.value
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.nodes.Update(context.Background(), req)
	if err != nil {
		return r.handoffError(err)
	}
	if !resp.GetConfirmed() {
		fmt.Fprintf(c.out, "Node %s led the cluster, and is demoted. %s\n", id, unconfirmedHandoff)
		return nil
	}
	fmt.Fprintf(c.out, "Changed node %s.\n", id)
	return nil
}

// unconfirmedHandoff says what a Remove or Update that answered confirmed
// false means (public.proto).
const unconfirmedHandoff = "The change is written, but not yet confirmed by another leader-eligible node: the old leader keeps its store until one confirms it, and finishes on its own. There is no need to retry."

// handoffError is the error of a Remove or Update that the cluster refused,
// as the user is told it: Aborted, a hand-off that timed out, changed
// nothing, and may be retried (public.proto).
func (r *remoteCluster) handoffError(err error) error {
	if answered(err) && connect.CodeOf(err) == connect.CodeAborted {
		return fmt.Errorf("the node led the cluster, and its hand-off to another leader-eligible node timed out, so nothing changed: you may retry (%s)", message(err))
	}
	return r.fail(err)
}

// setSecret is `homestead secret set NAME`: it stores the value that it reads
// from standard input, which it never shows.
func (c *invocation) setSecret(args []string) error {
	name, err := c.parse("secret set", args, operand{name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	value, err := c.readValue(fmt.Sprintf("Value of %s: ", name), "the secret's value")
	if err != nil {
		return err
	}
	if _, err := r.secrets.Set(context.Background(), &pb.SecretsServiceSetRequest{Name: name, Value: value}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Secret %s is set.\n", name)
	return nil
}

// listSecrets is `homestead secret list`: it prints the secrets' names, one
// a line.
func (c *invocation) listSecrets(args []string) error {
	if _, err := c.parse("secret list", args, noOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.secrets.ListNames(context.Background(), &pb.SecretsServiceListNamesRequest{})
	if err != nil {
		return r.fail(err)
	}
	for _, name := range resp.GetNames() {
		fmt.Fprintln(c.out, name)
	}
	return nil
}

// removeSecret is `homestead secret rm NAME`: it deletes a secret.
func (c *invocation) removeSecret(args []string) error {
	name, err := c.parse("secret rm", args, operand{name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.secrets.Delete(context.Background(), &pb.SecretsServiceDeleteRequest{Name: name}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Secret %s is deleted.\n", name)
	return nil
}

// createToken is `homestead token create NAME --scope SCOPE`: it makes an API
// token, and prints it, the only time it is shown.
func (c *invocation) createToken(args []string) error {
	var scope scopeFlag
	name, err := c.parse("token create", args, operand{name: "NAME"}, func(flags *flag.FlagSet) {
		flags.Var(&scope, "scope", "what the token allows: read, write or shell")
	})
	if err != nil {
		return err
	}
	if scope.value == pb.TokenScope_TOKEN_SCOPE_UNSPECIFIED {
		return usageError{errors.New("token create needs --scope")}
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.tokens.Create(context.Background(), &pb.TokenServiceCreateRequest{Name: name, Scope: scope.value})
	if err != nil {
		return r.fail(err)
	}
	token := resp.GetToken()
	fmt.Fprintf(c.out, "Token %q, id %s, scope %s. It is shown only this once:\n%s\n", token.GetName(), token.GetId(), scopeName(token.GetScope()), resp.GetPlaintext())
	return nil
}

// listTokens is `homestead token list`: it lists the API tokens, oldest
// first, without the tokens themselves.
func (c *invocation) listTokens(args []string) error {
	if _, err := c.parse("token list", args, noOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.tokens.List(context.Background(), &pb.TokenServiceListRequest{})
	if err != nil {
		return r.fail(err)
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSCOPE\tCREATED")
	for _, t := range resp.GetTokens() {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.GetId(), t.GetName(), scopeName(t.GetScope()), localTime(t.GetCreated()))
	}
	return tw.Flush()
}

// revokeToken is `homestead token revoke ID`: it deletes an API token.
func (c *invocation) revokeToken(args []string) error {
	id, err := c.parse("token revoke", args, operand{name: "ID"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.tokens.Revoke(context.Background(), &pb.TokenServiceRevokeRequest{Id: id}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Revoked token %s.\n", id)
	return nil
}

// priorityFlag is a --priority flag: prefer, normal, avoid or never.
type priorityFlag struct {
	value pb.Priority
	set   bool
}

func (f *priorityFlag) String() string { return priorityName(f.value) }

func (f *priorityFlag) Set(s string) error {
	v, ok := pb.Priority_value["PRIORITY_"+strings.ToUpper(s)]
	if !ok || pb.Priority(v) == pb.Priority_PRIORITY_UNSPECIFIED {
		return fmt.Errorf("the priority %q is none of prefer, normal, avoid and never", s)
	}
	f.value, f.set = pb.Priority(v), true
	return nil
}

// priorityName is p, as the tool names it: prefer, normal, avoid or never.
func priorityName(p pb.Priority) string {
	return strings.ToLower(strings.TrimPrefix(p.String(), "PRIORITY_"))
}

// scopeFlag is a --scope flag: read, write or shell.
type scopeFlag struct{ value pb.TokenScope }

func (f *scopeFlag) String() string { return scopeName(f.value) }

func (f *scopeFlag) Set(s string) error {
	v, ok := pb.TokenScope_value["TOKEN_SCOPE_"+strings.ToUpper(s)]
	if !ok || pb.TokenScope(v) == pb.TokenScope_TOKEN_SCOPE_UNSPECIFIED {
		return fmt.Errorf("the scope %q is none of read, write and shell", s)
	}
	f.value = pb.TokenScope(v)
	return nil
}

// scopeName is s, as the tool names it: read, write or shell.
func scopeName(s pb.TokenScope) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "TOKEN_SCOPE_"))
}
