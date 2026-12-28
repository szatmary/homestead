package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// The SSH key commands, which call SSHKeyService: ssh-key add, ssh-key list
// and ssh-key rm.

// addSSHKey is `homestead ssh-key add FILE`: it lets the public key in FILE
// push and fetch the image recipes.
func (c *invocation) addSSHKey(args []string) error {
	var name string
	path, err := c.parse("ssh-key add", args, Operand{Name: "FILE"}, func(flags *flag.FlagSet) {
		flags.StringVar(&name, "name", "", "what to call the key; by default, its comment")
	})
	if err != nil {
		return err
	}
	line, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.sshKeys.Add(context.Background(), &pb.SSHKeyServiceAddRequest{Name: name, PublicKey: string(line)})
	if err != nil {
		return r.fail(err)
	}
	key := resp.GetKey()
	fmt.Fprintf(c.out, "Added SSH key %q, %s, id %s.\n", key.GetName(), key.GetFingerprint(), key.GetId())
	return nil
}

// listSSHKeys is `homestead ssh-key list`: it lists the keys, oldest first.
func (c *invocation) listSSHKeys(args []string) error {
	if _, err := c.parse("ssh-key list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.sshKeys.List(context.Background(), &pb.SSHKeyServiceListRequest{})
	if err != nil {
		return r.fail(err)
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tFINGERPRINT\tADDED")
	for _, k := range resp.GetKeys() {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k.GetId(), k.GetName(), k.GetFingerprint(), localTime(k.GetCreated().AsTime()))
	}
	return tw.Flush()
}

// removeSSHKey is `homestead ssh-key rm ID`: it deletes a key.
func (c *invocation) removeSSHKey(args []string) error {
	id, err := c.parse("ssh-key rm", args, Operand{Name: "ID"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.sshKeys.Remove(context.Background(), &pb.SSHKeyServiceRemoveRequest{Id: id}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Removed SSH key %s.\n", id)
	return nil
}
