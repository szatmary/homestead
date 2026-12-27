package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/transport"
)

// passwordPrompt asks for the admin password; login writes it only once the
// cluster's CA is confirmed.
const passwordPrompt = "Admin password: "

// login is `homestead login URL [--ca-fingerprint FINGERPRINT]`, which trusts
// the cluster at URL as spec §5 says, in this order:
//  1. it fetches ClusterService.Info, without verifying the server, as
//     nothing yet says what to verify it against;
//  2. it prints the fingerprint of the cluster CA certificate that came;
//  3. it asks the user to confirm it, by typing yes, or matches it against
//     --ca-fingerprint;
//  4. only then, if the cluster has an admin password, does it ask for it,
//     which it sends, as every later call, over a client that trusts that CA
//     alone.
//
// With the password it opens a session, makes a write token named after this
// machine (tokenName), saves it with the URL and the CA (config.go), and
// ends the session (session.go). No token is left live that nobody holds:
// one that cannot be saved is revoked, and the token of the login that this
// one replaces, on the same cluster, is revoked with the new one.
func (c *invocation) login(args []string) error {
	var expected string
	arg, err := c.parse("login", args, Operand{Name: "URL"}, func(flags *flag.FlagSet) {
		flags.StringVar(&expected, "ca-fingerprint", "", "the cluster CA's fingerprint, which login then does not ask to confirm")
	})
	if err != nil {
		return err
	}
	base, err := clusterURL(arg)
	if err != nil {
		return err
	}
	host, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read this machine's hostname, which names the token: %w", err)
	}
	info, err := c.unverifiedInfo(base)
	if err != nil {
		return err
	}
	caPEM := []byte(info.GetCaCertPem())
	fingerprint, err := ca.Fingerprint(caPEM)
	if err != nil {
		return fmt.Errorf("the server at %s sent a cluster CA certificate that does not parse: %w", base, err)
	}
	client, err := transport.PublicClient(c.env.Dialer, caPEM, time.Now)
	if err != nil {
		return fmt.Errorf("the server at %s sent a certificate that is no cluster CA: %w", base, err)
	}
	defer client.CloseIdleConnections()
	if err := c.confirm(fingerprint, expected); err != nil {
		return err
	}
	status, err := pbconnect.NewSetupServiceClient(connect.NewClient(connecthttp.NewTransport(client, base))).Status(context.Background(), &pb.SetupServiceStatusRequest{})
	if err != nil {
		return callError(base, err)
	}
	// A cluster with no password allows every call, and makes no token.
	if !status.GetPasswordSet() {
		replaced, replacedErr := loadConfig(c.env.ConfigDir) // read before the new login takes its place
		saved := clientConfig{URL: base, CACertPEM: string(caPEM)}
		path, err := saveConfig(c.env.ConfigDir, saved)
		if err != nil {
			return err
		}
		fmt.Fprintf(c.out, "Logged in to the cluster at %s, which has no admin password, so no token is needed. Saved in %s.\n", base, path)
		return c.retire(client, saved, fingerprint, replaced, replacedErr)
	}
	password, err := c.readHidden(passwordPrompt, "the admin password")
	if err != nil {
		return err
	}
	replaced, replacedErr := loadConfig(c.env.ConfigDir) // read before the new login takes its place

	s, err := openSession(client, base, password)
	if err != nil {
		return err
	}
	token, err := s.createToken(tokenName(host))
	if err != nil {
		return err
	}
	saved := clientConfig{URL: base, Token: token.GetPlaintext(), TokenID: token.GetToken().GetId(), CACertPEM: string(caPEM)}
	path, err := saveConfig(c.env.ConfigDir, saved)
	if err != nil {
		return errors.Join(err, s.revoke(saved.TokenID), s.end())
	}
	fmt.Fprintf(c.out, "Logged in to the cluster at %s. Its write token %q, id %s, is saved in %s.\n", base, token.GetToken().GetName(), saved.TokenID, path)
	if err := errors.Join(s.end(), c.retire(client, saved, fingerprint, replaced, replacedErr)); err != nil {
		return fmt.Errorf("the login succeeded, and its token is saved, but: %w", err)
	}
	return nil
}

// retire deals with the token of replaced, the saved login that saved
// replaces, which loadConfig read with the error replacedErr:
//   - none saved, os.ErrNotExist, has no token;
//   - a login to the same cluster as saved, whose CA's fingerprint is
//     fingerprint, has its token revoked, with saved's token, over client;
//   - a login to another cluster keeps its token, which retire names.
func (c *invocation) retire(client *http.Client, saved clientConfig, fingerprint string, replaced clientConfig, replacedErr error) error {
	switch {
	case errors.Is(replacedErr, os.ErrNotExist), replacedErr == nil && replaced.TokenID == "":
		return nil
	case replacedErr != nil:
		return fmt.Errorf("the saved login that this one replaces could not be read, so any token it held is not revoked: %w", replacedErr)
	}
	same, err := ca.Fingerprint([]byte(replaced.CACertPEM))
	if err != nil {
		return fmt.Errorf("the saved login that this one replaces holds a cluster CA that does not parse, so its token, id %s, is not revoked: %w", replaced.TokenID, err)
	}
	if same != fingerprint {
		fmt.Fprintf(c.out, "The login this one replaces was to another cluster, at %s: its token there, id %s, is not revoked.\n", replaced.URL, replaced.TokenID)
		return nil
	}
	tokens := pbconnect.NewTokenServiceClient(connect.NewClient(connecthttp.NewTransport(client, saved.URL), saved.auth()...))
	_, err = tokens.Revoke(context.Background(), &pb.TokenServiceRevokeRequest{Id: replaced.TokenID})
	if a, ok := answer(err); ok && a.Code() == connect.CodeNotFound {
		fmt.Fprintf(c.out, "The token of the login this one replaces, id %s, was revoked already.\n", replaced.TokenID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("the token of the login this one replaces, id %s, is not revoked: revoke it on the web page, or with homestead token revoke %s: %w", replaced.TokenID, replaced.TokenID, callError(saved.URL, err))
	}
	fmt.Fprintf(c.out, "Revoked the token of the login this one replaces, id %s.\n", replaced.TokenID)
	return nil
}

// tokenName is the name of the token that a login makes on the machine
// called hostname: the hostname's first label, as people call the machine,
// and as a node is named (ca.HostnameLabel). The other labels, such as the
// ".local" that macOS may report, or a domain, could make the name longer
// than the 64 bytes a token's name may hold (records.CheckName).
func tokenName(hostname string) string {
	label, _, _ := strings.Cut(hostname, ".")
	return label
}

// clusterURL returns the base URL of the node that arg, login's URL, names:
// https://HOST:PORT, in the canonical form of the node address HOST:PORT
// (transport.ParseNodeAddr), with port 7443 when arg names none. It must be
// https, with no user, path, query or fragment.
func clusterURL(arg string) (string, error) {
	u, err := url.Parse(arg)
	if err != nil {
		return "", fmt.Errorf("the URL %q is not one: %w", arg, err)
	}
	switch {
	case u.Scheme != "https" || u.Host == "":
		return "", fmt.Errorf("the URL %q is not https://HOST[:PORT]: the cluster is reached only over https", arg)
	case u.User != nil, u.Path != "" && u.Path != "/", u.RawQuery != "", u.Fragment != "":
		return "", fmt.Errorf("the URL %q is not https://HOST[:PORT]: it has more than a host and port", u.Redacted())
	}
	port := u.Port()
	if port == "" {
		port = strconv.Itoa(transport.DefaultPort)
	}
	addr, err := transport.ParseNodeAddr(net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return "", err
	}
	return "https://" + addr, nil
}

// unverifiedInfo fetches ClusterService.Info from the node at base, over
// transport.BootstrapClient, which verifies nothing about the server: the
// user's confirmation of the CA fingerprint is what proves it.
func (c *invocation) unverifiedInfo(base string) (*pb.ClusterServiceInfoResponse, error) {
	client := transport.BootstrapClient(c.env.Dialer)
	defer client.CloseIdleConnections()
	cluster := pbconnect.NewClusterServiceClient(connect.NewClient(connecthttp.NewTransport(client, base)))
	info, err := cluster.Info(context.Background(), &pb.ClusterServiceInfoRequest{})
	if err != nil {
		return nil, callError(base, err)
	}
	return info, nil
}

// confirm returns nil once the user confirms fingerprint, the cluster CA's:
// it must equal expected, --ca-fingerprint, if given, in either case of hex
// digit; otherwise the user must answer yes to the question.
func (c *invocation) confirm(fingerprint, expected string) error {
	if expected != "" {
		if !strings.EqualFold(fingerprint, expected) {
			return fmt.Errorf("the cluster's CA fingerprint is %s, not %s, as --ca-fingerprint says: this is not the cluster meant, or someone stands between this machine and it, so login sends no password", fingerprint, expected)
		}
		fmt.Fprintf(c.out, "The cluster's CA fingerprint is %s, as --ca-fingerprint says.\n", fingerprint)
		return nil
	}
	fmt.Fprintf(c.out, "The cluster's CA fingerprint is\n  %s\nCheck that it is the one that homestead status shows on a member, or the web page's Settings screen.\nType yes if it is: ", fingerprint)
	reply, err := c.readLine("the answer to whether the fingerprint is the cluster's")
	if err != nil {
		return err
	}
	if reply != "yes" {
		return errors.New("login stopped: the fingerprint was not confirmed, so no password was sent")
	}
	return nil
}
