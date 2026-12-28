package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// The setting commands, which call SettingsService: setting list and setting
// set.

// listSettings is `homestead setting list`.
func (c *invocation) listSettings(args []string) error {
	if _, err := c.parse("setting list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.settings.Get(context.Background(), &pb.SettingsServiceGetRequest{})
	if err != nil {
		return r.fail(err)
	}
	c.printSettings(resp.GetSettings())
	return nil
}

// setSettings is `homestead setting set`: it sets the settings its flags
// name.
func (c *invocation) setSettings(args []string) error {
	var port uint
	if _, err := c.parse("setting set", args, NoOperand, func(flags *flag.FlagSet) {
		flags.UintVar(&port, "git-port", 0, "the port of git over SSH")
	}); err != nil {
		return err
	}
	if port == 0 || port > 65535 {
		return usageError{errors.New("setting set needs --git-port, 1024 to 65535")}
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	p := uint32(port)
	resp, err := r.settings.Set(context.Background(), &pb.SettingsServiceSetRequest{Settings: &pb.ClusterSettings{GitPort: &p}})
	if err != nil {
		return r.fail(err)
	}
	c.printSettings(resp.GetSettings())
	return nil
}

func (c *invocation) printSettings(s *pb.ClusterSettings) {
	fmt.Fprintf(c.out, "git-port  %d\n", s.GetGitPort())
}
