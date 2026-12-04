package cli

import (
	"context"
	"fmt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// The secret commands (spec §5), which call SecretsService: secret set,
// secret list and secret rm.

// setSecret is `homestead secret set NAME`: it stores the value that it reads
// from standard input, which it never shows. An empty value is refused: it is
// a script that forgot to give one.
func (c *invocation) setSecret(args []string) error {
	name, err := c.parse("secret set", args, Operand{Name: "NAME"}, noFlags)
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
	if len(value) == 0 {
		return fmt.Errorf("the value of %s is empty, as standard input held nothing, so nothing was sent: give the value on standard input", name)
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
	if _, err := c.parse("secret list", args, NoOperand, noFlags); err != nil {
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
	name, err := c.parse("secret rm", args, Operand{Name: "NAME"}, noFlags)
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
