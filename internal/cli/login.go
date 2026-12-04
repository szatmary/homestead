package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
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
//  4. only then does it ask for the admin password, which it sends, as every
//     later call, over a client that trusts that CA alone.
//
// With the password it logs in, makes a write token named after this
// machine, logs out of that session, and saves the token with the URL and
// the CA (config.go).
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
	password, err := c.readHidden(passwordPrompt, "the admin password")
	if err != nil {
		return err
	}
	token, err := makeToken(client, base, password)
	if err != nil {
		return err
	}
	path, err := saveConfig(c.env.ConfigDir, ClientConfig{URL: base, Token: token.GetPlaintext(), CACertPEM: string(caPEM)})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Logged in to the cluster at %s. Its write token %q is saved in %s.\n", base, token.GetToken().GetName(), path)
	return nil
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
	answer, err := c.readLine("the answer to whether the fingerprint is the cluster's")
	if err != nil {
		return err
	}
	if answer != "yes" {
		return errors.New("login stopped: the fingerprint was not confirmed, so no password was sent")
	}
	return nil
}

// makeToken logs in to the node at base with password, over client, which
// trusts the cluster CA alone, makes a write token named after this machine,
// and logs out of that session. It returns the new token.
func makeToken(client *http.Client, base, password string) (*pb.TokenServiceCreateResponse, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("read this machine's hostname, which names the token: %w", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	client.Jar = jar // the session's cookie, from Login to Logout
	conn := connect.NewClient(connecthttp.NewTransport(client, base))
	auth := pbconnect.NewAuthServiceClient(conn)
	ctx := context.Background()
	if _, err := auth.Login(ctx, &pb.AuthServiceLoginRequest{Password: password}); err != nil {
		return nil, loginError(base, err)
	}
	token, err := pbconnect.NewTokenServiceClient(conn).Create(ctx, &pb.TokenServiceCreateRequest{Name: host, Scope: pb.TokenScope_TOKEN_SCOPE_WRITE})
	if err != nil {
		return nil, callError(base, err)
	}
	if _, err := auth.Logout(ctx, &pb.AuthServiceLogoutRequest{}); err != nil {
		return nil, fmt.Errorf("log out of the session that made the token: %w", callError(base, err))
	}
	return token, nil
}

// loginError is the error of a Login call to the node at base that failed,
// as the user is told it.
func loginError(base string, err error) error {
	if answered(err) {
		switch connect.CodeOf(err) {
		case connect.CodePermissionDenied:
			return errors.New("the password is wrong")
		case connect.CodeFailedPrecondition:
			return errors.New("the cluster has no admin password yet: set one at the web page's setup form, with the setup code that homestead init printed")
		}
	}
	return callError(base, err)
}
