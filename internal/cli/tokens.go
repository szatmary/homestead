package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
)

// The token commands (spec §5), which call TokenService: token create,
// token list and token revoke.

// createToken is `homestead token create NAME --scope SCOPE`: it makes an API
// token, and prints it, the only time it is shown.
func (c *invocation) createToken(args []string) error {
	var scope enumFlag[pb.TokenScope]
	name, err := c.parse("token create", args, Operand{Name: "NAME"}, func(flags *flag.FlagSet) {
		flags.Var(&scope, "scope", "what the token allows: read, write or shell")
	})
	if err != nil {
		return err
	}
	if !scope.set {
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
	fmt.Fprintf(c.out, "Token %q, id %s, scope %s. It is shown only this once:\n%s\n", token.GetName(), token.GetId(), enumword.Of(token.GetScope()), resp.GetPlaintext())
	return nil
}

// listTokens is `homestead token list`: it lists the API tokens, oldest
// first, without the tokens themselves.
func (c *invocation) listTokens(args []string) error {
	if _, err := c.parse("token list", args, NoOperand, noFlags); err != nil {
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
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.GetId(), t.GetName(), enumword.Of(t.GetScope()), localTime(t.GetCreated().AsTime()))
	}
	return tw.Flush()
}

// revokeToken is `homestead token revoke ID`: it deletes an API token.
func (c *invocation) revokeToken(args []string) error {
	id, err := c.parse("token revoke", args, Operand{Name: "ID"}, noFlags)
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
